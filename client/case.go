// Cases: from the folder written by kawa to the row and files of the catalog, and back.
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

	"kawalog/api"
)

// recordName is the file of a case folder that tells which case of the catalog it is.
const recordName = "kawalog.json"

type record struct {
	ID       int64 `json:"id"`       // number of the case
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
	Config     map[string]any `json:"config"`      // all input parameters, defaults included, in the tables of input.toml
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

// caseRow makes the row of a case from the files of its folder. The caller adds what comes from the command line.
func caseRow(folder string) (api.CaseRow, error) {
	var row api.CaseRow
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
	if m.Config == nil {
		return row, fmt.Errorf("metadata.json has no config: this build of kawa is too old")
	}
	grid, err := caseGrid(m.Config)
	if err != nil {
		return row, err
	}
	row = api.CaseRow{
		Grid:       grid,
		Commit:     m.Commit,
		Patched:    m.Patched,
		Input:      m.Config,
		Metrics:    m.Metrics,
		System:     m.System,
		Status:     m.Status,
		StartedAt:  m.StartedAt,
		FinishedAt: m.FinishedAt,
	}
	return row, nil
}

// caseGrid gives the name in the catalog of the grid of a case.
func caseGrid(input map[string]any) (string, error) {
	project, _ := input["project"].(map[string]any)
	file, _ := project["grid_file"].(string)
	file = strings.ReplaceAll(file, `\`, "/")
	if !strings.Contains(file, "/") {
		return "", fmt.Errorf("grid_file must be the path of a grid <family>/<file>, not %q", file)
	}
	return path.Base(path.Dir(file)) + "/" + path.Base(file), nil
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

// caseFiles lists the files to push: those of kawa, or all with the folders below. skipped are the other names.
func caseFiles(folder string, input map[string]any, all bool) (files []api.File, skipped []string, err error) {
	project, _ := input["project"].(map[string]any)
	rootname, _ := project["rootname"].(string)
	entries, err := listFolder(folder, "", all)
	if err != nil {
		return nil, nil, err
	}
	for _, f := range entries {
		if f.Path == recordName || f.Path == api.CaseCopy || strings.HasSuffix(f.Path, ".part") {
			continue
		}
		if !all && !produced(f.Path, rootname) {
			skipped = append(skipped, f.Path)
			continue
		}
		err := api.CheckPath(f.Path)
		if err != nil {
			return nil, nil, err
		}
		files = append(files, f)
	}
	return files, skipped, nil
}

// listFolder lists the files of folder/below. If deep, it lists those of the folders in it too; otherwise it gives the
// names of these folders, with / at the end. Links to files count as files.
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
			} else {
				files = append(files, api.File{Path: name + "/"})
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

type casePush struct {
	Folder   string `arg:"" help:"Output folder of kawa."`
	Campaign string `short:"c" help:"Name of the set of cases that contains this case."`
	Label    string `short:"l" help:"Text that tells the difference between this case and the other cases."`
	FlowFrom *int64 `placeholder:"ID" help:"Number of the case that wrote the flow_file of the input. Use 0 if that case is not in the catalog."`
	All      bool   `help:"Send all files in the folder, not only the files of kawa."`
	JSON     bool   `help:"Show the result in JSON."`
	Transfer
}

func (*casePush) Help() string {
	return `The first push of a folder must have a campaign and a label. If the input has a flow_file, it must also have --flow-from.

The grid of the case must be in the catalog. Use "kawalog grid push" to send it.

The folder must have the file metadata.json. Kawa writes this file at the end of a run. If the file is not there, the run did not complete, and you cannot push it.

The command shows the files that it sent, and the names in the folder that it did not send.

If the transfer stops, give the command again with only the folder. It sends only the missing data. Do the same to add new files to the case. You cannot replace a file that is in the catalog.`
}

func (c *casePush) Run() error {
	folder := c.Folder
	rec, err := readRecord(folder)
	if err != nil {
		return err
	}
	row, err := caseRow(folder)
	if err != nil {
		return err
	}
	files, skipped, err := caseFiles(folder, row.Input, c.All)
	if err != nil {
		return err
	}
	if rec.ID != 0 {
		fmt.Fprintf(os.Stderr, "case %d is this folder: adding the files that it does not have\n", rec.ID)
	} else {
		if c.Campaign == "" || c.Label == "" {
			return fmt.Errorf("give a campaign with --campaign and a label with --label")
		}
		row.Campaign = c.Campaign
		row.Label = c.Label
		row.FlowFrom, err = flowCase(row.Input, c.FlowFrom)
		if err != nil {
			return err
		}
		rec, err = addCase(folder, row)
		if err != nil {
			return err
		}
	}

	list := api.FileList{Files: files}
	var plans []api.UploadPlan
	err = callAgain("POST", fmt.Sprintf("/cases/%d/uploads", rec.ID), list, &plans)
	if err != nil {
		return err
	}
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = filepath.Join(folder, filepath.FromSlash(f.Path))
	}
	err = upload(paths, plans, c.Transfer)
	if err != nil {
		return fmt.Errorf("%w\ncase %d is not complete: run the command again to resume", err, rec.ID)
	}
	var r api.Case
	err = callAgain("POST", fmt.Sprintf("/cases/%d/complete", rec.ID), list, &r)
	if err != nil {
		return err
	}
	rec.Uploaded = true
	err = writeRecord(folder, rec)
	if err != nil {
		return err
	}
	if len(skipped) > 0 {
		fmt.Fprintf(os.Stderr, "not sent, since they are not files of kawa (--all sends them): %s\n", strings.Join(skipped, ", "))
	}
	if c.JSON {
		r.Input = nil // as in case ls
		return printJSON(r)
	}
	for i, plan := range plans {
		if len(plan.Missing) > 0 {
			fmt.Printf("  %-40s %s\n", files[i].Path, size(files[i].Bytes))
		}
	}
	fmt.Printf("case %d: %s, %s in S4\n", r.ID, size(r.Bytes), size(r.StoredBytes))
	return nil
}

// flowCase checks the flag --flow-from, nil if it is not given, against flow_file of the input: a case that starts from
// a flow file must say which case wrote it. It returns nil if there is none in the catalog.
func flowCase(input map[string]any, id *int64) (*int64, error) {
	control, _ := input["code_run_control"].(map[string]any)
	file, _ := control["flow_file"].(string)
	if file == "" && id != nil {
		return nil, fmt.Errorf("the case started from freestream: do not use --flow-from")
	}
	if file != "" && id == nil {
		return nil, fmt.Errorf("the case started from %s: give its case with --flow-from, 0 if it is not in the catalog", file)
	}
	if id != nil && *id == 0 {
		return nil, nil
	}
	return id, nil
}

// addCase makes the row and saves its number in the folder. The request is not repeated: if only its answer was lost,
// that would make a second case. The first one then stays without files, in case ls --incomplete.
func addCase(folder string, row api.CaseRow) (record, error) {
	var grids []api.Grid
	err := callAgain("GET", "/grids", nil, &grids)
	if err != nil {
		return record{}, err
	}
	if !hasGrid(grids, row.Grid) {
		return record{}, fmt.Errorf("grid %s is not in the catalog: push it first with kawalog grid push", row.Grid)
	}
	var id api.CaseID
	err = call("POST", "/cases", row, &id)
	var p problem
	if err != nil && !errors.As(err, &p) {
		return record{}, fmt.Errorf("%w\nthe case may have been created: see kawalog case ls --incomplete", err)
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

type casePull struct {
	ID     int64    `arg:"" help:"Number of the case."`
	Only   []string `placeholder:"FILE" help:"Files to get, with commas between them. The default is all files."`
	Output string   `short:"o" help:"Folder for the files. The default is case_<id>."`
	Transfer
}

func (*casePull) Help() string {
	return `If the transfer stops, give the same command again. It gets only the missing data.

The command keeps a file that is already there and is the same. If that file is different, the command stops.`
}

func (c *casePull) Run() error {
	id, folder := c.ID, c.Output
	if folder == "" {
		folder = fmt.Sprintf("case_%d", id)
	}
	var r api.CaseFiles
	err := callAgain("GET", fmt.Sprintf("/cases/%d", id), nil, &r)
	if err != nil {
		return err
	}
	rec, err := readRecord(folder)
	if err != nil {
		return err
	}
	if rec.ID != 0 && rec.ID != id {
		return fmt.Errorf("%s holds case %d", folder, rec.ID)
	}
	names := c.Only
	if len(names) == 0 {
		for _, f := range r.Files {
			names = append(names, f.Path)
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("case %d has no files", id)
	}
	var downloads []api.Download
	err = callAgain("POST", fmt.Sprintf("/cases/%d/downloads", id), api.PathList{Paths: names}, &downloads)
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

type caseLs struct {
	Campaign   string `short:"c" help:"Show only the cases of this campaign."`
	Label      string `short:"l" help:"Show only the cases with this text in the label."`
	Grid       string `help:"Show only the cases of this grid: <family>/<file>."`
	Status     string `help:"Show only the cases with this status: converged, max_iterations or stopped."`
	Commit     string `help:"Show only the cases of this commit of kawa. You can give only the first digits."`
	Input      string `placeholder:"JSON" help:"Show only the cases whose input contains this JSON."`
	Incomplete bool   `help:"Show only the cases whose first push did not complete."`
	Limit      int    `default:"50" help:"Maximum number of cases."`
	Before     int64  `placeholder:"ID" help:"Show only the cases with a smaller number."`
	JSON       bool   `help:"Show the result in JSON, without the input of the cases."`
}

func (*caseLs) Help() string {
	return `If you give more than one filter, the command shows the cases that agree with all of them.

Example of --input: '{"solver_parameters": {"gcr_max_projections": 50}}'`
}

func (c *caseLs) Run() error {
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
	var cases []api.Case
	err := callAgain("GET", "/cases?"+query.Encode(), nil, &cases)
	if err != nil {
		return err
	}
	if len(cases) == c.Limit { // printed after the table
		defer fmt.Fprintf(os.Stderr, "there may be more: --before %d\n", cases[len(cases)-1].ID)
	}
	if c.JSON {
		for i := range cases {
			cases[i].Input = nil // long, and in case show
		}
		return printJSON(cases)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "CASE\tCAMPAIGN\tLABEL\tGRID\tSTATUS\tITER\tWALL\tCX\tCY\tCZ\tCOMMIT\tSTARTED\tSIZE")
	incomplete := false
	for _, r := range cases {
		id, commit := strconv.FormatInt(r.ID, 10), r.Commit[:8]
		if !r.Uploaded {
			id += "*"
			incomplete = true
		}
		if r.Patched {
			commit += "+patch"
		}
		wall := time.Duration(r.WallSeconds) * time.Second
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", id, r.Campaign, r.Label, r.Grid, r.Status,
			metric(r, "iteration", "%.0f"), wall, metric(r, "cx", "%.5g"), metric(r, "cy", "%.5g"), metric(r, "cz", "%.5g"),
			commit, r.StartedAt.Format("2006-01-02 15:04"), size(r.Bytes))
	}
	err = w.Flush()
	if incomplete {
		fmt.Fprintln(os.Stderr, "* not all files are in the catalog: give the command case push again on the folder of the case")
	}
	return err
}

// metric writes a metric of a case, or - if the solver did not give it.
func metric(r api.Case, name, format string) string {
	value, given := r.Metrics[name].(float64)
	if !given {
		return "-"
	}
	return fmt.Sprintf(format, value)
}

type caseShow struct {
	ID int64 `arg:"" help:"Number of the case."`
}

func (c *caseShow) Run() error {
	var r api.CaseFiles
	err := callAgain("GET", fmt.Sprintf("/cases/%d", c.ID), nil, &r)
	if err != nil {
		return err
	}
	return printJSON(r)
}

type caseCat struct {
	ID      int64  `arg:"" help:"Number of the case."`
	File    string `arg:"" help:"Path of the text file in the case."`
	MaxSize int64  `default:"67108864" help:"Refuse files larger than this size in bytes (default 64 MiB)."`
}

func (*caseCat) Help() string {
	return `Only plain text files (UTF-8 / ASCII) are printed. Binary files and files larger than --max-size are refused.`
}

func (c *caseCat) Run() error {
	if c.MaxSize < 0 {
		return fmt.Errorf("--max-size must be 0 or more")
	}
	var downloads []api.Download
	err := callAgain("POST", fmt.Sprintf("/cases/%d/downloads", c.ID), api.PathList{Paths: []string{c.File}}, &downloads)
	if err != nil {
		return err
	}
	d := downloads[0]
	if d.Bytes > c.MaxSize {
		return fmt.Errorf("%s is %s, above --max-size (%s); use kawalog case pull instead", d.Path, size(d.Bytes), size(c.MaxSize))
	}
	return cat(d, os.Stdout)
}

type caseUnpushed struct {
	Folder string `arg:"" help:"Folder that contains the case folders, at any depth."`
	JSON   bool   `help:"Show the result in JSON."`
}

func (*caseUnpushed) Help() string {
	return `The command shows the folders with the file metadata.json that are not completely in the catalog.

It also gives a warning for each folder that has input.toml and history.csv, but not metadata.json. That run has not ended, or it has failed.

Use this command before you delete the folder or the instance.`
}

// unpushed is a case folder that is not completely in the catalog.
type unpushed struct {
	Folder  string `json:"folder"`            // case folder
	Status  string `json:"status,omitempty"`  // how the run ended
	Case    int64  `json:"case,omitempty"`    // number of the case, if a push has started
	Warning string `json:"warning,omitempty"` // why it cannot be pushed
}

// findCases returns the case folders below folder, identified by metadata.json, and those of runs that have not ended or
// have failed, identified by input.toml and history.csv. It skips .git and does not look inside a folder with
// metadata.json.
func findCases(folder string) ([]string, error) {
	entries, err := os.ReadDir(folder)
	if err != nil {
		return nil, err
	}
	if exists(filepath.Join(folder, "metadata.json")) {
		return []string{folder}, nil
	}
	var folders []string
	if exists(filepath.Join(folder, "input.toml")) && exists(filepath.Join(folder, "history.csv")) {
		folders = append(folders, folder)
	}
	for _, e := range entries {
		if !e.IsDir() || e.Name() == ".git" {
			continue
		}
		more, err := findCases(filepath.Join(folder, e.Name()))
		if err != nil {
			return nil, err
		}
		folders = append(folders, more...)
	}
	return folders, nil
}

func (c *caseUnpushed) Run() error {
	folders, err := findCases(c.Folder)
	if err != nil {
		return err
	}
	found := []unpushed{}
	for _, folder := range folders {
		var m metadata
		err = readJSON(filepath.Join(folder, "metadata.json"), &m)
		if errors.Is(err, os.ErrNotExist) {
			found = append(found, unpushed{Folder: folder, Warning: "no metadata.json: the run has not ended, or it has failed"})
			continue
		}
		if err != nil {
			found = append(found, unpushed{Folder: folder, Warning: err.Error()})
			continue
		}
		rec, err := readRecord(folder)
		if err != nil {
			return err
		}
		if !rec.Uploaded {
			found = append(found, unpushed{Folder: folder, Status: m.Status, Case: rec.ID})
		}
	}
	if c.JSON {
		return printJSON(found)
	}
	for _, u := range found {
		switch {
		case u.Warning != "":
			fmt.Printf("%s  warning: %s\n", u.Folder, u.Warning)
		case u.Case != 0:
			fmt.Printf("%s  %s, push of case %d not finished\n", u.Folder, u.Status, u.Case)
		default:
			fmt.Printf("%s  %s\n", u.Folder, u.Status)
		}
	}
	return nil
}

type caseEdit struct {
	ID       int64   `arg:"" help:"Number of the case."`
	Campaign *string `short:"c" help:"New campaign."`
	Label    *string `short:"l" help:"New label."`
}

func (c *caseEdit) Run() error {
	edit := api.CaseEdit{Campaign: c.Campaign, Label: c.Label}
	if edit == (api.CaseEdit{}) {
		return fmt.Errorf("nothing to change: give --campaign or --label")
	}
	return callAgain("PATCH", fmt.Sprintf("/cases/%d", c.ID), edit, nil)
}

type caseRm struct {
	ID  int64 `arg:"" help:"Number of the case."`
	Yes bool  `short:"y" help:"Delete the case and do not ask."`
}

func (*caseRm) Help() string {
	return `You cannot get the files back after this command. If another case started from a flow file of this case, the server does not delete it.`
}

func (c *caseRm) Run() error {
	var r api.CaseFiles
	err := callAgain("GET", fmt.Sprintf("/cases/%d", c.ID), nil, &r)
	p, answered := err.(problem)
	switch {
	case err == nil:
		total, stored := int64(0), int64(0)
		for _, f := range r.Files {
			total += f.Bytes
			stored += f.StoredBytes
			fmt.Printf("  %-40s %s\n", f.Path, size(f.Bytes))
		}
		fmt.Printf("case %d, %s, %s: %d files, %s, %s in S4\n", r.ID, r.Campaign, r.Label, len(r.Files), size(total), size(stored))
	case answered && p.Status == http.StatusNotFound:
		fmt.Printf("%s; this deletes the files that are left of it\n", p.Detail)
	default:
		return err
	}
	if !c.Yes && !confirm("Delete it? There is no way back.") {
		return fmt.Errorf("nothing deleted")
	}
	return callAgain("DELETE", fmt.Sprintf("/cases/%d", c.ID), nil, nil)
}
