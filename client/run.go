// Runs: from the folder written by kawa to the row and files of the catalog, and back.
package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/pelletier/go-toml/v2"

	"kawalog/api"
)

// recordName is the file of a run folder that tells which run of the catalog it is.
const recordName = "kawalog.json"

type record struct {
	ID       int64 `json:"id"`       // number of the run
	Uploaded bool  `json:"uploaded"` // the push is finished
}

// metadata is the content of metadata.json, which kawa writes last: a run without it has failed or has not ended.
type metadata struct {
	Status     string    `json:"status"`      // converged, max_iterations or stopped
	StartedAt  time.Time `json:"started_at"`  // start of the run
	FinishedAt time.Time `json:"finished_at"` // end of the run
	Commit     string    `json:"commit"`      // commit of the executable
	Patched    bool      `json:"patched"`     // the source differed from it by build.patch
	Gpu        string    `json:"gpu"`         // name of the GPU
}

func readJSON(path string, out any) error {
	text, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	err = json.Unmarshal(text, out)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func writeRecord(folder string, r record) error {
	text, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(folder, recordName), append(text, '\n'), 0o644)
}

// readRecord returns an empty record if the folder has none.
func readRecord(folder string) (record, error) {
	var r record
	err := readJSON(filepath.Join(folder, recordName), &r)
	if errors.Is(err, os.ErrNotExist) {
		return r, nil
	}
	return r, err
}

// exists tells whether there is a file or folder.
func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// gitPointer tells whether a file is only a git LFS pointer, which a grid pulled from the catalog replaces.
func gitPointer(path string, info fs.FileInfo) bool {
	if info.Size() > 1024 {
		return false
	}
	text, err := os.ReadFile(path)
	return err == nil && strings.HasPrefix(string(text), "version https://git-lfs")
}

func sha256File(path string) (hash string, bytes int64, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	bytes, err = io.Copy(h, f)
	return fmt.Sprintf("%x", h.Sum(nil)), bytes, err
}

// runRow makes the row of a run from the files of its folder. The caller adds what comes from the command line.
func runRow(folder string) (api.RunRow, error) {
	var row api.RunRow
	var m metadata
	err := readJSON(filepath.Join(folder, "metadata.json"), &m)
	if errors.Is(err, os.ErrNotExist) {
		return row, fmt.Errorf("%s has no metadata.json: the run has failed or has not ended", folder)
	}
	if err != nil {
		return row, err
	}
	if m.Patched && !exists(filepath.Join(folder, "build.patch")) {
		return row, fmt.Errorf("the source was modified, but build.patch is missing")
	}
	input, grid, err := readInput(folder)
	if err != nil {
		return row, err
	}
	row = api.RunRow{
		Grid:       grid,
		Commit:     m.Commit,
		Patched:    m.Patched,
		Input:      input,
		Gpu:        m.Gpu,
		Status:     m.Status,
		StartedAt:  m.StartedAt,
		FinishedAt: m.FinishedAt,
	}
	return row, nil
}

// readInput reads input.toml and the name of its grid.
func readInput(folder string) (input map[string]any, grid string, err error) {
	text, err := os.ReadFile(filepath.Join(folder, "input.toml"))
	if err != nil {
		return nil, "", err
	}
	err = toml.Unmarshal(text, &input)
	if err != nil {
		return nil, "", fmt.Errorf("input.toml: %w", err)
	}
	project, _ := input["project"].(map[string]any)
	file, _ := project["grid_file"].(string)
	file = strings.ReplaceAll(file, `\`, "/")
	if !strings.Contains(file, "/") {
		return nil, "", fmt.Errorf("grid_file must be the path of a grid <family>/<file>, not %q", file)
	}
	return input, path.Base(path.Dir(file)) + "/" + path.Base(file), nil
}

// produced tells whether kawa writes a file of this name, or reads it as its input. When kawa gains a new output file,
// add it here.
func produced(name, rootname string) bool {
	switch name {
	case "input.toml", "metadata.json", "build.patch", "history.csv", "wall_lines.csv", "wall_lines.szplt",
		rootname + "_surface.szplt", rootname + "_volume.szplt":
		return true
	}
	return strings.HasSuffix(name, ".log") || // gcr.log and the console output
		(strings.HasPrefix(name, rootname+"_") && strings.HasSuffix(name, ".flow"))
}

// runFiles lists the files to push: those of kawa, or all with the folders below.
func runFiles(folder string, input map[string]any, all bool) ([]api.File, error) {
	project, _ := input["project"].(map[string]any)
	rootname, given := project["rootname"].(string)
	if !given {
		rootname = "default" // as in kawa
	}
	var files []api.File
	entries, err := listFolder(folder, "", all)
	if err != nil {
		return nil, err
	}
	for _, f := range entries {
		if f.Path == recordName || f.Path == api.RunCopy || strings.HasSuffix(f.Path, ".part") {
			continue
		}
		if !all && !produced(f.Path, rootname) {
			continue
		}
		err := api.CheckPath(f.Path)
		if err != nil {
			return nil, err
		}
		files = append(files, f)
	}
	return files, nil
}

// listFolder lists the files of folder/below, and of the folders in it if deep. Links to files count as files.
func listFolder(folder, below string, deep bool) ([]api.File, error) {
	entries, err := os.ReadDir(filepath.Join(folder, below))
	if err != nil {
		return nil, err
	}
	var files []api.File
	for _, e := range entries {
		name := path.Join(below, e.Name())
		if e.IsDir() {
			if deep {
				more, err := listFolder(folder, name, deep)
				if err != nil {
					return nil, err
				}
				files = append(files, more...)
			}
			continue
		}
		info, err := os.Stat(filepath.Join(folder, name))
		if err != nil {
			return nil, err
		}
		if info.Mode().IsRegular() {
			files = append(files, api.File{Path: name, Bytes: info.Size()})
		}
	}
	return files, nil
}

func runPush(args []string) error {
	flags := newFlags("run push")
	campaign := flags.String("c", "", "campaign: set of runs it belongs to")
	label := flags.String("l", "", "label: what makes this run different from the others")
	flowFrom := flags.Int64("flow-from", -1, "number of the run that wrote its flow_file; 0 if it is not in the catalog")
	all := flags.Bool("all", false, "also the files that kawa did not write")
	workers := workersFlag(flags)
	folder, err := parseAfter(flags, args, "the run folder")
	if err != nil {
		return err
	}
	rec, err := readRecord(folder)
	if err != nil {
		return err
	}
	row, err := runRow(folder)
	if err != nil {
		return err
	}
	files, err := runFiles(folder, row.Input, *all)
	if err != nil {
		return err
	}
	if rec.ID != 0 {
		fmt.Printf("run %d is this folder: adding the files that it does not have\n", rec.ID)
	} else {
		if *campaign == "" || *label == "" {
			return fmt.Errorf("give a campaign with -c and a label with -l")
		}
		row.Campaign = *campaign
		row.Label = *label
		row.FlowFrom, err = flowRun(row.Input, *flowFrom)
		if err != nil {
			return err
		}
		rec, err = addRun(folder, row)
		if err != nil {
			return err
		}
	}

	list := api.FileList{Files: files}
	var plans []api.UploadPlan
	err = callAgain("POST", fmt.Sprintf("/runs/%d/uploads", rec.ID), list, &plans)
	if err != nil {
		return err
	}
	paths := make([]string, len(files))
	total := int64(0)
	for i, f := range files {
		paths[i] = filepath.Join(folder, filepath.FromSlash(f.Path))
		total += f.Bytes
	}
	err = upload(paths, plans, *workers)
	if err != nil {
		return fmt.Errorf("%w\nrun %d is not complete: run the command again to resume", err, rec.ID)
	}
	err = callAgain("POST", fmt.Sprintf("/runs/%d/complete", rec.ID), list, nil)
	if err != nil {
		return err
	}
	rec.Uploaded = true
	err = writeRecord(folder, rec)
	if err != nil {
		return err
	}
	fmt.Printf("run %d: %d files, %s\n", rec.ID, len(files), size(total))
	return nil
}

// flowRun checks the flag -flow-from, -1 if it is not given, against flow_file of the input: a run that starts from a flow
// file must say which run wrote it. It returns nil if there is none in the catalog.
func flowRun(input map[string]any, id int64) (*int64, error) {
	control, _ := input["code_run_control"].(map[string]any)
	file, _ := control["flow_file"].(string)
	if file == "" && id != -1 {
		return nil, fmt.Errorf("the run started from freestream: do not use -flow-from")
	}
	if file != "" && id < 0 {
		return nil, fmt.Errorf("the run started from %s: give its run with -flow-from, 0 if it is not in the catalog", file)
	}
	if id <= 0 {
		return nil, nil
	}
	return &id, nil
}

// addRun makes the row and saves its number in the folder. The request is not repeated: if only its answer was lost, that
// would make a second run. The first one then stays without files, in run ls -incomplete.
func addRun(folder string, row api.RunRow) (record, error) {
	var grids []api.Grid
	err := callAgain("GET", "/grids", nil, &grids)
	if err != nil {
		return record{}, err
	}
	if !hasGrid(grids, row.Grid) {
		return record{}, fmt.Errorf("grid %s is not in the catalog: push it first with kawalog grid push", row.Grid)
	}
	var id api.RunID
	err = call("POST", "/runs", row, &id)
	var p problem
	if err != nil && !errors.As(err, &p) {
		return record{}, fmt.Errorf("%w\nthe run may have been created: see kawalog run ls -incomplete", err)
	}
	if err != nil {
		return record{}, err
	}
	rec := record{ID: id.ID}
	return rec, writeRecord(folder, rec)
}

func hasGrid(grids []api.Grid, name string) bool {
	for _, g := range grids {
		if g.Name == name {
			return true
		}
	}
	return false
}

func runPull(args []string) error {
	flags := newFlags("run pull")
	only := flags.String("only", "", "files to pull, separated by commas; all by default")
	folder := flags.String("o", "", "folder for the files, run_<id> by default")
	workers := workersFlag(flags)
	text, err := parseAfter(flags, args, "the number of the run")
	if err != nil {
		return err
	}
	id, err := parseID(text)
	if err != nil {
		return err
	}
	if *folder == "" {
		*folder = "run_" + text
	}
	var r api.RunFiles
	err = callAgain("GET", fmt.Sprintf("/runs/%d", id), nil, &r)
	if err != nil {
		return err
	}
	rec, err := readRecord(*folder)
	if err != nil {
		return err
	}
	if rec.ID != 0 && rec.ID != id {
		return fmt.Errorf("%s holds run %d", *folder, rec.ID)
	}
	var names []string
	for _, f := range r.Files {
		names = append(names, f.Path)
	}
	if *only != "" {
		names = strings.Split(*only, ",")
	}
	if len(names) == 0 {
		return fmt.Errorf("run %d has no files", id)
	}
	var downloads []api.Download
	err = callAgain("POST", fmt.Sprintf("/runs/%d/downloads", id), api.PathList{Paths: names}, &downloads)
	if err != nil {
		return err
	}
	paths := make([]string, len(downloads))
	for i, d := range downloads {
		if !filepath.IsLocal(filepath.FromSlash(d.Path)) {
			return fmt.Errorf("the server gave a path outside of the folder: %q", d.Path)
		}
		paths[i] = filepath.Join(*folder, filepath.FromSlash(d.Path))
		err = os.MkdirAll(filepath.Dir(paths[i]), 0o755)
		if err != nil {
			return err
		}
	}
	err = writeRecord(*folder, record{ID: id, Uploaded: r.Uploaded})
	if err != nil {
		return err
	}
	err = download(paths, downloads, *workers)
	if err != nil {
		return err
	}
	fmt.Println(*folder)
	return finish(paths)
}

func runLs(args []string) error {
	flags := newFlags("run ls")
	names := []string{"campaign", "grid", "status", "commit", "label", "input"}
	values := make([]*string, len(names))
	for i, name := range names {
		values[i] = flags.String(name, "", "only the runs with this "+name)
	}
	incomplete := flags.Bool("incomplete", false, "only the runs whose push is not finished")
	limit := flags.Int("limit", 50, "number of runs")
	before := flags.Int64("before", 0, "only the runs below this number")
	err := parse(flags, args)
	if err != nil {
		return err
	}
	query := url.Values{"limit": {strconv.Itoa(*limit)}}
	for i, name := range names {
		if *values[i] != "" {
			query.Set(name, *values[i])
		}
	}
	if *incomplete {
		query.Set("incomplete", "1")
	}
	if *before != 0 {
		query.Set("before", strconv.FormatInt(*before, 10))
	}
	var runs []api.Run
	err = callAgain("GET", "/runs?"+query.Encode(), nil, &runs)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tCAMPAIGN\tLABEL\tGRID\tSTATUS\tCOMMIT\tSTARTED\tPUSH")
	for _, r := range runs {
		commit, push := r.Commit[:8], "done"
		if r.Patched {
			commit += "+patch"
		}
		if !r.Uploaded {
			push = "incomplete"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Campaign, r.Label, r.Grid, r.Status, commit,
			r.StartedAt.Format("2006-01-02 15:04"), push)
	}
	err = w.Flush()
	if len(runs) == *limit {
		fmt.Printf("there may be more: -before %d\n", runs[len(runs)-1].ID)
	}
	return err
}

func runShow(args []string) error {
	text, err := parseAfter(newFlags("run show"), args, "the number of the run")
	if err != nil {
		return err
	}
	id, err := parseID(text)
	if err != nil {
		return err
	}
	var r api.RunFiles
	err = callAgain("GET", fmt.Sprintf("/runs/%d", id), nil, &r)
	if err != nil {
		return err
	}
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(r)
}

func runUnpushed(args []string) error {
	folder, err := parseAfter(newFlags("run unpushed"), args, "the folder to search")
	if err != nil {
		return err
	}
	files, err := listFolder(folder, "", true)
	if err != nil {
		return err
	}
	for _, f := range files {
		if path.Base(f.Path) != "metadata.json" {
			continue
		}
		run := filepath.Join(folder, filepath.FromSlash(path.Dir(f.Path)))
		var m metadata
		err = readJSON(filepath.Join(run, "metadata.json"), &m)
		if err != nil {
			fmt.Printf("%s  unreadable: %v\n", run, err)
			continue
		}
		rec, err := readRecord(run)
		if err != nil {
			return err
		}
		switch {
		case rec.ID == 0:
			fmt.Printf("%s  %s\n", run, m.Status)
		case !rec.Uploaded:
			fmt.Printf("%s  %s, push of run %d not finished\n", run, m.Status, rec.ID)
		}
	}
	return nil
}

func runEdit(args []string) error {
	flags := newFlags("run edit")
	var campaign, label optionalText
	flags.Var(&campaign, "c", "campaign")
	flags.Var(&label, "l", "label")
	text, err := parseAfter(flags, args, "the number of the run")
	if err != nil {
		return err
	}
	id, err := parseID(text)
	if err != nil {
		return err
	}
	edit := api.RunEdit{Campaign: campaign.value, Label: label.value}
	if edit == (api.RunEdit{}) {
		return fmt.Errorf("nothing to change: give -c or -l")
	}
	return callAgain("PATCH", fmt.Sprintf("/runs/%d", id), edit, nil)
}

func runRm(args []string) error {
	flags := newFlags("run rm")
	yes := flags.Bool("yes", false, "do not ask")
	text, err := parseAfter(flags, args, "the number of the run")
	if err != nil {
		return err
	}
	id, err := parseID(text)
	if err != nil {
		return err
	}
	var r api.RunFiles
	err = callAgain("GET", fmt.Sprintf("/runs/%d", id), nil, &r)
	p, answered := err.(problem)
	switch {
	case err == nil:
		total, stored := int64(0), int64(0)
		for _, f := range r.Files {
			total += f.Bytes
			stored += f.Stored
			fmt.Printf("  %-40s %s\n", f.Path, size(f.Bytes))
		}
		fmt.Printf("run %d, %s, %s: %d files, %s, %s in S4\n", r.ID, r.Campaign, r.Label, len(r.Files), size(total), size(stored))
	case answered && p.Status == http.StatusNotFound:
		fmt.Printf("%s; this deletes the files that are left of it\n", p.Detail)
	default:
		return err
	}
	if !*yes && !confirm("Delete it? There is no way back.") {
		return fmt.Errorf("nothing deleted")
	}
	return callAgain("DELETE", fmt.Sprintf("/runs/%d", id), nil, nil)
}
