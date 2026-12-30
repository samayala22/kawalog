package tests

import (
	"bytes"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"kawalog/api"
)

const oldMetadata = `{"status": "converged", "started_at": "2026-12-27T14:02:11Z", "finished_at": "2026-12-27T15:02:11Z",
"commit": "b83aea9736797233e59556f5396d750db95a6c95", "patched": false, "system": "RTX 4090"}` // without config and metrics

const metrics = `, "metrics": {"iteration": 120, "cx": 0.015, "cz": 1.3007372633654847e-07}}`

// metadata has the values of the input and a default that the input does not have.
func metadata(grid, flowFile string) string {
	return strings.TrimSuffix(oldMetadata, "}") + `, "config": {"project": {"rootname": "a", "grid_file": "../grids/` + grid + `"},
"code_run_control": {"flow_file": "` + flowFile + `"}, "solver_parameters": {"gcr_max_projections": 30}}}`
}

func input(grid string) string {
	return "[project]\nrootname = \"a\"\ngrid_file = \"../grids/" + grid + "\"\n"
}

const mapbcContent = "3\n1 4000 wing\n2 6662 symmetry\n3 5050 farfield\n"

func mapbcOf(name string) string {
	stem, _, _ := strings.Cut(path.Base(name), ".")
	return path.Join(path.Dir(name), stem+".mapbc")
}

// pushGrid pushes a grid of one tetrahedron: 4 nodes, 4 triangles with a tag, paired with its .mapbc.
func (c *client) pushGrid(name string) string {
	c.t.Helper()
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, []int32{4, 4, 0, 1, 0, 0, 0})
	b.Write(make([]byte, 4*24+4*16+16))
	c.write("grids/"+name, b.String())
	c.write("grids/"+mapbcOf(name), mapbcContent)
	g := output[api.Grid](c, "grid", "push", "grids/"+name, "--json")
	if g.Name != name || g.BcFile != filepath.Base(mapbcOf(name)) || g.Nnodes != 4 || g.Ncells != 1 {
		c.t.Fatalf("%+v", g)
	}
	return b.String()
}

// same compares files of two folders.
func (c *client) same(original, pulled string, names ...string) {
	c.t.Helper()
	for _, name := range names {
		if c.read(original+"/"+name) != c.read(pulled+"/"+name) {
			c.t.Fatal("differs:", name)
		}
	}
}

// kill stops a running program, which must not have finished yet.
func kill(t *testing.T, command *exec.Cmd) {
	t.Helper()
	check(t, command.Process.Kill())
	if command.Wait() == nil {
		t.Fatal("the program had finished before it was killed")
	}
}

// waitForTransfers waits until n transfers have started, so that the ones before are finished with -j 1.
func (c *client) waitForTransfers(method string, n int) {
	c.t.Helper()
	for range 600 {
		if c.proxy.transfers(method) >= n {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	c.t.Fatal("no transfer after 12 s")
}

func TestGrid(t *testing.T) {
	t.Parallel()
	c := newClient(t)
	name := "grid/x.lb8.ugrid"
	mapbc := "grid/x.mapbc"

	// Missing BC file is refused for .ugrid
	var b bytes.Buffer
	binary.Write(&b, binary.LittleEndian, []int32{4, 4, 0, 1, 0, 0, 0})
	b.Write(make([]byte, 4*24+4*16+16))
	c.write("grids/grid/no_bc.lb8.ugrid", b.String())
	c.fail("companion BC file", "grid", "push", "grids/grid/no_bc.lb8.ugrid")

	content := c.pushGrid(name)
	c.fail("already in the catalog", "grid", "push", "grids/"+name)
	c.write("grids/grid/x.b8.ugrid", content)
	c.fail("UGRID header", "grid", "push", "grids/grid/x.b8.ugrid") // the other byte order

	// Second grid sharing the same stem (.ugrid with custom .bmap) keeps its own .bc in S4
	textGrid := "4 4 0 1 0 0 0\n0 0 0\n1 0 0\n0 1 0\n0 0 1\n1 2 3\n1 2 4\n2 3 4\n1 3 4\n1\n1\n1\n1\n1 2 3 4\n"
	c.write("grids/grid/x.ugrid", textGrid)
	c.write("grids/grid/x.bmap", "type: viscous_wall\n")
	g2 := output[api.Grid](c, "grid", "push", "grids/grid/x.ugrid", "--bc", "grids/grid/x.bmap", "--json")
	if g2.BcFile != "x.bmap" {
		t.Fatalf("%+v", g2)
	}
	c.run("grid", "pull", "grid/x.ugrid", "-o", "bmap_copy")
	if c.read("bmap_copy/grid/x.bmap") != "type: viscous_wall\n" {
		t.Fatal("the pulled .bmap differs")
	}
	c.run("grid", "rm", "grid/x.ugrid", "--yes")

	c.fail("expected one of") // no prompt without a terminal

	c.write("grids/"+name, "version https://git-lfs.github.com/spec/v1\n")
	check(t, os.Remove(filepath.Join(c.folder, "grids", mapbc)))
	c.run("grid", "pull", name) // in grids/ of the working folder
	if c.read("grids/"+name) != content || c.read("grids/"+mapbc) != mapbcContent {
		t.Fatal("the pulled grid or .mapbc differs")
	}
	c.write("grids/"+mapbc, "changed")
	c.fail("never replaced", "grid", "pull", name)
	c.write("grids/"+mapbc, mapbcContent)
	c.write("grids/"+name, "mine")
	c.fail("never replaced", "grid", "pull", name)

	c.fail("nothing deleted", "grid", "rm", name) // no answer to the question
	c.run("grid", "rm", name, "--yes")
	c.fail("not in the catalog", "grid", "pull", name, "-o", "copy")
}

// The life of a case whose push and pull are killed on the way.
func TestCase(t *testing.T) {
	t.Parallel()
	c := newClient(t)
	c.useToken("rw") // enough for all but the deletions
	grid := "case/x.lb8.ugrid"
	random := make([]byte, 2*api.PieceSize)
	rand.Read(random)
	c.write("first/a_volume.szplt", string(random)+strings.Repeat("kawa", api.PieceSize/4+1000)) // the end can be compressed
	c.write("first/history.csv", "")
	c.write("first/input.toml", input(grid))
	c.write("first/notes/drag + lift é.md", "not from kawa")
	names := []string{"a_volume.szplt", "history.csv", "input.toml", "metadata.json"}
	const pieces = 7 // of these files

	c.fail("has failed or has not ended", "case", "push", "first", "-c", "case", "-l", "first")
	if s := c.run("case", "unpushed", "."); !strings.Contains(s, "first  warning: no metadata.json") {
		t.Fatal(s)
	}
	c.write("first/metadata.json", oldMetadata)
	c.fail("has no config", "case", "push", "first", "-c", "case", "-l", "first")
	first := strings.TrimSuffix(metadata(grid, ""), "}") + metrics
	c.write("first/metadata.json", first)
	c.fail("push it first", "case", "push", "first", "-c", "case", "-l", "first")
	c.pushGrid(grid)

	// Push
	c.proxy.expect(nil)
	push := c.command("case", "push", "first", "-c", "case", "-l", "first", "-j", "1")
	check(t, push.Start())
	c.waitForTransfers("PUT", 2)
	kill(t, push)
	if s := c.run("case", "unpushed", "."); !strings.Contains(s, "not finished") {
		t.Fatal(s)
	}
	if s := c.run("case", "ls", "-c", "case"); !strings.Contains(s, "* not all files are in the catalog") {
		t.Fatal(s)
	}
	c.proxy.expect(nil)
	r := output[api.Case](c, "case", "push", "--json", "first")
	if c.proxy.transfers("PUT") != pieces-1 {
		t.Fatal(c.proxy.transfers("PUT"), "pieces sent again")
	}
	if !r.Uploaded || r.Grid != grid || r.Status != "converged" || r.System != "RTX 4090" || r.WallSeconds != 3600 ||
		r.Metrics["iteration"] != float64(120) ||
		r.Bytes < 3*api.PieceSize || r.StoredBytes > 2*api.PieceSize+100000 {
		t.Fatalf("%+v", r)
	}
	if s := c.run("case", "unpushed", "."); s != "" {
		t.Fatal(s)
	}
	id := fmt.Sprint(r.ID)
	list := strings.Join(strings.Fields(c.run("case", "ls", "-c", "case")), " ")
	if !strings.Contains(list, "converged 120 1h0m0s 0.015 - 1.3007e-07 b83aea97 2026-12-27 14:02") || strings.Contains(list, "*") {
		t.Fatal(list)
	}

	// Pull
	c.proxy.expect(nil)
	pull := c.command("case", "pull", id, "-o", "copy", "-j", "1")
	check(t, pull.Start())
	c.waitForTransfers("GET", 2)
	kill(t, pull)
	if exists(filepath.Join(c.folder, "copy", "a_volume.szplt")) {
		t.Fatal("an incomplete file has its final name")
	}
	c.proxy.expect(nil)
	c.run("case", "pull", id, "-o", "copy")
	if c.proxy.transfers("GET") != pieces-2 { // without the empty file either: nothing to fetch
		t.Fatal(c.proxy.transfers("GET"), "pieces fetched again")
	}
	c.same("first", "copy", names...)

	// More files, cat (text vs binary/oversized), and a changed one
	c.write("first/small.bin", "header\x00\x01\x02")
	if s := c.run("case", "push", "first"); !strings.Contains(s, "(--all sends them): notes/, small.bin\n") {
		t.Fatal(s)
	}
	s := c.run("case", "push", "first", "--all")
	if !strings.Contains(s, "  small.bin ") || !strings.Contains(s, "  notes/drag + lift é.md ") || strings.Contains(s, "  history.csv ") {
		t.Fatal(s)
	}
	c.run("case", "pull", id, "--only", "notes/drag + lift é.md")
	c.same("first", "case_"+id, "notes/drag + lift é.md")
	if got := c.run("case", "cat", id, "notes/drag + lift é.md"); got != "not from kawa" {
		t.Fatalf("cat: %q", got)
	}
	c.fail("not a text file", "case", "cat", id, "small.bin")
	c.fail("above --max-size", "case", "cat", id, "a_volume.szplt")
	c.write("first/metadata.json", strings.Replace(first, "4090", "5090", 1))
	c.fail("the local file differs", "case", "push", "first")

	// A case that starts from its flow file (without optional metrics)
	c.write("second/metadata.json", metadata(grid, "../first/a_000100.flow"))
	c.write("second/input.toml", input(grid))
	c.fail("give its case with --flow-from", "case", "push", "second", "-c", "case", "-l", "second")
	second := fmt.Sprint(output[api.Case](c, "case", "push", "second", "-c", "case", "-l", "second", "--flow-from", id, "--json").ID)
	c.run("case", "edit", second, "-l", "edited")
	cases := output[[]api.Case](c, "case", "ls", "-c", "case", "--input", `{"code_run_control": {"flow_file": "../first/a_000100.flow"}, "solver_parameters": {"gcr_max_projections": 30}}`, "--json")
	if len(cases) != 1 || cases[0].Label != "edited" || cases[0].System != "RTX 4090" || fmt.Sprint(*cases[0].FlowFrom) != id {
		t.Fatalf("%+v", cases)
	}

	// Deletion
	c.fail("has the rights rw, and this needs d", "case", "rm", second, "--yes")
	c.useToken("rwd")
	c.fail("gave its flow file to another case", "case", "rm", id, "--yes")
	c.fail("is used by a case", "grid", "rm", grid, "--yes")
	c.run("case", "rm", second, "--yes")
	if n := len(output[api.CaseFiles](c, "case", "show", id).Files); n != len(names)+2 {
		t.Fatal(n, "files left in the other case")
	}
	c.run("case", "rm", id, "--yes")
	c.run("grid", "rm", grid, "--yes")
}

// Transfers that fail on the way are tried again.
func TestFaults(t *testing.T) {
	t.Parallel()
	c := newClient(t)
	c.pushGrid("faults/x.lb8.ugrid")
	c.write("first/metadata.json", metadata("faults/x.lb8.ugrid", ""))
	c.write("first/input.toml", input("faults/x.lb8.ugrid"))
	c.write("first/history.csv", strings.Repeat("1.0,2.0\n", 1000))
	c.proxy.expect(map[string][]string{"PUT": {"cut", "503", "lost", "cut", "lost"}, "GET": {"lost", "503", "corrupt", "lost", "corrupt"}})
	id := fmt.Sprint(output[api.Case](c, "case", "push", "first", "-c", "faults", "-l", "x", "--json").ID)
	c.run("case", "pull", id, "-o", "copy")
	c.same("first", "copy", "metadata.json", "input.toml", "history.csv")
	if c.proxy.transfers("PUT") < 6 || c.proxy.transfers("GET") != 3+5 {
		t.Fatal("not all faults happened")
	}
	c.run("case", "rm", id, "--yes")
	c.run("grid", "rm", "faults/x.lb8.ugrid", "--yes")
}

// Each operation with each token.
func TestTokens(t *testing.T) {
	t.Parallel()
	requests := [][3]string{ // method, path, right that it needs
		{"GET", "/grids", "r"}, {"GET", "/grids/a/b.ugrid", "r"}, {"POST", "/grid-uploads", "w"}, {"POST", "/grids", "w"},
		{"DELETE", "/grids/a/b.ugrid", "d"}, {"GET", "/cases", "r"}, {"GET", "/cases/999999", "r"},
		{"POST", "/cases", "w"}, {"POST", "/cases/999999/uploads", "w"}, {"POST", "/cases/999999/complete", "w"},
		{"POST", "/cases/999999/downloads", "r"}, {"PATCH", "/cases/999999", "w"}, {"DELETE", "/cases/999999", "d"},
	}
	for _, r := range requests {
		if status, _ := request(t, "wrong", r[0], r[1], nil); status != 401 {
			t.Fatalf("%v with a wrong token: status %d", r, status)
		}
		for rights, token := range tokens {
			status, _ := request(t, token, r[0], r[1], struct{}{}) // 404 or 422 when it is allowed
			if (status == 403) == strings.Contains(rights, r[2]) || status == 401 || status >= 500 {
				t.Fatalf("%v with the rights %s: status %d", r, rights, status)
			}
		}
	}
	_, text := request(t, "", "GET", "/openapi.json", nil)
	var description struct{ Paths map[string]map[string]any }
	check(t, json.Unmarshal(text, &description))
	operations := 0
	for _, methods := range description.Paths {
		operations += len(methods)
	}
	if operations != len(requests) {
		t.Fatalf("%d operations, %d tested", operations, len(requests))
	}
}

// Names and paths that would leave their place in S4. The client never sends them.
func TestRefusedPaths(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"x.ugrid", "../x.ugrid", "a/../x.ugrid", "a/..", "/a/x.ugrid", "a\\x.ugrid", "a/x.su2",
		"a/x.y.lb8.ugrid", "a/x.ugrid.ugrid"} {
		if status, _ := request(t, tokens["rwd"], "POST", "/grid-uploads", api.GridUpload{Name: name, Bytes: 5, BcBytes: 5}); status != 422 {
			t.Fatalf("%q: status %d", name, status)
		}
	}
	for _, bc := range []string{"../x.mapbc", "a/x.mapbc", ".hidden", "noext", "x.y.mapbc", "x.lb8.ugrid"} {
		g := api.Grid{Name: "a/x.lb8.ugrid", BcFile: bc, Sha256: strings.Repeat("0", 64), Bytes: 5, Nnodes: 1, Ncells: 1}
		if status, _ := request(t, tokens["rwd"], "POST", "/grids", g); status != 422 {
			t.Fatalf("bc_file %q: status %d", bc, status)
		}
	}
	for _, path := range []string{"", "../x", "/x", "a/../x", "a//b", "a\\b", "C:/x", "a\x00b", "case.json", "x.parts/5/00001.zst"} {
		files := api.FileList{Files: []api.File{{Path: path, Bytes: 1}}}
		if status, _ := request(t, tokens["rwd"], "POST", "/cases/999999/uploads", files); status != 422 {
			t.Fatalf("%q: status %d", path, status)
		}
	}
}

// inContainer runs a command in the container of Postgres and returns its output.
func inContainer(t *testing.T, stdin []byte, args ...string) []byte {
	t.Helper()
	all := []string{"exec", "-i", "-e", "PGPORT=5432"}
	for _, name := range []string{"PGHOST", "PGUSER", "PGPASSWORD", "PGDATABASE", "S4_ENDPOINT", "S4_BUCKET", "S4_ACCESS_KEY",
		"S4_SECRET_KEY", "S4_PREFIX"} {
		all = append(all, "-e", name) // docker takes the value from its own environment
	}
	command := exec.Command("docker", append(append(all, container), args...)...)
	command.Env = serverEnv
	command.Stdin = bytes.NewReader(stdin)
	var messages bytes.Buffer
	command.Stderr = &messages
	text, err := command.Output()
	if err != nil {
		t.Fatalf("%v: %v\n%s", args, err, messages.String())
	}
	return text
}

// kawalogd makes a backup in the container, which has pg_dump. Restored in another database, it gives the same rows.
func TestBackup(t *testing.T) { // not parallel: the rows must not change
	build := exec.Command("go", "build", "-o", program("linux"), "../server")
	build.Env = append(os.Environ(), "GOOS=linux", "CGO_ENABLED=0")
	text, err := build.CombinedOutput()
	if err == nil {
		text, err = exec.Command("docker", "cp", program("linux"), container+":/tmp/kawalogd").CombinedOutput()
	}
	if err != nil {
		t.Fatal(string(text))
	}
	c := newClient(t)
	c.pushGrid("backup/x.lb8.ugrid")
	c.write("first/metadata.json", metadata("backup/x.lb8.ugrid", ""))
	c.write("first/input.toml", input("backup/x.lb8.ugrid"))
	id := fmt.Sprint(output[api.Case](c, "case", "push", "first", "-c", "backup", "-l", "saved", "--json").ID)

	inContainer(t, nil, "/tmp/kawalogd", "backup")
	keys, err := objects("backups/")
	if err != nil || len(keys) != 1 {
		t.Fatal(err, keys)
	}
	inContainer(t, nil, "psql", "-c", "drop database if exists kawalog_restored", "-c", "create database kawalog_restored")
	inContainer(t, object(t, keys[0]), "pg_restore", "--exit-on-error", "--dbname=kawalog_restored")
	rows := "select json_agg(grids order by name)::text || (select json_agg(cases order by id)::text from cases) from grids"
	before := inContainer(t, nil, "psql", "-Atc", rows)
	after := inContainer(t, nil, "psql", "-Atd", "kawalog_restored", "-c", rows)
	if !bytes.Contains(before, []byte("saved")) || !bytes.Equal(before, after) {
		t.Fatalf("%s\n%s", before, after)
	}
	c.run("case", "rm", id, "--yes")
	c.run("grid", "rm", "backup/x.lb8.ugrid", "--yes")
}
