// Operations of the API and the check of the token.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"github.com/jackc/pgx/v5"

	"kawalog/api"
)

type server struct {
	db     *database
	s4     *storage
	tokens []token
	api    huma.API
}

// token is one of the three tokens. Its rights are r, rw or rwd: read, write, delete.
type token struct {
	rights string
	hash   [sha256.Size]byte
}

const gridDir = "grids/"

func caseDir(id int64) string {
	return fmt.Sprintf("cases/%d/", id)
}

// answer is a response with a JSON body.
type answer[T any] struct {
	Body T
}

// GridPath is the name of a grid in a URL. Huma ignores the parameters of an embedded type that is not exported.
type GridPath struct {
	Family string `path:"family" pattern:"^[A-Za-z0-9_-]+$" doc:"directory under grids/"`
	File   string `path:"file" pattern:"^[A-Za-z0-9_-]+(\\.(lb8|b8))?\\.ugrid$" doc:"file name"`
}

func (p *GridPath) name() string {
	return p.Family + "/" + p.File
}

// CasePath is the number of a case in a URL.
type CasePath struct {
	ID int64 `path:"id" minimum:"1" doc:"number of the case"`
}

type gridUploadInput struct {
	Body api.GridUpload
}

type gridInput struct {
	Body api.Grid
}

type caseInput struct {
	Body api.CaseRow
}

type caseEditInput struct {
	CasePath
	Body api.CaseEdit
}

type fileListInput struct {
	CasePath
	Body api.FileList
}

type pathListInput struct {
	CasePath
	Body api.PathList
}

// newHandler makes the API: all its operations need the token, unlike /openapi.json and /docs.
func newHandler(s *server) http.Handler {
	mux := http.NewServeMux()
	config := huma.DefaultConfig("kawalog", "1.0.0")
	config.CreateHooks = nil // no $schema field in the answers
	config.Components.SecuritySchemes = map[string]*huma.SecurityScheme{"token": {Type: "http", Scheme: "bearer"}}
	s.api = humago.New(mux, config)
	s.api.UseMiddleware(logRequest, s.checkToken)

	huma.Get(s.api, "/grids", s.listGrids, reads)
	huma.Get(s.api, "/grids/{family}/{file}", s.getGrid, reads)
	huma.Post(s.api, "/grid-uploads", s.uploadGrid, writes)
	huma.Post(s.api, "/grids", s.addGrid, writes)
	huma.Delete(s.api, "/grids/{family}/{file}", s.deleteGrid, deletes)
	huma.Get(s.api, "/cases", s.listCases, reads)
	huma.Get(s.api, "/cases/{id}", s.getCase, reads)
	huma.Post(s.api, "/cases", s.addCase, writes)
	huma.Post(s.api, "/cases/{id}/uploads", s.uploadCase, writes)
	huma.Post(s.api, "/cases/{id}/complete", s.completeCase, writes)
	huma.Post(s.api, "/cases/{id}/downloads", s.downloadCase, reads)
	huma.Patch(s.api, "/cases/{id}", s.editCase, writes)
	huma.Delete(s.api, "/cases/{id}", s.deleteCase, deletes)
	return mux
}

// reads, writes and deletes give the right that an operation needs. It is also in the OpenAPI description.
func reads(o *huma.Operation) {
	o.Security = []map[string][]string{{"token": {"r"}}}
}

func writes(o *huma.Operation) {
	o.Security = []map[string][]string{{"token": {"w"}}}
}

func deletes(o *huma.Operation) {
	o.Security = []map[string][]string{{"token": {"d"}}}
}

func logRequest(ctx huma.Context, next func(huma.Context)) {
	start := time.Now()
	next(ctx)
	log.Printf("%s %s %d %v", ctx.Method(), ctx.URL().Path, ctx.Status(), time.Since(start).Round(time.Millisecond))
}

func (s *server) checkToken(ctx huma.Context, next func(huma.Context)) {
	text, bearer := strings.CutPrefix(ctx.Header("Authorization"), "Bearer ")
	hash := sha256.Sum256([]byte(text))
	rights := ""
	for _, t := range s.tokens {
		if bearer && subtle.ConstantTimeCompare(hash[:], t.hash[:]) == 1 {
			rights = t.rights
		}
	}
	if rights == "" {
		huma.WriteErr(s.api, ctx, http.StatusUnauthorized, "wrong or missing token")
		return
	}
	needed := ctx.Operation().Security[0]["token"][0]
	if !strings.Contains(rights, needed) {
		huma.WriteErr(s.api, ctx, http.StatusForbidden, "the token has the rights "+rights+", and this needs "+needed)
		return
	}
	next(ctx)
}

// apiError turns an error of the database about the object what into the error of the API.
func apiError(err error, what string) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return huma.Error404NotFound(what + " is not in the catalog")
	}
	if text := refusedByPostgres(err); text != "" {
		return huma.Error422UnprocessableEntity(text)
	}
	return err
}

func caseName(id int64) string {
	return fmt.Sprintf("case %d", id)
}

// Grids

func (s *server) listGrids(ctx context.Context, _ *struct{}) (*answer[[]api.Grid], error) {
	grids, err := s.db.grids(ctx)
	return &answer[[]api.Grid]{grids}, err
}

func (s *server) getGrid(ctx context.Context, in *GridPath) (*answer[api.GridDownload], error) {
	g, err := s.db.grid(ctx, in.name())
	if err != nil {
		return nil, apiError(err, "grid "+in.name())
	}
	stored, err := s.s4.list(ctx, gridDir, g.Name)
	if err != nil {
		return nil, err
	}
	if !complete(stored[g.Name], g.Bytes) {
		return nil, huma.Error409Conflict("the file of grid " + g.Name + " is not complete in S4")
	}
	pieces, err := s.s4.downloads(ctx, stored[g.Name])
	if err != nil {
		return nil, err
	}
	files := []api.Download{{Path: g.Name, Bytes: g.Bytes, Pieces: pieces}}
	if g.BcFile != "" {
		objects := stored[g.Name+".bc"]
		if len(objects) == 0 || objects[0].bytes <= 0 || !complete(objects, objects[0].bytes) {
			return nil, huma.Error409Conflict("the BC file of grid " + g.Name + " is not complete in S4")
		}
		bcPieces, err := s.s4.downloads(ctx, objects)
		if err != nil {
			return nil, err
		}
		files = append(files, api.Download{Path: in.Family + "/" + g.BcFile, Bytes: objects[0].bytes, Pieces: bcPieces})
	}
	return &answer[api.GridDownload]{api.GridDownload{Grid: g, Files: files}}, nil
}

func (s *server) uploadGrid(ctx context.Context, in *gridUploadInput) (*answer[[]api.UploadPlan], error) {
	name := in.Body.Name
	_, err := s.db.grid(ctx, name)
	if err == nil {
		return nil, huma.Error409Conflict("grid " + name + " is already in the catalog")
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	stored, err := s.s4.list(ctx, gridDir, name)
	if err != nil {
		return nil, err
	}
	if !sameFile(stored[name], in.Body.Bytes) {
		return nil, huma.Error409Conflict("S4 has pieces of another grid " + name + "; delete it first")
	}
	plan, err := s.s4.uploadPlan(ctx, gridDir, api.File{Path: name, Bytes: in.Body.Bytes}, stored[name])
	if err != nil {
		return nil, err
	}
	plans := []api.UploadPlan{plan}
	if in.Body.BcBytes > 0 {
		bcKey := name + ".bc"
		if !sameFile(stored[bcKey], in.Body.BcBytes) {
			return nil, huma.Error409Conflict("S4 has pieces of another BC file for grid " + name + "; delete it first")
		}
		bcPlan, err := s.s4.uploadPlan(ctx, gridDir, api.File{Path: bcKey, Bytes: in.Body.BcBytes}, stored[bcKey])
		if err != nil {
			return nil, err
		}
		plans = append(plans, bcPlan)
	}
	return &answer[[]api.UploadPlan]{plans}, nil
}

func (s *server) addGrid(ctx context.Context, in *gridInput) (*answer[api.Grid], error) {
	name := in.Body.Name
	if in.Body.BcFile != "" && in.Body.BcFile == path.Base(name) {
		return nil, huma.Error422UnprocessableEntity("validation failed",
			&huma.ErrorDetail{Location: "body.bc_file", Message: "must differ from the grid file name"})
	}
	stored, err := s.s4.list(ctx, gridDir, name)
	if err != nil {
		return nil, err
	}
	if !complete(stored[name], in.Body.Bytes) {
		return nil, huma.Error409Conflict("the file of grid " + name + " is not completely uploaded")
	}
	bcObjects := stored[name+".bc"]
	if in.Body.BcFile != "" && (len(bcObjects) == 0 || bcObjects[0].bytes <= 0 || !complete(bcObjects, bcObjects[0].bytes)) {
		return nil, huma.Error409Conflict("the BC file of grid " + name + " is not completely uploaded")
	}
	if in.Body.BcFile == "" && len(bcObjects) > 0 {
		return nil, huma.Error409Conflict("a BC file was uploaded for grid " + name + "; set bc_file or delete it first")
	}
	g, err := s.db.insertGrid(ctx, in.Body)
	if errors.Is(err, pgx.ErrNoRows) { // it exists: accept a repeated request
		g, err = s.db.grid(ctx, name)
		if err == nil && g != in.Body {
			return nil, huma.Error409Conflict("grid " + name + " is already in the catalog")
		}
	}
	if err != nil {
		return nil, apiError(err, "grid "+name)
	}
	return &answer[api.Grid]{g}, nil
}

// deleteGrid also deletes the pieces of a grid without a row, left by an unfinished upload or deletion.
func (s *server) deleteGrid(ctx context.Context, in *GridPath) (*struct{}, error) {
	name := in.name()
	found, err := s.db.deleteGrid(ctx, name)
	if foreignKey(err) {
		return nil, huma.Error409Conflict("grid " + name + " is used by a case")
	}
	if err != nil {
		return nil, err
	}
	stored, err := s.s4.list(ctx, gridDir, name)
	if err != nil {
		return nil, err
	}
	objects := append(slices.Clone(stored[name]), stored[name+".bc"]...)
	if !found && len(objects) == 0 {
		return nil, huma.Error404NotFound("grid " + name + " is not in the catalog")
	}
	return nil, s.s4.remove(ctx, objects)
}

// Cases

func (s *server) listCases(ctx context.Context, in *caseFilter) (*answer[[]api.Case], error) {
	if in.Input != "" && !json.Valid([]byte(in.Input)) {
		return nil, huma.Error422UnprocessableEntity("validation failed",
			&huma.ErrorDetail{Location: "query.input", Message: "not valid JSON", Value: in.Input})
	}
	cases, err := s.db.cases(ctx, *in)
	if err != nil {
		return nil, apiError(err, "case")
	}
	return &answer[[]api.Case]{cases}, nil
}

func (s *server) getCase(ctx context.Context, in *CasePath) (*answer[api.CaseFiles], error) {
	r, err := s.db.caseByID(ctx, in.ID)
	if err != nil {
		return nil, apiError(err, caseName(in.ID))
	}
	stored, err := s.s4.list(ctx, caseDir(in.ID), "")
	if err != nil {
		return nil, err
	}
	delete(stored, api.CaseCopy)
	files := []api.StoredFile{}
	for _, path := range slices.Sorted(maps.Keys(stored)) {
		files = append(files, storedFile(path, stored[path]))
	}
	return &answer[api.CaseFiles]{api.CaseFiles{Case: r, Files: files}}, nil
}

func (s *server) addCase(ctx context.Context, in *caseInput) (*answer[api.CaseID], error) {
	id, err := s.db.insertCase(ctx, in.Body)
	if foreignKey(err) {
		return nil, huma.Error422UnprocessableEntity("grid or flow_from is not in the catalog")
	}
	if err != nil {
		return nil, apiError(err, "case")
	}
	return &answer[api.CaseID]{api.CaseID{ID: id}}, nil
}

// storedCaseFiles checks a list of files to upload and returns the objects that S4 has already.
func (s *server) storedCaseFiles(ctx context.Context, id int64, files []api.File) (map[string][]object, error) {
	for i, f := range files {
		err := api.CheckPath(f.Path)
		if err != nil {
			return nil, huma.Error422UnprocessableEntity("validation failed",
				&huma.ErrorDetail{Location: fmt.Sprintf("body.files[%d].path", i), Message: err.Error(), Value: f.Path})
		}
	}
	_, err := s.db.caseByID(ctx, id)
	if err != nil {
		return nil, apiError(err, caseName(id))
	}
	stored, err := s.s4.list(ctx, caseDir(id), "")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !sameFile(stored[f.Path], f.Bytes) {
			return nil, huma.Error409Conflict(fmt.Sprintf("%s has another %s; files are never replaced", caseName(id), f.Path))
		}
	}
	return stored, nil
}

func (s *server) uploadCase(ctx context.Context, in *fileListInput) (*answer[[]api.UploadPlan], error) {
	stored, err := s.storedCaseFiles(ctx, in.ID, in.Body.Files)
	if err != nil {
		return nil, err
	}
	plans := make([]api.UploadPlan, len(in.Body.Files))
	for i, f := range in.Body.Files {
		plans[i], err = s.s4.uploadPlan(ctx, caseDir(in.ID), f, stored[f.Path])
		if err != nil {
			return nil, err
		}
	}
	return &answer[[]api.UploadPlan]{plans}, nil
}

func (s *server) completeCase(ctx context.Context, in *fileListInput) (*answer[api.Case], error) {
	stored, err := s.storedCaseFiles(ctx, in.ID, in.Body.Files)
	if err != nil {
		return nil, err
	}
	for _, f := range in.Body.Files {
		if !complete(stored[f.Path], f.Bytes) {
			return nil, huma.Error409Conflict(f.Path + " is not completely uploaded")
		}
	}
	delete(stored, api.CaseCopy)
	bytes, storedBytes := int64(0), int64(0)
	for path, objects := range stored { // also the files of the pushes before
		f := storedFile(path, objects)
		if f.Missing == 0 {
			bytes += f.Bytes
			storedBytes += f.StoredBytes
		}
	}
	r, err := s.db.setUploaded(ctx, in.ID, bytes, storedBytes)
	if err != nil {
		return nil, apiError(err, caseName(in.ID))
	}
	return &answer[api.Case]{r}, s.writeCaseCopy(ctx, r)
}

// writeCaseCopy writes the row next to the files, so that the bucket can be understood without the database.
func (s *server) writeCaseCopy(ctx context.Context, r api.Case) error {
	text, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return s.s4.put(ctx, caseDir(r.ID)+api.CaseCopy, bytes.NewReader(text))
}

func (s *server) downloadCase(ctx context.Context, in *pathListInput) (*answer[[]api.Download], error) {
	_, err := s.db.caseByID(ctx, in.ID)
	if err != nil {
		return nil, apiError(err, caseName(in.ID))
	}
	stored, err := s.s4.list(ctx, caseDir(in.ID), "")
	if err != nil {
		return nil, err
	}
	delete(stored, api.CaseCopy)
	downloads := make([]api.Download, len(in.Body.Paths))
	for i, path := range in.Body.Paths {
		if len(stored[path]) == 0 {
			return nil, huma.Error404NotFound(fmt.Sprintf("%s has no file %s", caseName(in.ID), path))
		}
		f := storedFile(path, stored[path])
		if !complete(stored[path], f.Bytes) {
			return nil, huma.Error409Conflict(path + " is not completely uploaded")
		}
		pieces, err := s.s4.downloads(ctx, stored[path])
		if err != nil {
			return nil, err
		}
		downloads[i] = api.Download{Path: path, Bytes: f.Bytes, Pieces: pieces}
	}
	return &answer[[]api.Download]{downloads}, nil
}

func (s *server) editCase(ctx context.Context, in *caseEditInput) (*answer[api.Case], error) {
	r, err := s.db.editCase(ctx, in.ID, in.Body)
	if err != nil {
		return nil, apiError(err, caseName(in.ID))
	}
	if r.Uploaded {
		err = s.writeCaseCopy(ctx, r)
	}
	return &answer[api.Case]{r}, err
}

// deleteCase also deletes the files of a case without a row, left by an interrupted deletion.
func (s *server) deleteCase(ctx context.Context, in *CasePath) (*struct{}, error) {
	found, err := s.db.deleteCase(ctx, in.ID)
	if foreignKey(err) {
		return nil, huma.Error409Conflict(caseName(in.ID) + " gave its flow file to another case")
	}
	if err != nil {
		return nil, err
	}
	stored, err := s.s4.list(ctx, caseDir(in.ID), "")
	if err != nil {
		return nil, err
	}
	if !found && len(stored) == 0 {
		return nil, huma.Error404NotFound(caseName(in.ID) + " is not in the catalog")
	}
	var objects []object
	for _, o := range stored {
		objects = append(objects, o...)
	}
	return nil, s.s4.remove(ctx, objects)
}
