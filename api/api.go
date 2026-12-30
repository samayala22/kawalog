// Package api holds what the server and the client share: the request and response types, the names and sizes of the
// pieces of a file, and the check of the file paths. The tags pattern, enum, minLength... are read by Huma on the
// server, for the checks of the requests and the OpenAPI description.
package api

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// PieceSize is the size of all pieces of a file but the last one, before compression. Each piece is one object in S4,
// compressed on its own with zstd.
const PieceSize = 64 << 20

// CaseCopy is the name of the copy of the row that the server keeps among the files of a case, not compressed.
const CaseCopy = "case.json"

// Grid is a row of the table grids.
type Grid struct {
	Name   string `json:"name" pattern:"^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+(\\.(lb8|b8))?\\.ugrid$" doc:"<family>/<file>"`
	BcFile string `json:"bc_file,omitempty" pattern:"^[A-Za-z0-9_-]+\\.[A-Za-z0-9_-]+$" doc:"optional companion BC file name in the same family folder"`
	Sha256 string `json:"sha256" pattern:"^[0-9a-f]{64}$" doc:"SHA-256 of the grid file"`
	Bytes  int64  `json:"bytes" minimum:"1" maximum:"1099511627776" doc:"size of the grid file"`
	Nnodes int64  `json:"nnodes" minimum:"0" doc:"number of nodes"`
	Ncells int64  `json:"ncells" minimum:"0" doc:"number of volume cells"`
}

// GridDownload is a grid and its files (the mesh and optional companion BC file).
type GridDownload struct {
	Grid
	Files []Download `json:"files" doc:"grid file and optional companion BC file, each with its pieces in order"`
}

// GridUpload is the request to upload a grid.
type GridUpload struct {
	Name    string `json:"name" pattern:"^[A-Za-z0-9_-]+/[A-Za-z0-9_-]+(\\.(lb8|b8))?\\.ugrid$" doc:"<family>/<file>"`
	Bytes   int64  `json:"bytes" minimum:"1" maximum:"1099511627776" doc:"size of the grid file"`
	BcBytes int64  `json:"bc_bytes,omitempty" minimum:"1" maximum:"10485760" doc:"size of the optional companion BC file"`
}

// CaseRow is the part of a case given by the client.
type CaseRow struct {
	Campaign   string         `json:"campaign" minLength:"1" doc:"set of cases it belongs to"`
	Label      string         `json:"label" minLength:"1" doc:"what makes this case different from the others"`
	Grid       string         `json:"grid" doc:"name of its grid"`
	FlowFrom   *int64         `json:"flow_from,omitempty" doc:"case whose flow file is the initial condition"`
	Commit     string         `json:"commit" pattern:"^[0-9a-f]{40}$" doc:"commit of the solver"`
	Patched    bool           `json:"patched" doc:"the source differed from the commit: build.patch is among the files"`
	Input      map[string]any `json:"input,omitempty" required:"true" doc:"all input parameters, defaults included, in the tables of input.toml"`
	Metrics    map[string]any `json:"metrics,omitempty" doc:"final scalar metrics of the solver"`
	System     string         `json:"system" minLength:"1" doc:"hardware that ran the solver"`
	Status     string         `json:"status" enum:"converged,max_iterations,stopped" doc:"how the run ended"`
	StartedAt  time.Time      `json:"started_at" doc:"start of the run"`
	FinishedAt time.Time      `json:"finished_at" doc:"end of the run"`
}

// Case is a row of the table cases.
type Case struct {
	ID int64 `json:"id" doc:"number of the case"`
	CaseRow
	WallSeconds int64 `json:"wall_seconds" doc:"wall time of the run, from started_at to finished_at"`
	Uploaded    bool  `json:"uploaded" doc:"all files of the first push are in S4"`
	Bytes       int64 `json:"bytes" doc:"size of its files after the last finished push"`
	StoredBytes int64 `json:"stored_bytes" doc:"size of their compressed pieces in S4"`
}

// CaseFiles is a case and its files.
type CaseFiles struct {
	Case
	Files []StoredFile `json:"files" doc:"files in S4"`
}

// CaseID is the answer to a new case.
type CaseID struct {
	ID int64 `json:"id" doc:"number of the case"`
}

// CaseEdit is a change of a case. Absent fields are kept.
type CaseEdit struct {
	Campaign *string `json:"campaign,omitempty" minLength:"1" doc:"set of cases it belongs to"`
	Label    *string `json:"label,omitempty" minLength:"1" doc:"what makes this case different from the others"`
}

// File is a file to upload.
type File struct {
	Path  string `json:"path" doc:"path in the case folder, with /"`
	Bytes int64  `json:"bytes" minimum:"0" maximum:"1099511627776" doc:"size of the file"`
}

// StoredFile is a file in S4.
type StoredFile struct {
	Path        string `json:"path" doc:"path in the case folder, with /"`
	Bytes       int64  `json:"bytes" doc:"size of the file"`
	StoredBytes int64  `json:"stored_bytes" doc:"size of its compressed pieces in S4"`
	Missing     int    `json:"missing,omitempty" doc:"number of pieces that were not uploaded"`
}

// FileList is the list of files to upload to a case.
type FileList struct {
	Files []File `json:"files" minItems:"1" nullable:"false" doc:"files to upload"`
}

// PathList is the list of files to download from a case.
type PathList struct {
	Paths []string `json:"paths" minItems:"1" nullable:"false" doc:"paths of the files to download"`
}

// PieceURL is the signed URL of a piece.
type PieceURL struct {
	Number int    `json:"number" doc:"number of the piece, from 1"`
	URL    string `json:"url" doc:"signed URL, valid 24 h"`
}

// PieceDownload is a piece in S4, to download or to compare with a local file.
type PieceDownload struct {
	PieceURL
	StoredBytes int64  `json:"stored_bytes" doc:"size of the compressed piece"`
	MD5         string `json:"md5" doc:"MD5 of the compressed piece"`
}

// UploadPlan is what is left to upload of a file.
type UploadPlan struct {
	Path    string          `json:"path" doc:"path of the file as in the request"`
	Bytes   int64           `json:"bytes" doc:"size of the file"`
	Missing []PieceURL      `json:"missing" doc:"pieces to upload; empty when the file is complete"`
	Present []PieceDownload `json:"present" doc:"pieces in S4, to check that they belong to the same file"`
}

// Download is a file to download.
type Download struct {
	Path   string          `json:"path" doc:"path of the file as in the request"`
	Bytes  int64           `json:"bytes" doc:"size of the file"`
	Pieces []PieceDownload `json:"pieces" doc:"all pieces, in order"`
}

// PieceCount is the number of pieces of a file. An empty file has one piece.
func PieceCount(bytes int64) int {
	return int(max(1, (bytes+PieceSize-1)/PieceSize))
}

// PieceBytes is the size of a piece before compression, numbered from 1.
func PieceBytes(bytes int64, number int) int64 {
	return min(PieceSize, bytes-int64(number-1)*PieceSize)
}

// PieceName is the name of the object that holds a piece of a file of this size. The size is in the name since that of
// the object is the compressed one: the listing of S4 is then enough to tell whether a file is complete.
func PieceName(path string, bytes int64, number int) string {
	return fmt.Sprintf("%s.parts/%d/%05d.zst", path, bytes, number)
}

var pieceName = regexp.MustCompile(`^(.+)\.parts/(\d{1,13})/(\d{5})\.zst$`)

// ParsePieceName is the inverse of PieceName. The number is 0 for an object that is not a piece.
func ParsePieceName(name string) (path string, bytes int64, number int) {
	m := pieceName.FindStringSubmatch(name)
	if m == nil {
		return name, 0, 0
	}
	bytes, _ = strconv.ParseInt(m[2], 10, 64)
	number, _ = strconv.Atoi(m[3])
	return m[1], bytes, number
}

// CheckPath checks the path of a file of a case: relative, with /, and not to be confused with the names used in S4.
func CheckPath(path string) error {
	if len(path) > 500 {
		return fmt.Errorf("path longer than 500 bytes")
	}
	if path == CaseCopy {
		return fmt.Errorf("%s is written by the server", CaseCopy)
	}
	for _, c := range path {
		if c < ' ' || c == 0x7f || c == '\\' || c == ':' || c == '\ufffd' {
			return fmt.Errorf("path %q: character %q is not allowed", path, c)
		}
	}
	for _, part := range strings.Split(path, "/") {
		if part == "" || part == "." || part == ".." {
			return fmt.Errorf("path %q must be relative, without empty, . or .. parts", path)
		}
		if strings.HasSuffix(part, ".parts") {
			return fmt.Errorf("path %q: names ending in .parts are used for the pieces of the files", path)
		}
	}
	return nil
}
