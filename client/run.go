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
	Status     string         `json:"status"`      // converged, max_iterations or stopped
	StartedAt  time.Time      `json:"started_at"`  // start of the run
	FinishedAt time.Time      `json:"finished_at"` // end of the run
	Commit     string         `json:"commit"`      // commit of the executable
	Patched    bool           `json:"patched"`     // the source differed from it by build.patch
	System     string         `json:"system"`      // hardware that ran the solver
	Metrics    map[string]any `json:"metrics"`     // optional final scalar metrics of the solver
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
		Metrics:    m.Metrics,
		System:     m.System,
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

type runPush struct {
	Folder   string `arg:"" help:"Output folder of kawa."`
	Campaign string `short:"c" help:"Name of the set of runs that contains this run."`
	Label    string `short:"l" help:"Text that tells the difference between this run and the other runs."`
	FlowFrom *int64 `placeholder:"ID" help:"Number of the run that wrote the flow_file of the input. Use 0 if that run is not in the catalog."`
	All      bool   `help:"Send all files in the folder, not only the files of kawa."`
	JSON     bool   `help:"Show the result in JSON."`
	Transfer
}

func (*runPush) Help() string {
	return `The first push of a folder must have a campaign and a label. If the input has a flow_file, it must also have --flow-from.

The grid of the run must be in the catalog. Use "kawalog grid push" to send it.

The folder must have the file metadata.json. Kawa writes this file at the end of a run. If the file is not there, the run did not complete, and you cannot push it.

If the transfer stops, give the command again with only the folder. It sends only the missing data. Do the same to add new files to the run. You cannot replace a file that is in the catalog.`
}

func (c *runPush) Run() error {
	folder := c.Folder
	rec, err := readRecord(folder)
	if err != nil {
		return err
	}
	row, err := runRow(folder)
	if err != nil {
		return err
	}
	files, err := runFiles(folder, row.Input, c.All)
	if err != nil {
		return err
	}
	if rec.ID != 0 {
		fmt.Fprintf(os.Stderr, "run %d is this folder: adding the files that it does not have\n", rec.ID)
	} else {
		if c.Campaign == "" || c.Label == "" {
			return fmt.Errorf("give a campaign with --campaign and a label with --label")
		}
		row.Campaign = c.Campaign
		row.Label = c.Label
		row.FlowFrom, err = flowRun(row.Input, c.FlowFrom)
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
	for i, f := range files {
		paths[i] = filepath.Join(folder, filepath.FromSlash(f.Path))
	}
	err = upload(paths, plans, c.Transfer)
	if err != nil {
		return fmt.Errorf("%w\nrun %d is not complete: run the command again to resume", err, rec.ID)
	}
	var r api.Run
	err = callAgain("POST", fmt.Sprintf("/runs/%d/complete", rec.ID), list, &r)
	if err != nil {
		return err
	}
	rec.Uploaded = true
	err = writeRecord(folder, rec)
	if err != nil {
		return err
	}
	if c.JSON {
		r.Input = nil // as in run ls
		return printJSON(r)
	}
	fmt.Printf("run %d: %s, %s in S4\n", r.ID, size(r.Bytes), size(r.StoredBytes))
	return nil
}

// flowRun checks the flag --flow-from, nil if it is not given, against flow_file of the input: a run that starts from a flow
// file must say which run wrote it. It returns nil if there is none in the catalog.
func flowRun(input map[string]any, id *int64) (*int64, error) {
	control, _ := input["code_run_control"].(map[string]any)
	file, _ := control["flow_file"].(string)
	if file == "" && id != nil {
		return nil, fmt.Errorf("the run started from freestream: do not use --flow-from")
	}
	if file != "" && id == nil {
		return nil, fmt.Errorf("the run started from %s: give its run with --flow-from, 0 if it is not in the catalog", file)
	}
	if id != nil && *id == 0 {
		return nil, nil
	}
	return id, nil
}

// addRun makes the row and saves its number in the folder. The request is not repeated: if only its answer was lost, that
// would make a second run. The first one then stays without files, in run ls --incomplete.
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
		return record{}, fmt.Errorf("%w\nthe run may have been created: see kawalog run ls --incomplete", err)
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

type runPull struct {
	ID     int64    `arg:"" help:"Number of the run."`
	Only   []string `placeholder:"FILE" help:"Files to get, with commas between them. The default is all files."`
	Output string   `short:"o" help:"Folder for the files. The default is run_<id>."`
	Transfer
}

func (*runPull) Help() string {
	return `If the transfer stops, give the same command again. It gets only the missing data.

The command keeps a file that is already there and is the same. If that file is different, the command stops.`
}

func (c *runPull) Run() error {
	id, folder := c.ID, c.Output
	if folder == "" {
		folder = fmt.Sprintf("run_%d", id)
	}
	var r api.RunFiles
	err := callAgain("GET", fmt.Sprintf("/runs/%d", id), nil, &r)
	if err != nil {
		return err
	}
	rec, err := readRecord(folder)
	if err != nil {
		return err
	}
	if rec.ID != 0 && rec.ID != id {
		return fmt.Errorf("%s holds run %d", folder, rec.ID)
	}
	names := c.Only
	if len(names) == 0 {
		for _, f := range r.Files {
			names = append(names, f.Path)
		}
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
		paths[i] = filepath.Join(folder, filepath.FromSlash(d.Path))
		err = os.MkdirAll(filepath.Dir(paths[i]), 0o755)
		if err != nil {
			return err
		}
	}
	err = writeRecord(folder, record{ID: id, Uploaded: r.Uploaded})
	if err != nil {
		return err
	}
	err = download(paths, downloads, c.Transfer)
	if err != nil {
		return err
	}
	fmt.Println(folder)
	return finish(paths)
}

type runLs struct {
	Campaign   string `short:"c" help:"Show only the runs of this campaign."`
	Label      string `short:"l" help:"Show only the runs with this text in the label."`
	Grid       string `help:"Show only the runs of this grid: <family>/<file>."`
	Status     string `help:"Show only the runs with this status: converged, max_iterations or stopped."`
	Commit     string `help:"Show only the runs of this commit of kawa. You can give only the first digits."`
	Input      string `placeholder:"JSON" help:"Show only the runs whose input contains this JSON."`
	Incomplete bool   `help:"Show only the runs whose first push did not complete."`
	Limit      int    `default:"50" help:"Maximum number of runs."`
	Before     int64  `placeholder:"ID" help:"Show only the runs with a smaller number."`
	JSON       bool   `help:"Show the result in JSON, without the input of the runs."`
}

func (*runLs) Help() string {
	return `If you give more than one filter, the command shows the runs that agree with all of them.

Example of --input: '{"solver_parameters": {"gcr_max_projections": 50}}'`
}

func (c *runLs) Run() error {
	query := url.Values{"limit": {strconv.Itoa(c.Limit)}}
	filters := [][2]string{{"campaign", c.Campaign}, {"label", c.Label}, {"grid", c.Grid}, {"status", c.Status},
		{"commit", c.Commit}, {"input", c.Input}}
	for _, f := range filters {
		if f[1] != "" {
			query.Set(f[0], f[1])
		}
	}
	if c.Incomplete {
		query.Set("incomplete", "1")
	}
	if c.Before != 0 {
		query.Set("before", strconv.FormatInt(c.Before, 10))
	}
	var runs []api.Run
	err := callAgain("GET", "/runs?"+query.Encode(), nil, &runs)
	if err != nil {
		return err
	}
	if len(runs) == c.Limit { // printed after the table
		defer fmt.Fprintf(os.Stderr, "there may be more: --before %d\n", runs[len(runs)-1].ID)
	}
	if c.JSON {
		for i := range runs {
			runs[i].Input = nil // long, and in run show
		}
		return printJSON(runs)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "RUN\tCAMPAIGN\tLABEL\tGRID\tSTATUS\tCOMMIT\tSTARTED\tSIZE\tIN S4\tPUSH")
	for _, r := range runs {
		commit, push := r.Commit[:8], "done"
		if r.Patched {
			commit += "+patch"
		}
		if !r.Uploaded {
			push = "incomplete"
		}
		fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", r.ID, r.Campaign, r.Label, r.Grid, r.Status, commit,
			r.StartedAt.Format("2006-01-02 15:04"), size(r.Bytes), size(r.StoredBytes), push)
	}
	return w.Flush()
}

type runShow struct {
	ID int64 `arg:"" help:"Number of the run."`
}

func (c *runShow) Run() error {
	var r api.RunFiles
	err := callAgain("GET", fmt.Sprintf("/runs/%d", c.ID), nil, &r)
	if err != nil {
		return err
	}
	return printJSON(r)
}

type runCat struct {
	ID      int64  `arg:"" help:"Number of the run."`
	File    string `arg:"" help:"Path of the text file in the run."`
	MaxSize int64  `default:"67108864" help:"Refuse files larger than this size in bytes (default 64 MiB)."`
}

func (*runCat) Help() string {
	return `Only plain text files (UTF-8 / ASCII) are printed. Binary files and files larger than --max-size are refused.`
}

func (c *runCat) Run() error {
	if c.MaxSize < 0 {
		return fmt.Errorf("--max-size must be 0 or more")
	}
	var downloads []api.Download
	err := callAgain("POST", fmt.Sprintf("/runs/%d/downloads", c.ID), api.PathList{Paths: []string{c.File}}, &downloads)
	if err != nil {
		return err
	}
	d := downloads[0]
	if d.Bytes > c.MaxSize {
		return fmt.Errorf("%s is %s, above --max-size (%s); use kawalog run pull instead", d.Path, size(d.Bytes), size(c.MaxSize))
	}
	return cat(d, os.Stdout)
}

type runUnpushed struct {
	Folder string `arg:"" help:"Folder that contains the run folders, at any depth."`
	JSON   bool   `help:"Show the result in JSON."`
}

func (*runUnpushed) Help() string {
	return `The command looks for folders with the file metadata.json. Thus it does not show a run that did not complete.

Use this command before you delete the folder or the instance.`
}

// unpushed is a run folder that is not completely in the catalog.
type unpushed struct {
	Folder string `json:"folder"`           // run folder
	Status string `json:"status,omitempty"` // how the run ended
	Run    int64  `json:"run,omitempty"`    // number of the run, if a push has started
	Error  string `json:"error,omitempty"`  // why metadata.json cannot be read
}

// findRuns returns the run folders below folder, identified by metadata.json. It skips .git and does not look inside a
// run folder.
func findRuns(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.Name() == "metadata.json" && !e.IsDir() {
			return []string{folder}, nil
		}
	}
	var folders []string
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".git" {
			continue
		}
		more, err := findRuns(filepath.Join(folder, e.Name()))
		if err != nil {
			return nil, err
		}
		folders = append(folders, more...)
	}
	return folders, nil
}

func (c *runUnpushed) Run() error {
	folders, err := findRuns(c.Folder)
	if err != nil {
		return err
	}
	found := []unpushed{}
	for _, folder := range folders {
		var m metadata
		err = readJSON(filepath.Join(folder, "metadata.json"), &m)
		if err != nil {
			found = append(found, unpushed{Folder: folder, Error: err.Error()})
			continue
		}
		rec, err := readRecord(folder)
		if err != nil {
			return err
		}
		if !rec.Uploaded {
			found = append(found, unpushed{Folder: folder, Status: m.Status, Run: rec.ID})
		}
	}
	if c.JSON {
		return printJSON(found)
	}
	for _, u := range found {
		switch {
		case u.Error != "":
			fmt.Printf("%s  unreadable: %s\n", u.Folder, u.Error)
		case u.Run != 0:
			fmt.Printf("%s  %s, push of run %d not finished\n", u.Folder, u.Status, u.Run)
		default:
			fmt.Printf("%s  %s\n", u.Folder, u.Status)
		}
	}
	return nil
}

type runEdit struct {
	ID       int64   `arg:"" help:"Number of the run."`
	Campaign *string `short:"c" help:"New campaign."`
	Label    *string `short:"l" help:"New label."`
}

func (c *runEdit) Run() error {
	edit := api.RunEdit{Campaign: c.Campaign, Label: c.Label}
	if edit == (api.RunEdit{}) {
		return fmt.Errorf("nothing to change: give --campaign or --label")
	}
	return callAgain("PATCH", fmt.Sprintf("/runs/%d", c.ID), edit, nil)
}

type runRm struct {
	ID  int64 `arg:"" help:"Number of the run."`
	Yes bool  `short:"y" help:"Delete the run and do not ask."`
}

func (*runRm) Help() string {
	return `You cannot get the files back after this command. If another run started from a flow file of this run, the server does not delete it.`
}

func (c *runRm) Run() error {
	var r api.RunFiles
	err := callAgain("GET", fmt.Sprintf("/runs/%d", c.ID), nil, &r)
	p, answered := err.(problem)
	switch {
	case err == nil:
		total, stored := int64(0), int64(0)
		for _, f := range r.Files {
			total += f.Bytes
			stored += f.StoredBytes
			fmt.Printf("  %-40s %s\n", f.Path, size(f.Bytes))
		}
		fmt.Printf("run %d, %s, %s: %d files, %s, %s in S4\n", r.ID, r.Campaign, r.Label, len(r.Files), size(total), size(stored))
	case answered && p.Status == http.StatusNotFound:
		fmt.Printf("%s; this deletes the files that are left of it\n", p.Detail)
	default:
		return err
	}
	if !c.Yes && !confirm("Delete it? There is no way back.") {
		return fmt.Errorf("nothing deleted")
	}
	return callAgain("DELETE", fmt.Sprintf("/runs/%d", c.ID), nil, nil)
}
