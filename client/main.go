// kawalog is the client of the catalog of grids and runs. The server gives it signed URLs, and it moves the files
// directly to and from S4. The address of the server and the token are in ~/.kawalog/config.json:
//
//	{"server": "https://...", "token": "..."}
package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"kawalog/api"
)

const usage = `kawalog grid ls
kawalog grid push <file> [-j 32]
kawalog grid pull <family>/<file> [-o <folder>] [-j 32]    into grids/ of the current repository, or <folder>
kawalog grid rm <family>/<file> [-yes]

kawalog run push <folder> -c <campaign> -l <label> [-flow-from <id>] [-all] [-j 32]
                                        run it again to resume, or to add files
kawalog run pull <id> [-only a,b] [-o <folder>] [-j 32]    into run_<id>, or <folder>
kawalog run ls [-campaign ...] [-grid ...] [-status ...] [-commit ...] [-label ...] [-input <json>] [-incomplete]
               [-limit 50] [-before <id>]
kawalog run show <id>
kawalog run unpushed <folder>           runs below <folder> that are not in the catalog
kawalog run edit <id> [-c <campaign>] [-l <label>]
kawalog run rm <id> [-yes]
`

func main() {
	err := execute(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, "kawalog:", err)
		os.Exit(1)
	}
}

func execute(args []string) error {
	if len(args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		return fmt.Errorf("no command")
	}
	rest := args[2:]
	switch args[0] + " " + args[1] {
	case "grid ls":
		return gridLs(rest)
	case "grid push":
		return gridPush(rest)
	case "grid pull":
		return gridPull(rest)
	case "grid rm":
		return gridRm(rest)
	case "run push":
		return runPush(rest)
	case "run pull":
		return runPull(rest)
	case "run ls":
		return runLs(rest)
	case "run show":
		return runShow(rest)
	case "run unpushed":
		return runUnpushed(rest)
	case "run edit":
		return runEdit(rest)
	case "run rm":
		return runRm(rest)
	}
	fmt.Fprint(os.Stderr, usage)
	return fmt.Errorf("unknown command %s %s", args[0], args[1])
}

// Command line

// newFlags makes the flags of a command. A wrong flag prints them and ends the program.
func newFlags(name string) *flag.FlagSet {
	return flag.NewFlagSet("kawalog "+name, flag.ExitOnError)
}

// parseAfter takes the argument that comes before the flags, then the flags.
func parseAfter(flags *flag.FlagSet, args []string, what string) (string, error) {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return "", fmt.Errorf("%s: %s comes first", flags.Name(), what)
	}
	return args[0], parse(flags, args[1:])
}

func parse(flags *flag.FlagSet, args []string) error {
	err := flags.Parse(args)
	if err == nil && flags.NArg() > 0 {
		err = fmt.Errorf("%s: unexpected argument %s", flags.Name(), flags.Arg(0))
	}
	return err
}

func workersFlag(flags *flag.FlagSet) *int {
	return flags.Int("j", 32, "number of parallel transfers")
}

// optionalText is a text flag that remembers whether it was given, even empty.
type optionalText struct {
	value *string
}

func (o *optionalText) String() string {
	return ""
}

func (o *optionalText) Set(s string) error {
	o.value = &s
	return nil
}

func parseID(text string) (int64, error) {
	id, err := strconv.ParseInt(text, 10, 64)
	if err != nil || id < 1 {
		return 0, fmt.Errorf("%q is not the number of a run", text)
	}
	return id, nil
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

func readSettings() (settings, error) {
	var s settings
	home, err := os.UserHomeDir()
	if err != nil {
		return s, err
	}
	path := filepath.Join(home, ".kawalog", "config.json")
	text, err := os.ReadFile(path)
	if err != nil {
		return s, err
	}
	err = json.Unmarshal(text, &s)
	if err != nil || s.Server == "" || s.Token == "" {
		return s, fmt.Errorf(`%s must be {"server": "https://...", "token": "..."}`, path)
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

func gridLs(args []string) error {
	err := parse(newFlags("grid ls"), args)
	if err != nil {
		return err
	}
	var grids []api.Grid
	err = callAgain("GET", "/grids", nil, &grids)
	if err != nil {
		return err
	}
	w := tabwriter.NewWriter(os.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "NAME\tNODES\tTETS\tSIZE")
	for _, g := range grids {
		fmt.Fprintf(w, "%s\t%d\t%d\t%s\n", g.Name, g.Nnodes, g.Ntets, size(g.Bytes))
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

func gridPush(args []string) error {
	flags := newFlags("grid push")
	workers := workersFlag(flags)
	path, err := parseAfter(flags, args, "the grid file")
	if err != nil {
		return err
	}
	name, err := gridName(path)
	if err != nil {
		return err
	}
	nnodes, ntets, err := gridCounts(path)
	if err != nil {
		return err
	}
	hash, bytes, err := sha256File(path)
	if err != nil {
		return err
	}
	var plan api.UploadPlan
	err = callAgain("POST", "/grid-uploads", api.GridUpload{Name: name, Bytes: bytes}, &plan)
	if err != nil {
		return err
	}
	err = upload([]string{path}, []api.UploadPlan{plan}, *workers)
	if err != nil {
		return err
	}
	row := api.Grid{Name: name, Sha256: hash, Bytes: bytes, Nnodes: nnodes, Ntets: ntets}
	err = callAgain("POST", "/grids", row, nil)
	if err != nil {
		return err
	}
	fmt.Printf("grid %s: %d nodes, %d tets, %s\n", name, nnodes, ntets, size(bytes))
	return nil
}

func gridPull(args []string) error {
	flags := newFlags("grid pull")
	folder := flags.String("o", "", "folder that gets <family>/<file>, instead of grids/ of the current repository")
	workers := workersFlag(flags)
	name, err := parseAfter(flags, args, "the name of the grid")
	if err != nil {
		return err
	}
	if *folder == "" {
		*folder, err = gridsFolder()
		if err != nil {
			return err
		}
	}
	var g api.GridDownload
	err = callAgain("GET", "/grids/"+name, nil, &g)
	if err != nil {
		return err
	}
	path := filepath.Join(*folder, filepath.FromSlash(g.Name))
	err = os.MkdirAll(filepath.Dir(path), 0o755)
	if err != nil {
		return err
	}
	err = download([]string{path}, []api.Download{{Path: g.Name, Bytes: g.Bytes, Pieces: g.Pieces}}, *workers)
	if err != nil {
		return err
	}
	written := path + ".part"
	_, err = os.Stat(written)
	if err != nil { // the grid was there already
		written = path
	}
	hash, _, err := sha256File(written)
	if err != nil {
		return err
	}
	if hash != g.Sha256 {
		return fmt.Errorf("%s does not have the SHA-256 of the catalog", written)
	}
	fmt.Println(path)
	return finish([]string{path})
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
			return "", fmt.Errorf("not in a git repository: use -o <folder>")
		}
		folder = above
	}
	folder = filepath.Join(folder, "grids")
	_, err = os.Stat(folder)
	if err != nil {
		return "", fmt.Errorf("the current repository has no grids/: use -o <folder>")
	}
	return folder, nil
}

func gridRm(args []string) error {
	flags := newFlags("grid rm")
	yes := flags.Bool("yes", false, "do not ask")
	name, err := parseAfter(flags, args, "the name of the grid")
	if err != nil {
		return err
	}
	var g api.GridDownload
	err = callAgain("GET", "/grids/"+name, nil, &g)
	p, answered := err.(problem)
	switch {
	case err == nil:
		fmt.Printf("grid %s: %d nodes, %s\n", g.Name, g.Nnodes, size(g.Bytes))
	case answered && (p.Status == http.StatusNotFound || p.Status == http.StatusConflict):
		fmt.Printf("%s; this deletes what is left of it\n", p.Detail)
	default:
		return err
	}
	if !*yes && !confirm("Delete it? There is no way back.") {
		return fmt.Errorf("nothing deleted")
	}
	return callAgain("DELETE", "/grids/"+name, nil, nil)
}
