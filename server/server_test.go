// Tests of the server against a local Postgres and the S4 test bucket.
//
// They need a disposable database named kawa_test on this machine, whose tables are dropped:
//
//	docker run -d --name kawalog_test -p 127.0.0.1:55432:5432 \
//	    -e POSTGRES_USER=kawa_test -e POSTGRES_PASSWORD=kawa_test -e POSTGRES_DB=kawa_test postgres:17
//
// and the S4 key in build/s4.env of the kawa repository next to this one. TestBackup needs pg_dump and is skipped
// without it: run the tests in the container, with PGPORT=5432, for that one. All objects are written under test/ and
// deleted at the end.
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2/humatest"

	"kawalog/api"
)

const testToken = "token-of-the-tests"
const auth = "Authorization: Bearer " + testToken
const commit = "b83aea9736797233e59556f5396d750db95a6c95"

var testServer *server

func TestMain(m *testing.M) {
	os.Setenv("PGHOST", "127.0.0.1")
	if os.Getenv("PGPORT") == "" {
		os.Setenv("PGPORT", "55432")
	}
	os.Setenv("PGDATABASE", "kawa_test")
	os.Setenv("PGUSER", "kawa_test")
	os.Setenv("PGPASSWORD", "kawa_test")
	text, err := os.ReadFile("../../kawa/build/s4.env")
	stopOn(err)
	for _, line := range strings.Split(strings.TrimPrefix(string(text), "\ufeff"), "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if found {
			os.Setenv(name, value)
		}
	}
	os.Setenv("S4_PREFIX", "test/server-"+rand.Text()[:8]+"/")

	ctx := context.Background()
	db, err := openDatabase(ctx)
	stopOn(err)
	_, err = db.pool.Exec(ctx, "drop table if exists run; drop table if exists grid")
	stopOn(err)
	stopOn(db.createTables(ctx))
	s4, err := storageFromEnvironment()
	stopOn(err)
	testServer = &server{db: db, s4: s4, tokenHash: sha256.Sum256([]byte(testToken))}
	newHandler(testServer)
	_, err = db.insertGrid(ctx, api.Grid{Name: "runs/x.ugrid", Sha256: strings.Repeat("0", 64), Bytes: 1}) // for newRun
	stopOn(err)

	code := m.Run()
	left, err := s4.list(ctx, "", "")
	stopOn(err)
	var objects []object
	for _, o := range left {
		objects = append(objects, o...)
	}
	stopOn(s4.remove(ctx, objects))
	left, err = s4.list(ctx, "", "")
	stopOn(err)
	if len(left) != 0 {
		fmt.Println("objects left in S4:", len(left))
		code = 1
	}
	os.Exit(code)
}

func stopOn(err error) {
	if err != nil {
		fmt.Println(err)
		os.Exit(1)
	}
}

// expect checks the status of an answer and decodes its body into a T.
func expect[T any](t *testing.T, r *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var body T
	if r.Code != status {
		t.Fatalf("status %d instead of %d: %s", r.Code, status, r.Body.String())
	}
	if r.Body.Len() > 0 {
		err := json.Unmarshal(r.Body.Bytes(), &body)
		if err != nil {
			t.Fatal(err)
		}
	}
	return body
}

type problem struct {
	Detail string
	Errors []struct{ Location string }
}

// send uploads a piece and returns the status. It is not compressed, which the server cannot see.
func send(t *testing.T, url string, content []byte) int {
	t.Helper()
	r, _ := http.NewRequest("PUT", url, bytes.NewReader(content))
	r.Header.Set("If-None-Match", "*")
	a, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	a.Body.Close()
	return a.StatusCode
}

func fetch(t *testing.T, url string) []byte {
	t.Helper()
	a, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Body.Close()
	b, err := io.ReadAll(a.Body)
	if err != nil || a.StatusCode != 200 {
		t.Fatal("download:", a.StatusCode, err)
	}
	return b
}

func piece(content []byte, number int) []byte {
	start := (number - 1) * api.PieceSize
	return content[start : start+int(api.PieceBytes(int64(len(content)), number))]
}

func pushGrid(t *testing.T, a humatest.TestAPI, name string, content []byte) api.Grid {
	t.Helper()
	plan := expect[api.UploadPlan](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: int64(len(content))}), 200)
	for _, p := range plan.Missing {
		if s := send(t, p.URL, piece(content, p.Number)); s != 200 {
			t.Fatal("upload:", s)
		}
	}
	g := api.Grid{Name: name, Sha256: fmt.Sprintf("%x", sha256.Sum256(content)), Bytes: int64(len(content)), Nnodes: 8, Ntets: 6}
	expect[api.Grid](t, a.Post("/grids", auth, g), 200)
	return g
}

// newRun is a request for a run, to be changed by the tests.
func newRun(campaign, label string) map[string]any {
	return map[string]any{
		"campaign": campaign, "label": label, "grid": "runs/x.ugrid", "commit": commit, "patched": false, "gpu": "RTX 4090",
		"status": "converged", "started_at": "2026-12-27T14:02:11Z", "finished_at": "2026-12-27T15:02:11Z",
		"input": map[string]any{"solver_parameters": map[string]any{"gcr_max_projections": 50, "flow_tolerance": 1.0e-14}},
	}
}

func addRun(t *testing.T, a humatest.TestAPI, run map[string]any) int64 {
	t.Helper()
	return expect[api.RunID](t, a.Post("/runs", auth, run), 200).ID
}

func TestToken(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	requests := [][2]string{
		{"GET", "/grids"}, {"GET", "/grids/a/b.ugrid"}, {"POST", "/grid-uploads"}, {"POST", "/grids"},
		{"DELETE", "/grids/a/b.ugrid"}, {"GET", "/runs"}, {"GET", "/runs/1"},
		{"POST", "/runs"}, {"POST", "/runs/1/uploads"}, {"POST", "/runs/1/complete"}, {"POST", "/runs/1/downloads"},
		{"PATCH", "/runs/1"}, {"DELETE", "/runs/1"},
	}
	for _, r := range requests {
		expect[problem](t, a.Do(r[0], r[1]), 401)
		expect[problem](t, a.Do(r[0], r[1], "Authorization: Bearer wrong"), 401)
		expect[problem](t, a.Do(r[0], r[1], "Authorization: "+testToken), 401)
	}
	n := 0
	for _, path := range testServer.api.OpenAPI().Paths {
		if path.Get != nil {
			n++
		}
		if path.Post != nil {
			n++
		}
		if path.Patch != nil {
			n++
		}
		if path.Delete != nil {
			n++
		}
	}
	if n != len(requests) {
		t.Fatalf("%d operations, %d tested", n, len(requests))
	}
	if r := a.Get("/openapi.json"); r.Code != 200 || !strings.Contains(r.Body.String(), "/grid-uploads") {
		t.Fatal("no OpenAPI description")
	}
	if r := a.Get("/docs"); r.Code != 200 {
		t.Fatal("no documentation page")
	}
}

func TestGrid(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	content := []byte("a small grid")
	size := int64(len(content))
	name := "cube/small.lb8.ugrid"

	// Nothing there yet.
	expect[problem](t, a.Get("/grids/"+name, auth), 404)
	expect[problem](t, a.Delete("/grids/"+name, auth), 404)

	// The row is refused before the file is there, or with another size.
	row := api.Grid{Name: name, Sha256: strings.Repeat("0", 64), Bytes: size, Nnodes: 8, Ntets: 6}
	expect[problem](t, a.Post("/grids", auth, row), 409)
	plan := expect[api.UploadPlan](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: size}), 200)
	if len(plan.Missing) != 1 || len(plan.Present) != 0 || plan.Path != name || plan.Bytes != size {
		t.Fatalf("%+v", plan)
	}
	if s := send(t, plan.Missing[0].URL, content); s != 200 {
		t.Fatal("upload:", s)
	}
	if s := send(t, plan.Missing[0].URL, []byte("another")); s != 412 {
		t.Fatal("a file in S4 was replaced:", s)
	}
	wrong := row
	wrong.Bytes = size + 1
	expect[problem](t, a.Post("/grids", auth, wrong), 409)
	expect[problem](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: size + 1}), 409)

	// Repeated calls: the plan becomes empty, the same row is accepted twice, another one is not.
	plan = expect[api.UploadPlan](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: size}), 200)
	if len(plan.Missing) != 0 || len(plan.Present) != 1 || plan.Present[0].MD5 != fmt.Sprintf("%x", md5.Sum(content)) {
		t.Fatalf("%+v", plan)
	}
	first := expect[api.Grid](t, a.Post("/grids", auth, row), 200)
	second := expect[api.Grid](t, a.Post("/grids", auth, row), 200)
	if first != second || first != row {
		t.Fatalf("%+v %+v", first, second)
	}
	other := row
	other.Sha256 = strings.Repeat("1", 64)
	expect[problem](t, a.Post("/grids", auth, other), 409)
	expect[problem](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: size}), 409)

	// Read. A grid whose name begins with this one's is another grid.
	longer := pushGrid(t, a, name+".ugrid", []byte("longer name"))
	d := expect[api.GridDownload](t, a.Get("/grids/"+name, auth), 200)
	if len(d.Pieces) != 1 || !bytes.Equal(fetch(t, d.Pieces[0].URL), content) {
		t.Fatalf("%+v", d)
	}
	if all := expect[[]api.Grid](t, a.Get("/grids", auth), 200); len(all) < 2 {
		t.Fatal(all)
	}

	// A grid used by a run stays.
	run := newRun("grid", "uses it")
	run["grid"] = name
	id := addRun(t, a, run)
	expect[problem](t, a.Delete("/grids/"+name, auth), 409)
	expect[api.GridDownload](t, a.Get("/grids/"+name, auth), 200)
	fetch(t, d.Pieces[0].URL)
	expect[any](t, a.Delete(fmt.Sprint("/runs/", id), auth), 204)
	expect[any](t, a.Delete("/grids/"+name, auth), 204)
	expect[problem](t, a.Delete("/grids/"+name, auth), 404)
	d = expect[api.GridDownload](t, a.Get("/grids/"+longer.Name, auth), 200)
	fetch(t, d.Pieces[0].URL)

	// An upload that never got its row can be deleted, which allows another file.
	plan = expect[api.UploadPlan](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: size}), 200)
	send(t, plan.Missing[0].URL, content)
	expect[any](t, a.Delete("/grids/"+name, auth), 204)
	expect[api.UploadPlan](t, a.Post("/grid-uploads", auth, api.GridUpload{Name: name, Bytes: 5}), 200)
}

func TestRefusedNames(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	names := []string{"", "x.ugrid", "a/b/c.ugrid", "../x.ugrid", "a/..", "a/../x.ugrid", "a/.x.ugrid", "/a/x.ugrid", "a\\x.ugrid",
		"a/x", "a/x.su2", "a/x y.ugrid", "a/x.ugrid\n", "a/x.ugrid/"}
	for _, name := range names {
		p := expect[problem](t, a.Post("/grid-uploads", auth, map[string]any{"name": name, "bytes": 5}), 422)
		if len(p.Errors) == 0 || p.Errors[0].Location != "body.name" {
			t.Fatalf("%q: %+v", name, p)
		}
		row := map[string]any{"name": name, "bytes": 5, "sha256": strings.Repeat("0", 64), "nnodes": 1, "ntets": 1}
		expect[problem](t, a.Post("/grids", auth, row), 422)
	}
	for _, path := range []string{"/grids/a/x.su2", "/grids/a/..ugrid", "/grids/a%2Fb/x.ugrid", "/grids/a/%2E%2E%2Fx.ugrid"} {
		expect[problem](t, a.Get(path, auth), 422)
		expect[problem](t, a.Delete(path, auth), 422)
	}

	id := addRun(t, a, newRun("names", "refused paths"))
	paths := []string{"../x", "", "/x", "a/../x", "a//b", "a/", "./x", "a/.", "a\\b", "C:/x", "a\nb", "a\x00b", "run.json",
		"x.szplt.parts/00001-of-00002", "x.parts", strings.Repeat("a", 501)}
	for _, path := range paths {
		body := map[string]any{"files": []map[string]any{{"path": "ok.csv", "bytes": 1}, {"path": path, "bytes": 1}}}
		for _, operation := range []string{"uploads", "complete"} {
			p := expect[problem](t, a.Post(fmt.Sprintf("/runs/%d/%s", id, operation), auth, body), 422)
			if len(p.Errors) == 0 || p.Errors[0].Location != "body.files[1].path" {
				t.Fatalf("%q: %+v", path, p)
			}
		}
	}
	expect[problem](t, a.Post(fmt.Sprintf("/runs/%d/downloads", id), auth, api.PathList{Paths: []string{"../1/x"}}), 404)
	expect[problem](t, a.Post(fmt.Sprintf("/runs/%d/uploads", id), auth, map[string]any{"files": []any{}}), 422)
	expect[problem](t, a.Post(fmt.Sprintf("/runs/%d/uploads", id), auth, map[string]any{"files": nil}), 422)
}

func TestRefusedRuns(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	changes := []map[string]any{
		{"campaign": ""}, {"label": ""}, {"commit": "b83aea9"}, {"status": "running"}, {"status": "failed"}, {"finished_at": nil}, {"grid": nil},
		{"grid": "cube/none.ugrid"}, {"flow_from": 999999}, {"input": nil}, {"started_at": "yesterday"}, {"color": "blue"},
		{"gpu": nil}, {"label": "zero \x00"}, {"input": map[string]any{"a": "zero \x00"}},
	}
	for _, change := range changes {
		run := newRun("refused", "refused")
		for k, v := range change {
			run[k] = v
		}
		r := a.Post("/runs", auth, run)
		if r.Code != 422 {
			t.Fatalf("%v: status %d %s", change, r.Code, r.Body.String())
		}
	}
	if runs := expect[[]api.Run](t, a.Get("/runs?campaign=refused", auth), 200); len(runs) != 0 {
		t.Fatal(runs)
	}
	for _, r := range [][2]string{{"GET", "/runs/999999"}, {"DELETE", "/runs/999999"}} {
		expect[problem](t, a.Do(r[0], r[1], auth), 404)
	}
	expect[problem](t, a.Patch("/runs/999999", auth, map[string]any{"label": "x"}), 404)
	files := api.FileList{Files: []api.File{{Path: "x", Bytes: 1}}}
	expect[problem](t, a.Post("/runs/999999/uploads", auth, files), 404)
	expect[problem](t, a.Post("/runs/999999/complete", auth, files), 404)
	expect[problem](t, a.Post("/runs/999999/downloads", auth, api.PathList{Paths: []string{"x"}}), 404)
}

// A run with a file of two pieces, whose upload is interrupted and resumed.
func TestRunFiles(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	volume := make([]byte, api.PieceSize+1000)
	rand.Read(volume)
	contents := map[string][]byte{"a_volume.szplt": volume, "gcr.log": {}, "plots/drag + lift é.csv": []byte("1,2\n")}
	list := api.FileList{Files: []api.File{
		{Path: "a_volume.szplt", Bytes: int64(len(volume))}, {Path: "gcr.log", Bytes: 0}, {Path: "plots/drag + lift é.csv", Bytes: 4}}}
	id := addRun(t, a, newRun("files", "two pieces"))
	run := fmt.Sprintf("/runs/%d", id)

	// Interrupted: only the second piece of the large file, and the empty file.
	plans := expect[[]api.UploadPlan](t, a.Post(run+"/uploads", auth, list), 200)
	if len(plans) != 3 || len(plans[0].Missing) != 2 || len(plans[1].Missing) != 1 || len(plans[2].Missing) != 1 {
		t.Fatalf("%+v", plans)
	}
	send(t, plans[0].Missing[1].URL, piece(volume, 2))
	send(t, plans[1].Missing[0].URL, nil)
	expect[problem](t, a.Post(run+"/complete", auth, list), 409)
	r := expect[api.RunFiles](t, a.Get(run, auth), 200)
	if r.Uploaded || len(r.Files) != 2 || r.Files[0].Missing != 1 || r.Files[0].Stored != 1000 {
		t.Fatalf("%+v", r)
	}
	expect[problem](t, a.Post(run+"/downloads", auth, api.PathList{Paths: []string{"a_volume.szplt"}}), 409)

	// Another size is refused, with the same number of pieces or not.
	for _, size := range []int64{int64(len(volume)) + 1, 1000, 3 * api.PieceSize} {
		other := api.FileList{Files: []api.File{{Path: "a_volume.szplt", Bytes: size}}}
		expect[problem](t, a.Post(run+"/uploads", auth, other), 409)
		expect[problem](t, a.Post(run+"/complete", auth, other), 409)
	}

	// Resumed: only what is missing.
	plans = expect[[]api.UploadPlan](t, a.Post(run+"/uploads", auth, list), 200)
	if len(plans[0].Missing) != 1 || plans[0].Missing[0].Number != 1 || len(plans[1].Missing) != 0 || len(plans[2].Missing) != 1 {
		t.Fatalf("%+v", plans)
	}
	if plans[0].Present[0].Number != 2 || plans[0].Present[0].MD5 != fmt.Sprintf("%x", md5.Sum(piece(volume, 2))) {
		t.Fatalf("%+v", plans[0].Present)
	}
	for _, p := range []struct {
		url     string
		content []byte
	}{{plans[0].Missing[0].URL, piece(volume, 1)}, {plans[2].Missing[0].URL, []byte("1,2\n")}} {
		if s := send(t, p.url, p.content); s != 200 {
			t.Fatal("upload:", s)
		}
	}
	for range 2 {
		if c := expect[api.Run](t, a.Post(run+"/complete", auth, list), 200); !c.Uploaded {
			t.Fatalf("%+v", c)
		}
	}

	// The files are listed without run.json, and downloaded identical.
	r = expect[api.RunFiles](t, a.Get(run, auth), 200)
	if len(r.Files) != 3 || r.Files[0].Bytes != int64(len(volume)) || r.Files[0].Stored != int64(len(volume)) || r.Files[0].Missing != 0 {
		t.Fatalf("%+v", r.Files)
	}
	paths := []string{"plots/drag + lift é.csv", "a_volume.szplt", "gcr.log"}
	downloads := expect[[]api.Download](t, a.Post(run+"/downloads", auth, api.PathList{Paths: paths}), 200)
	for i, d := range downloads {
		var joined []byte
		for _, p := range d.Pieces {
			content := fetch(t, p.URL)
			if p.MD5 != fmt.Sprintf("%x", md5.Sum(content)) || p.Stored != int64(len(content)) {
				t.Fatal("MD5 or size of", d.Path)
			}
			joined = append(joined, content...)
		}
		if d.Path != paths[i] || d.Bytes != int64(len(joined)) || !bytes.Equal(joined, contents[d.Path]) {
			t.Fatal("content differs:", d.Path)
		}
	}
	expect[problem](t, a.Post(run+"/downloads", auth, api.PathList{Paths: []string{"none.csv"}}), 404)

	// run.json is the row, also after an edit.
	expect[api.Run](t, a.Patch(run, auth, map[string]any{"label": "edited"}), 200)
	expect[problem](t, a.Post(run+"/downloads", auth, api.PathList{Paths: []string{api.RunCopy}}), 404)
	url, err := testServer.s4.signGet(context.Background(), runDir(id)+api.RunCopy)
	if err != nil {
		t.Fatal(err)
	}
	var copied api.Run
	err = json.Unmarshal(fetch(t, url), &copied)
	if err != nil || copied.ID != id || copied.Label != "edited" || copied.Campaign != "files" || !copied.Uploaded {
		t.Fatalf("%v %+v", err, copied)
	}

	// The deletion removes the files of this run only.
	other := addRun(t, a, newRun("files", "neighbour"))
	small := api.FileList{Files: []api.File{{Path: "x", Bytes: 1}}}
	plans = expect[[]api.UploadPlan](t, a.Post(fmt.Sprintf("/runs/%d/uploads", other), auth, small), 200)
	send(t, plans[0].Missing[0].URL, []byte("x"))
	expect[any](t, a.Delete(run, auth), 204)
	expect[problem](t, a.Delete(run, auth), 404)
	stored, err := testServer.s4.list(context.Background(), runDir(id), "")
	if err != nil || len(stored) != 0 {
		t.Fatal(err, stored)
	}
	if r = expect[api.RunFiles](t, a.Get(fmt.Sprint("/runs/", other), auth), 200); len(r.Files) != 1 {
		t.Fatalf("%+v", r)
	}
	// Files whose row is already gone, as after an interrupted deletion.
	_, err = testServer.db.deleteRun(context.Background(), other)
	if err != nil {
		t.Fatal(err)
	}
	expect[any](t, a.Delete(fmt.Sprint("/runs/", other), auth), 204)
	expect[problem](t, a.Delete(fmt.Sprint("/runs/", other), auth), 404)
}

func TestListRuns(t *testing.T) {
	a := humatest.Wrap(t, testServer.api)
	grid := pushGrid(t, a, "list/x.ugrid", []byte("x"))
	first := newRun("list", "k1: SA pole fix")
	first["grid"] = grid.Name
	id1 := addRun(t, a, first)
	second := newRun("list", "k2: 100% new_scheme")
	second["flow_from"] = id1
	second["commit"] = strings.Repeat("ab", 20)
	second["input"] = map[string]any{"solver_parameters": map[string]any{"gcr_max_projections": 100}, "bc": map[string]any{"4": 1.5}}
	id2 := addRun(t, a, second)
	third := newRun("list", "k3")
	third["status"] = "stopped"
	id3 := addRun(t, a, third)

	filters := []struct {
		query string
		ids   []int64
	}{
		{"", []int64{id3, id2, id1}},
		{"&grid=list/x.ugrid", []int64{id1}},
		{"&status=stopped", []int64{id3}},
		{"&commit=abab", []int64{id2}},
		{"&commit=" + commit, []int64{id3, id1}},
		{"&label=sa+POLE", []int64{id1}},
		{"&label=%25", []int64{id2}},
		{"&label=_", []int64{id2}},
		{"&input=%7B%22solver_parameters%22:%7B%22gcr_max_projections%22:50%7D%7D", []int64{id3, id1}},
		{"&input=%7B%22bc%22:%7B%224%22:1.5%7D%7D", []int64{id2}},
		{"&incomplete=1&limit=2", []int64{id3, id2}},
		{fmt.Sprint("&limit=1&before=", id3), []int64{id2}},
	}
	for _, f := range filters {
		runs := expect[[]api.Run](t, a.Get("/runs?campaign=list"+f.query, auth), 200)
		ids := []int64{}
		for _, r := range runs {
			ids = append(ids, r.ID)
		}
		if fmt.Sprint(ids) != fmt.Sprint(f.ids) {
			t.Fatalf("%q: runs %v instead of %v", f.query, ids, f.ids)
		}
	}
	if r := a.Get("/runs?campaign=none", auth); strings.TrimSpace(r.Body.String()) != "[]" {
		t.Fatal(r.Body.String())
	}
	for _, query := range []string{"input=%7B", "status=running", "limit=0", "commit=xyz", "before=-1"} {
		expect[problem](t, a.Get("/runs?"+query, auth), 422)
	}

	// The input comes back unchanged.
	r := expect[api.RunFiles](t, a.Get(fmt.Sprint("/runs/", id1), auth), 200)
	want, _ := json.Marshal(first["input"])
	got, _ := json.Marshal(r.Input)
	if string(want) != string(got) || r.StartedAt.Format("2006-01-02T15:04:05Z07:00") != "2026-12-27T14:02:11Z" {
		t.Fatalf("%s %s %v", want, got, r.StartedAt)
	}

	// Edits keep the absent fields; a run that another one continues stays.
	e := expect[api.Run](t, a.Patch(fmt.Sprint("/runs/", id1), auth, map[string]any{"campaign": "list"}), 200)
	if e.Label != "k1: SA pole fix" || e.Campaign != "list" {
		t.Fatalf("%+v", e)
	}
	expect[problem](t, a.Patch(fmt.Sprint("/runs/", id1), auth, map[string]any{"label": ""}), 422)
	expect[problem](t, a.Delete(fmt.Sprint("/runs/", id1), auth), 409)
	expect[any](t, a.Delete(fmt.Sprint("/runs/", id2), auth), 204)
	expect[any](t, a.Delete(fmt.Sprint("/runs/", id1), auth), 204)
}

// A backup restored in another database gives the same rows.
func TestBackup(t *testing.T) {
	_, err := exec.LookPath("pg_dump")
	if err != nil {
		t.Skip("no pg_dump")
	}
	ctx := context.Background()
	a := humatest.Wrap(t, testServer.api)
	pushGrid(t, a, "backup/x.ugrid", []byte("x"))
	addRun(t, a, newRun("backup", "saved"))
	err = backup()
	if err != nil {
		t.Fatal(err)
	}
	stored, err := testServer.s4.list(ctx, "backups/", "")
	if err != nil || len(stored) != 1 {
		t.Fatal(err, stored)
	}
	var name string
	for name = range stored {
	}
	url, err := testServer.s4.signGet(ctx, "backups/"+name)
	if err != nil {
		t.Fatal(err)
	}
	_, err = testServer.db.pool.Exec(ctx, "drop database if exists kawa_restored")
	if err != nil {
		t.Fatal(err)
	}
	_, err = testServer.db.pool.Exec(ctx, "create database kawa_restored")
	if err != nil {
		t.Fatal(err)
	}
	restore := exec.Command("pg_restore", "--exit-on-error", "--dbname=kawa_restored")
	restore.Stdin = bytes.NewReader(fetch(t, url))
	text, err := restore.CombinedOutput()
	if err != nil {
		t.Fatal(err, string(text))
	}
	rows := "select json_agg(grid order by name)::text || (select json_agg(run order by id)::text from run) from grid"
	before, _ := exec.Command("psql", "-Atc", rows).Output()
	after, _ := exec.Command("psql", "-Atd", "kawa_restored", "-c", rows).Output()
	if !strings.Contains(string(before), "saved") || !bytes.Equal(before, after) {
		t.Fatalf("%s\n%s", before, after)
	}
}
