// The two programs together, with Postgres and the S4 test bucket. It needs what the tests of the server need, see
// server/server_test.go; the database is kawa_test_client, and the test deletes its objects of S4 with the client.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"kawalog/api"
)

// programs is a running server and the client that uses it.
type programs struct {
	t      *testing.T
	client string   // executable
	env    []string // environment of the client, with its own home
	folder string   // working directory of the client
	server *exec.Cmd
}

func (p *programs) command(args ...string) *exec.Cmd {
	c := exec.Command(p.client, args...)
	c.Env = p.env
	c.Dir = p.folder
	return c
}

// run returns the output of a command that must succeed.
func (p *programs) run(args ...string) string {
	p.t.Helper()
	text, err := p.command(args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("kawalog %v: %v\n%s", args, err, text)
	}
	return string(text)
}

// fail runs a command that must fail with this text.
func (p *programs) fail(want string, args ...string) {
	p.t.Helper()
	text, err := p.command(args...).CombinedOutput()
	if err == nil || !strings.Contains(string(text), want) {
		p.t.Fatalf("kawalog %v: no error with %q: %v\n%s", args, want, err, text)
	}
}

func (p *programs) show(id string) api.RunFiles {
	p.t.Helper()
	var r api.RunFiles
	err := json.Unmarshal([]byte(p.run("run", "show", id)), &r)
	if err != nil {
		p.t.Fatal(err)
	}
	return r
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func start(t *testing.T) *programs {
	folder := t.TempDir()
	server := filepath.Join(folder, "kawalogd.exe")
	client := filepath.Join(folder, "kawalog.exe")
	text, err := exec.Command("go", "build", "-o", server, "../server").CombinedOutput()
	if err != nil {
		t.Fatal(string(text))
	}
	text, err = exec.Command("go", "build", "-o", client, ".").CombinedOutput()
	if err != nil {
		t.Fatal(string(text))
	}

	ctx := context.Background()
	c, err := pgx.Connect(ctx, "postgres://kawa_test:kawa_test@127.0.0.1:55432/kawa_test")
	check(t, err)
	_, err = c.Exec(ctx, "drop database if exists kawa_test_client with (force)")
	check(t, err)
	_, err = c.Exec(ctx, "create database kawa_test_client")
	check(t, err)
	c.Close(ctx)

	l, err := net.Listen("tcp", "127.0.0.1:0") // a free port
	check(t, err)
	address := l.Addr().String()
	l.Close()
	token := rand.Text()
	env := append(os.Environ(), "PGHOST=127.0.0.1", "PGPORT=55432", "PGDATABASE=kawa_test_client", "PGUSER=kawa_test",
		"PGPASSWORD=kawa_test", "S4_PREFIX=test/client-"+rand.Text()[:8]+"/", "LISTEN="+address,
		fmt.Sprintf("TOKEN_SHA256=%x", sha256.Sum256([]byte(token))))
	keys, err := os.ReadFile("../../kawa/build/s4.env")
	check(t, err)
	for _, line := range strings.Fields(strings.TrimPrefix(string(keys), "\ufeff")) {
		env = append(env, line)
	}
	c1 := exec.Command(server, "init")
	c1.Env = env
	text, err = c1.CombinedOutput()
	if err != nil {
		t.Fatal(string(text))
	}
	c2 := exec.Command(server, "serve")
	c2.Env = env
	check(t, c2.Start())
	for range 50 {
		conn, err := net.Dial("tcp", address)
		if err == nil {
			conn.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}

	home := filepath.Join(folder, "home")
	write(t, filepath.Join(home, ".kawalog", "config.json"), fmt.Sprintf(`{"server": "http://%s", "token": "%s"}`, address, token))
	return &programs{t: t, client: client, folder: folder, server: c2,
		env: append(os.Environ(), "HOME="+home, "USERPROFILE="+home)}
}

// kill stops a running program, which must not have finished yet.
func kill(t *testing.T, c *exec.Cmd) {
	t.Helper()
	check(t, c.Process.Kill())
	if c.Wait() == nil {
		t.Fatal("the program had finished before it was killed")
	}
}

// waitForPiece waits until S4 has a part of a file of a run that is being pushed.
func (p *programs) waitForPiece(folder, id, path string) {
	p.t.Helper()
	for range 600 {
		time.Sleep(50 * time.Millisecond)
		if !exists(filepath.Join(folder, recordName)) {
			continue
		}
		for _, f := range p.show(id).Files {
			if f.Path == path && f.Missing > 0 {
				return
			}
		}
	}
	p.t.Fatal("no piece after 30 s")
}

// waitForPart waits until a file that is being pulled has the end of its first piece.
func waitForPart(t *testing.T, path string, content []byte) {
	t.Helper()
	b := make([]byte, 64)
	for range 600 {
		time.Sleep(50 * time.Millisecond)
		f, err := os.Open(path)
		if err != nil {
			continue
		}
		f.ReadAt(b, api.PieceSize-64)
		f.Close()
		if bytes.Equal(b, content[api.PieceSize-64:api.PieceSize]) {
			return
		}
	}
	t.Fatal("no piece after 30 s")
}

// sameFolders compares the files of a pulled folder with the original.
func sameFolders(t *testing.T, original, pulled string, names []string) {
	t.Helper()
	files, err := listFolder(pulled, "", true)
	check(t, err)
	if len(files) != len(names)+1 { // and kawalog.json
		t.Fatal("files:", files)
	}
	for _, name := range names {
		a, err := os.ReadFile(filepath.Join(original, name))
		check(t, err)
		b, err := os.ReadFile(filepath.Join(pulled, name))
		check(t, err)
		if !bytes.Equal(a, b) {
			t.Fatal("differs:", name)
		}
	}
}

func TestEndToEnd(t *testing.T) {
	p := start(t)
	defer kill(t, p.server)
	grid := filepath.Join(p.folder, "grids", "cube", "x.lb8.ugrid")
	write(t, grid, binaryGrid(binary.LittleEndian))
	input := "[project]\nrootname = \"a\"\ngrid_file = \"../grids/cube/x.lb8.ugrid\"\n[solver_parameters]\ncfl_start = 1.0e+15\n"
	folder := filepath.Join(p.folder, "case")
	write(t, filepath.Join(folder, "metadata.json"), metadataText("converged", "true"))
	write(t, filepath.Join(folder, "input.toml"), input)
	write(t, filepath.Join(folder, "build.patch"), "patch\r\n")
	write(t, filepath.Join(folder, "history.csv"), "")
	write(t, filepath.Join(folder, "notes.md"), "not from kawa")
	volume := make([]byte, 3*api.PieceSize+4321)
	rand.Read(volume[:2*api.PieceSize]) // the rest can be compressed
	check(t, os.WriteFile(filepath.Join(folder, "a_volume.szplt"), volume, 0o644))
	names := []string{"metadata.json", "input.toml", "build.patch", "history.csv", "a_volume.szplt"}

	// Grid
	p.fail("push it first", "run", "push", "case", "-c", "test", "-l", "first")
	p.run("grid", "push", grid)
	defer p.run("grid", "rm", "cube/x.lb8.ugrid", "-yes")
	p.fail("already in the catalog", "grid", "push", grid)
	p.fail("use -o", "grid", "pull", "cube/x.lb8.ugrid")
	repository := filepath.Join(p.folder, "repository")
	check(t, os.MkdirAll(filepath.Join(repository, ".git"), 0o755))
	check(t, os.MkdirAll(filepath.Join(repository, "grids"), 0o755))
	check(t, os.MkdirAll(filepath.Join(repository, "deep", "er"), 0o755))
	c := p.command("grid", "pull", "cube/x.lb8.ugrid")
	c.Dir = filepath.Join(repository, "deep", "er")
	text, err := c.CombinedOutput()
	if err != nil {
		t.Fatal(string(text))
	}
	got, err := os.ReadFile(filepath.Join(repository, "grids", "cube", "x.lb8.ugrid"))
	if err != nil || string(got) != binaryGrid(binary.LittleEndian) {
		t.Fatal("the pulled grid differs", err)
	}

	// Push killed when the first pieces have arrived, then resumed.
	p.fail("-c and a label", "run", "push", "case")
	c = p.command("run", "push", "case", "-c", "test", "-l", "first", "-j", "1")
	check(t, c.Start())
	p.waitForPiece(folder, "1", "a_volume.szplt")
	kill(t, c)
	defer p.run("run", "rm", "1", "-yes")
	if s := p.run("run", "ls", "-incomplete"); !strings.Contains(s, "first") {
		t.Fatal(s)
	}
	if s := p.run("run", "unpushed", "."); !strings.Contains(s, "push of run 1 not finished") {
		t.Fatal(s)
	}
	p.fail("not completely uploaded", "run", "pull", "1", "-o", "early")
	t.Log(p.run("run", "push", "case"))
	r := p.show("1")
	if !r.Uploaded || len(r.Files) != len(names) || r.Status != "converged" || !r.Patched || r.Grid != "cube/x.lb8.ugrid" {
		t.Fatalf("%+v", r)
	}
	for _, f := range r.Files {
		if f.Path == "a_volume.szplt" && (f.Bytes != int64(len(volume)) || f.Stored > 2*api.PieceSize+100000) {
			t.Fatalf("%+v", f)
		}
	}
	if s := p.run("run", "unpushed", "."); s != "" {
		t.Fatal(s)
	}

	// Pull killed when the first piece is there, then resumed.
	part := filepath.Join(p.folder, "copy", "a_volume.szplt.part")
	c = p.command("run", "pull", "1", "-o", "copy", "-j", "1")
	check(t, c.Start())
	waitForPart(t, part, volume)
	kill(t, c)
	if exists(strings.TrimSuffix(part, ".part")) {
		t.Fatal("an incomplete file has its final name")
	}
	t.Log(p.run("run", "pull", "1", "-o", "copy"))
	sameFolders(t, folder, filepath.Join(p.folder, "copy"), names)
	p.run("run", "pull", "1", "-only", "history.csv,input.toml")
	sameFolders(t, folder, filepath.Join(p.folder, "run_1"), []string{"history.csv", "input.toml"})

	// Files added later, and a changed file of the same size.
	p.run("run", "push", "case", "-all")
	if r = p.show("1"); len(r.Files) != len(names)+1 {
		t.Fatalf("%+v", r.Files)
	}
	write(t, filepath.Join(folder, "build.patch"), "PATCH\r\n")
	p.fail("build.patch: the local file differs", "run", "push", "case")

	// A run that starts from the flow file of the first, one from a flow file of no known run, and a failed run
	flow := strings.Replace(input, "[solver", "[code_run_control]\nflow_file = \"../case/a_000100.flow\"\n[solver", 1)
	for _, name := range []string{"second", "third"} {
		write(t, filepath.Join(p.folder, name, "metadata.json"), metadataText("max_iterations", "false"))
		write(t, filepath.Join(p.folder, name, "input.toml"), flow)
	}
	p.fail("-flow-from", "run", "push", "second", "-c", "test", "-l", "second")
	p.run("run", "push", "second", "-c", "test", "-l", "second", "-flow-from", "1")
	p.run("run", "push", "third", "-c", "test", "-l", "third", "-flow-from", "0")
	if r = p.show("2"); r.FlowFrom == nil || *r.FlowFrom != 1 || r.Status != "max_iterations" {
		t.Fatalf("%+v", r)
	}
	if r = p.show("3"); r.FlowFrom != nil {
		t.Fatalf("%+v", r)
	}
	p.fail("gave its flow file to another run", "run", "rm", "1", "-yes")
	write(t, filepath.Join(p.folder, "failed", "input.toml"), input)
	p.fail("has failed or has not ended", "run", "push", "failed", "-c", "test", "-l", "failed")

	// List, edit, delete
	list := p.run("run", "ls", "-input", `{"solver_parameters": {"cfl_start": 1e15}}`, "-limit", "2")
	if !regexp.MustCompile(`(?s)\n3 .*\n2 .*-before 2`).MatchString(list) {
		t.Fatal(list)
	}
	p.run("run", "edit", "2", "-l", "edited")
	if r = p.show("2"); r.Label != "edited" || r.Campaign != "test" {
		t.Fatalf("%+v", r)
	}
	p.fail("nothing to change", "run", "edit", "2")
	p.fail("nothing deleted", "run", "rm", "2") // no answer to the question
	for _, id := range []string{"3", "2"} {
		p.run("run", "rm", id, "-yes")
	}
	p.fail("not in the catalog", "run", "show", "2")
}
