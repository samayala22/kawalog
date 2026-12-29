// kawalog is the client of the catalog of grids and cases. The server gives it signed URLs, and it moves the files
// directly to and from S4.
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/alecthomas/kong"

	"kawalog/api"
)

const description = `Client of the catalog of grids and cases.

The file ~/.kawalog/config.json gives the address of the server and the token:

  {"server": "https://...", "token": "..."}

The flags --server and --token, or the environment variables KAWALOG_SERVER and KAWALOG_TOKEN, override the file.

A token can have the rights to read (r), to read and write (rw), or to read, write and delete (rwd).`

type commands struct {
	Server string       `env:"KAWALOG_SERVER" help:"Address of the server. Overrides ~/.kawalog/config.json."`
	Token  string       `env:"KAWALOG_TOKEN" help:"Bearer token. Overrides ~/.kawalog/config.json."`
	Grid   gridCommands `cmd:"" help:"Grids of the catalog."`
	Case   caseCommands `cmd:"" help:"Cases of the catalog. A case is one input solved once by kawa, with its solution."`
}

type gridCommands struct {
	Ls   gridLs   `cmd:"" help:"Show all grids."`
	Push gridPush `cmd:"" help:"Send a grid file to the catalog."`
	Pull gridPull `cmd:"" help:"Get a grid file from the catalog."`
	Rm   gridRm   `cmd:"" help:"Delete a grid from the catalog. This needs a token with the rights rwd."`
}

type caseCommands struct {
	Ls       caseLs       `cmd:"" help:"Show the cases, with the latest case first."`
	Show     caseShow     `cmd:"" help:"Show all data of a case and the list of its files, in JSON."`
	Cat      caseCat      `cmd:"" help:"Write a text file of a case to standard output."`
	Push     casePush     `cmd:"" help:"Send a case folder to the catalog."`
	Pull     casePull     `cmd:"" help:"Get the files of a case from the catalog."`
	Unpushed caseUnpushed `cmd:"" help:"Show the cases in a folder that are not in the catalog."`
	Edit     caseEdit     `cmd:"" help:"Change the campaign or the label of a case."`
	Rm       caseRm       `cmd:"" help:"Delete a case from the catalog. This needs a token with the rights rwd."`
}

func main() {
	var c commands
	k := kong.Parse(&c, kong.Name("kawalog"), kong.Description(description), kong.ConfigureHelp(kong.HelpOptions{Compact: true}))
	cliSettings = settings{Server: c.Server, Token: c.Token}
	k.FatalIfErrorf(k.Run())
}

// Command line

// Transfer holds the flags of the commands that send or get files.
type Transfer struct {
	Workers int  `short:"j" default:"32" help:"Number of parallel transfers. A smaller number uses less memory."`
	Quiet   bool `short:"q" help:"Do not show the transfer progress."`
}

// Validate is called by kong. Without workers, nothing would be transferred.
func (t Transfer) Validate() error {
	if t.Workers < 1 {
		return fmt.Errorf("--workers must be 1 or more")
	}
	return nil
}

// printJSON writes the result of a command for a program.
func printJSON(v any) error {
	e := json.NewEncoder(os.Stdout)
	e.SetIndent("", "  ")
	e.SetEscapeHTML(false)
	return e.Encode(v)
}

// confirm asks before a deletion.
func confirm(question string) bool {
	fmt.Print(question + " [y/N] ")
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line) == "y"
}

// Requests to the server

type settings struct {
	Server string `json:"server"` // address of the server
	Token  string `json:"token"`  // its token
}

// cliSettings holds the server and token from flags or environment variables, overriding ~/.kawalog/config.json.
var cliSettings settings

func readSettings() (settings, error) {
	s := cliSettings
	if s.Server != "" && s.Token != "" {
		return s, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return s, err
	}
	path := filepath.Join(home, ".kawalog", "config.json")
	text, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return s, err
	}
	if err == nil {
		var file settings
		if json.Unmarshal(text, &file) != nil {
			return s, fmt.Errorf(`%s must be {"server": "https://...", "token": "..."}`, path)
		}
		if s.Server == "" {
			s.Server = file.Server
		}
		if s.Token == "" {
			s.Token = file.Token
		}
	}
	if s.Server == "" || s.Token == "" {
		return s, fmt.Errorf(`set KAWALOG_SERVER and KAWALOG_TOKEN, or write {"server": "https://...", "token": "..."} in %s`, path)
	}
	return s, nil
}

var apiClient = http.Client{Timeout: 5 * time.Minute}

// problem is an error of the server.
type problem struct {
	Status int
	Detail string
	Errors []struct {
		Message  string
		Location string
	}
}

func (p problem) Error() string {
	text := p.Detail
	for _, e := range p.Errors {
		text += fmt.Sprintf("\n  %s: %s", e.Location, e.Message)
	}
	return text
}

// call sends a request to the server and decodes the answer in out. in and out may be nil.
func call(method, path string, in, out any) error {
	s, err := readSettings()
	if err != nil {
		return err
	}
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	r, err := http.NewRequest(method, strings.TrimSuffix(s.Server, "/")+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	if in == nil {
		r.Body = http.NoBody
		r.ContentLength = 0
	}
	r.Header.Set("Authorization", "Bearer "+s.Token)
	r.Header.Set("Content-Type", "application/json")
	a, err := apiClient.Do(r)
	if err != nil {
		return err
	}
	defer a.Body.Close()
	if a.StatusCode >= 300 {
		text, _ := io.ReadAll(io.LimitReader(a.Body, 1<<20))
		var p problem
		if json.Unmarshal(text, &p) != nil || p.Detail == "" {
			return problem{Status: a.StatusCode, Detail: fmt.Sprintf("the server answered %d", a.StatusCode)}
		}
		p.Status = a.StatusCode
		return p
	}
	if out == nil {
		return nil
	}
	return json.NewDecoder(a.Body).Decode(out)
}

// callAgain is call for the requests that can be repeated safely: it tries again when the server cannot be reached.
func callAgain(method, path string, in, out any) error {
	delay := retryDelay
	for i := 1; ; i++ {
		err := call(method, path, in, out)
		p, answered := err.(problem)
		_, network := err.(*url.Error)
		if i == 4 || !(network || (answered && p.Status >= 502 && p.Status <= 504)) {
			return err
		}
		time.Sleep(delay)
		delay *= 2
	}
}

// Grids

type gridLs struct {
	JSON bool `help:"Show the result in JSON."`
}

func (c *gridLs) Run() error {
	var grids []api.Grid
	err := callAgain("GET", "/grids", nil, &grids)
	if err != nil {
		return err
	}
	if c.JSON {
		return printJSON(grids)
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tNODES\tCELLS\tSIZE")
	for _, g := range grids {
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", g.Name, g.Nnodes, g.Ncells, size(g.Bytes))
	}
	return w.Flush()
}

// gridName is the name in the catalog of a local grid: its directory and its file name.
func gridName(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.Base(filepath.Dir(path)) + "/" + filepath.Base(path), nil
}

type gridPush struct {
	File string `arg:"" help:"Grid file."`
	BC   string `placeholder:"FILE" help:"Companion boundary-condition file (for .ugrid, defaults to <stem>.mapbc next to the grid)."`
	JSON bool   `help:"Show the result in JSON."`
	Transfer
}

func (*gridPush) Help() string {
	return `The name of the grid in the catalog is <family>/<file>: the last folder and the file name of its path. For .ugrid files, a companion BC file is required (defaults to <stem>.mapbc next to the grid; use --bc for another file or format such as .bmap).

You cannot replace a grid that is in the catalog.

If the transfer stops, give the same command again. It sends only the missing data.`
}

func (c *gridPush) Run() error {
	name, err := gridName(c.File)
	if err != nil {
		return err
	}
	nnodes, ncells, err := gridCounts(c.File)
	if err != nil {
		return err
	}
	bcPath := c.BC
	if bcPath == "" {
		bcPath = defaultBCFile(c.File)
	}
	req := api.GridUpload{Name: name}
	paths := []string{c.File}
	bcFile := ""
	if bcPath != "" {
		info, err := os.Stat(bcPath)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			return fmt.Errorf("%s: companion BC file %s is missing or empty (use --bc to specify another file)", c.File, bcPath)
		}
		req.BcBytes = info.Size()
		bcFile = filepath.Base(bcPath)
		paths = append(paths, bcPath)
	}
	hash, bytes, err := sha256File(c.File)
	if err != nil {
		return err
	}
	req.Bytes = bytes
	var plans []api.UploadPlan
	err = callAgain("POST", "/grid-uploads", req, &plans)
	if err != nil {
		return err
	}
	err = upload(paths, plans, c.Transfer)
	if err != nil {
		return err
	}
	row := api.Grid{Name: name, BcFile: bcFile, Sha256: hash, Bytes: bytes, Nnodes: nnodes, Ncells: ncells}
	err = callAgain("POST", "/grids", row, nil)
	if err != nil {
		return err
	}
	if c.JSON {
		return printJSON(row)
	}
	fmt.Printf("grid %s: %d nodes, %d cells, %s\n", name, nnodes, ncells, size(bytes))
	return nil
}

type gridPull struct {
	Name   string `arg:"" help:"Name of the grid: <family>/<file>."`
	Output string `short:"o" help:"Folder for <family>/<file>. The default is grids/ of the current git repository."`
	Transfer
}

func (*gridPull) Help() string {
	return `If the transfer stops, give the same command again. It gets only the missing data.

The command keeps a file that is already there and is the same. If that file is different, the command stops.`
}

func (c *gridPull) Run() error {
	folder := c.Output
	var err error
	if folder == "" {
		folder, err = gridsFolder()
		if err != nil {
			return err
		}
	}
	var g api.GridDownload
	err = callAgain("GET", "/grids/"+c.Name, nil, &g)
	if err != nil {
		return err
	}
	paths := make([]string, len(g.Files))
	for i, f := range g.Files {
		if !filepath.IsLocal(filepath.FromSlash(f.Path)) {
			return fmt.Errorf("the server gave a path outside of the folder: %q", f.Path)
		}
		paths[i] = filepath.Join(folder, filepath.FromSlash(f.Path))
		err = os.MkdirAll(filepath.Dir(paths[i]), 0o755)
		if err != nil {
			return err
		}
	}
	err = download(paths, g.Files, c.Transfer)
	if err != nil {
		return err
	}
	written := paths[0] + ".part"
	_, err = os.Stat(written)
	if err != nil { // the grid was there already
		written = paths[0]
	}
	hash, _, err := sha256File(written)
	if err != nil {
		return err
	}
	if hash != g.Sha256 {
		return fmt.Errorf("%s does not have the SHA-256 of the catalog", written)
	}
	for _, path := range paths {
		fmt.Println(path)
	}
	return finish(paths)
}

// gridsFolder finds grids/ of the git repository of the current folder.
func gridsFolder() (string, error) {
	folder, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		_, err = os.Stat(filepath.Join(folder, ".git"))
		if err == nil {
			break
		}
		above := filepath.Dir(folder)
		if above == folder {
			return "", fmt.Errorf("not in a git repository: use --output <folder>")
		}
		folder = above
	}
	folder = filepath.Join(folder, "grids")
	_, err = os.Stat(folder)
	if err != nil {
		return "", fmt.Errorf("the current repository has no grids/: use --output <folder>")
	}
	return folder, nil
}

type gridRm struct {
	Name string `arg:"" help:"Name of the grid: <family>/<file>."`
	Yes  bool   `short:"y" help:"Delete the grid and do not ask."`
}

func (*gridRm) Help() string {
	return `You cannot get the file back after this command. If a case uses the grid, the server does not delete it.`
}

func (c *gridRm) Run() error {
	var g api.GridDownload
	err := callAgain("GET", "/grids/"+c.Name, nil, &g)
	p, answered := err.(problem)
	switch {
	case err == nil:
		fmt.Printf("grid %s: %d nodes, %s\n", g.Name, g.Nnodes, size(g.Bytes))
	case answered && (p.Status == http.StatusNotFound || p.Status == http.StatusConflict):
		fmt.Printf("%s; this deletes what is left of it\n", p.Detail)
	default:
		return err
	}
	if !c.Yes && !confirm("Delete it? There is no way back.") {
		return fmt.Errorf("nothing deleted")
	}
	return callAgain("DELETE", "/grids/"+c.Name, nil, nil)
}
