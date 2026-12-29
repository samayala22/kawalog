// Reading of grids and run folders.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	err := os.MkdirAll(filepath.Dir(path), 0o755)
	if err == nil {
		err = os.WriteFile(path, []byte(content), 0o644)
	}
	if err != nil {
		t.Fatal(err)
	}
}

// binaryGrid is one tetrahedron: 4 nodes, 4 triangles with a tag.
func binaryGrid(order binary.ByteOrder) string {
	var b bytes.Buffer
	binary.Write(&b, order, []int32{4, 4, 0, 1, 0, 0, 0})
	b.Write(make([]byte, 4*24+4*16+16))
	return b.String()
}

func TestGridCounts(t *testing.T) {
	folder := t.TempDir()
	text := "4 4 0 1 0 0 0\n0 0 0\n1 0 0\n0 1 0\n0 0 1\n1 2 3\n1 2 4\n2 3 4\n1 3 4\n1\n1\n1\n1\n1 2 3 4"
	good := map[string]string{"a.lb8.ugrid": binaryGrid(binary.LittleEndian),
		"a.b8.ugrid": binaryGrid(binary.BigEndian), "a.ugrid": text}
	for name, content := range good {
		write(t, filepath.Join(folder, name), content)
		nnodes, ntets, err := gridCounts(filepath.Join(folder, name))
		if err != nil || nnodes != 4 || ntets != 1 {
			t.Fatal(name, nnodes, ntets, err)
		}
	}
	pointer := "version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 5\n"
	bad := map[string]string{"b.lb8.ugrid": binaryGrid(binary.BigEndian), "c.b8.ugrid": binaryGrid(binary.LittleEndian),
		"d.lb8.ugrid": binaryGrid(binary.LittleEndian)[:200], "e.lb8.ugrid": pointer, "e.ugrid": pointer, "f.ugrid": "",
		"g.ugrid": text[:20], "h.lb8.ugrid": "123"}
	for name, content := range bad {
		write(t, filepath.Join(folder, name), content)
		_, _, err := gridCounts(filepath.Join(folder, name))
		if err == nil {
			t.Fatal(name, "accepted")
		}
	}
	grids, _ := filepath.Glob("../../kawa/grids/*/*.ugrid")
	for _, path := range grids {
		nnodes, ntets, err := gridCounts(path)
		if err != nil || nnodes == 0 || ntets == 0 {
			t.Fatal(path, nnodes, ntets, err)
		}
	}
	t.Log(len(grids), "grids of kawa read")
}

const testCommit = "b83aea9736797233e59556f5396d750db95a6c95"

func metadataText(status, patched string) string {
	return fmt.Sprintf(`{"status": "%s", "started_at": "2026-12-27T14:02:11Z", "finished_at": "2026-12-27T15:02:11Z", `+
		`"commit": "%s", "patched": %s, "gpu": "RTX 4090"}`, status, testCommit, patched)
}

func TestRunRow(t *testing.T) {
	const grid = "[project]\nrootname = \"a\"\ngrid_file = \"%s\"\n"
	cases := []struct {
		metadata string
		input    string
		grid     string // expected
		err      string // expected part of the error, "" for none
	}{
		{metadataText("converged", "false"), fmt.Sprintf(grid, "../../grids/cube/x.lb8.ugrid"), "cube/x.lb8.ugrid", ""},
		{metadataText("max_iterations", "false"), fmt.Sprintf(grid, "/root/kawa/grids/cube/x.lb8.ugrid"), "cube/x.lb8.ugrid", ""},
		{metadataText("stopped", "false"), fmt.Sprintf(grid, `C:\\kawa\\grids\\cube\\x.lb8.ugrid`), "cube/x.lb8.ugrid", ""},
		{"", fmt.Sprintf(grid, "cube/x.ugrid"), "", "has failed or has not ended"},
		{metadataText("converged", "true"), fmt.Sprintf(grid, "cube/x.ugrid"), "", "build.patch"},
		{metadataText("converged", "false"), fmt.Sprintf(grid, "x.ugrid"), "", "<family>/<file>"},
		{metadataText("converged", "false"), "[project]\n", "", "<family>/<file>"},
		{metadataText("converged", "false"), "[project", "", "input.toml"},
	}
	for i, c := range cases {
		folder := t.TempDir()
		if c.metadata != "" {
			write(t, filepath.Join(folder, "metadata.json"), c.metadata)
		}
		write(t, filepath.Join(folder, "input.toml"), c.input)
		row, err := runRow(folder)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Fatalf("case %d: %v", i, err)
			}
			continue
		}
		if err != nil || row.Grid != c.grid || row.Commit != testCommit || row.FinishedAt.Sub(row.StartedAt) != time.Hour {
			t.Fatalf("case %d: %v %+v", i, err, row)
		}
	}
}

func TestFlowRun(t *testing.T) {
	freestream := map[string]any{"code_run_control": map[string]any{"flow_file": ""}}
	flow := map[string]any{"code_run_control": map[string]any{"flow_file": "../a_000100.flow"}}
	cases := []struct {
		input map[string]any
		id    int64 // of the flag, -1 if it is not given
		want  int64 // 0 for none, -1 for an error
	}{
		{map[string]any{}, -1, 0}, {freestream, -1, 0}, {freestream, 0, -1}, {freestream, 7, -1}, {flow, -1, -1}, {flow, 0, 0}, {flow, 7, 7},
	}
	for i, c := range cases {
		id, err := flowRun(c.input, c.id)
		if (err != nil) != (c.want == -1) || (id != nil) != (c.want > 0) || (id != nil && *id != c.want) {
			t.Fatalf("case %d: %v %v", i, id, err)
		}
	}
}

func TestRunFiles(t *testing.T) {
	folder := t.TempDir()
	kawa := "a_000100.flow a_surface.szplt a_volume.szplt build.patch console.log gcr.log history.csv input.toml metadata.json " +
		"wall_lines.csv wall_lines.szplt"
	other := "b_000100.flow a_000100.flow.tmp kawa.stop dump/u.bin notes.md plots/a.png"
	for _, name := range strings.Fields(kawa + " " + other + " kawalog.json run.json a_volume.szplt.part") {
		write(t, filepath.Join(folder, name), name)
	}
	input := map[string]any{"project": map[string]any{"rootname": "a"}}
	for _, all := range []bool{false, true} {
		files, err := runFiles(folder, input, all)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, f := range files {
			found[f.Path] = true
			if f.Bytes != int64(len(f.Path)) {
				t.Fatal(f)
			}
		}
		want := strings.Fields(kawa)
		if all {
			want = append(want, strings.Fields(other)...)
		}
		for _, name := range want {
			if !found[name] {
				t.Fatal("missing", name)
			}
		}
		if len(found) != len(want) {
			t.Fatal("too many files:", found)
		}
	}
}
