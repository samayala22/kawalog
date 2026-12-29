// Transfers against a local fake S4 that fails on purpose.
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/rand"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"

	"kawalog/api"
)

// fakeS4 keeps objects in memory. The failures of an object are used one after the other, then it works.
type fakeS4 struct {
	mutex    sync.Mutex
	objects  map[string][]byte
	failures map[string][]string // by path, any of: cut, lost, 503, 403, corrupt, stall
	requests int
}

func (s *fakeS4) next(path string) string {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.requests++
	list := s.failures[path]
	if len(list) == 0 {
		return ""
	}
	s.failures[path] = list[1:]
	return list[0]
}

// reset forgets the requests, and sets the objects and failures to come.
func (s *fakeS4) reset(objects map[string][]byte, failures map[string][]string) {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	s.objects = objects
	s.failures = failures
	s.requests = 0
}

func (s *fakeS4) requestCount() int {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	return s.requests
}

func (s *fakeS4) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	failure := s.next(r.URL.Path)
	switch failure {
	case "503":
		http.Error(w, "<Error><Code>SlowDown</Code></Error>", 503)
		return
	case "403":
		http.Error(w, "<Error><Code>AccessDenied</Code></Error>", 403)
		return
	case "stall":
		time.Sleep(4 * stallTime)
		panic(http.ErrAbortHandler)
	}
	if r.Method == http.MethodGet {
		s.get(w, r, failure)
		return
	}
	if failure == "cut" { // read half of the piece, then drop the connection
		io.CopyN(io.Discard, r.Body, r.ContentLength/2)
		panic(http.ErrAbortHandler)
	}
	content, err := io.ReadAll(r.Body)
	if err != nil {
		return
	}
	s.mutex.Lock()
	defer s.mutex.Unlock()
	if s.objects[r.URL.Path] != nil && r.Header.Get("If-None-Match") == "*" {
		http.Error(w, "<Error><Code>PreconditionFailed</Code></Error>", 412)
		return
	}
	if failure == "corrupt" {
		content = append([]byte("x"), content...)
	}
	s.objects[r.URL.Path] = content
	if failure == "lost" { // the object is stored but the answer does not arrive
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("ETag", fmt.Sprintf(`"%x"`, md5.Sum(content)))
}

func (s *fakeS4) get(w http.ResponseWriter, r *http.Request, failure string) {
	s.mutex.Lock()
	content := s.objects[r.URL.Path]
	s.mutex.Unlock()
	if failure == "corrupt" {
		content = bytes.Repeat([]byte("x"), len(content))
	}
	w.Header().Set("Content-Length", fmt.Sprint(len(content)))
	if failure == "cut" {
		w.Write(content[:len(content)/2])
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}
	w.Write(content)
}

func startFake(t *testing.T, stall time.Duration) (*fakeS4, string) {
	retryDelay = time.Millisecond
	stallTime = stall
	s := &fakeS4{objects: map[string][]byte{}, failures: map[string][]string{}}
	h := httptest.NewServer(s)
	t.Cleanup(h.Close)
	return s, h.URL
}

// packed compresses a content as another program would: the bytes differ from those of the client for the other levels.
func packed(t *testing.T, content []byte, level zstd.EncoderLevel) []byte {
	t.Helper()
	e, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(level))
	if err != nil {
		t.Fatal(err)
	}
	return e.EncodeAll(content, nil)
}

func unpacked(t *testing.T, object []byte) []byte {
	t.Helper()
	d, err := zstd.NewReader(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	content, err := d.DecodeAll(object, nil)
	if err != nil {
		t.Fatal(err)
	}
	return content
}

// known sets the MD5 of pieces that are already in the fake S4, as the server does.
func (s *fakeS4) known(pieces []piece) []piece {
	s.mutex.Lock()
	defer s.mutex.Unlock()
	for i := range pieces {
		pieces[i].md5 = fmt.Sprintf("%x", md5.Sum(s.objects[fmt.Sprint("/", i)]))
	}
	return pieces
}

// smallPieces cuts a content in pieces of 1 MB, smaller than those of the catalog.
func smallPieces(url, path string, content []byte) []piece {
	const bytesPerPiece = 1 << 20
	var pieces []piece
	for at := 0; at < len(content); at += bytesPerPiece {
		part := content[at:min(at+bytesPerPiece, len(content))]
		p := piece{path: path, name: fmt.Sprint("piece ", len(pieces)), offset: int64(at), bytes: int64(len(part)),
			url: fmt.Sprintf("%s/%d?signature=secret", url, len(pieces))}
		pieces = append(pieces, p)
	}
	return pieces
}

// randomFile is a file whose second half can be compressed.
func randomFile(t *testing.T, bytes int) (string, []byte) {
	t.Helper()
	content := make([]byte, bytes)
	rand.Read(content[:bytes/2])
	path := filepath.Join(t.TempDir(), "file")
	err := os.WriteFile(path, content, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	return path, content
}

func TestTransferFailures(t *testing.T) {
	s, url := startFake(t, 300*time.Millisecond)
	path, content := randomFile(t, 8<<20+1234)
	uploads := smallPieces(url, path, content)
	s.reset(map[string][]byte{}, map[string][]string{
		"/0": {"cut"}, "/1": {"503", "503"}, "/2": {"lost"}, "/3": {"cut", "503", "lost"}, "/4": {"stall"},
		"/5": {"cut", "cut", "cut", "cut", "cut"}, // the last try works
	})
	err := forAll(uploads, 4, uploadPiece)
	if err != nil {
		t.Fatal(err)
	}
	var stored []byte
	s.mutex.Lock()
	for i := range uploads {
		stored = append(stored, unpacked(t, s.objects[fmt.Sprint("/", i)])...)
	}
	s.mutex.Unlock()
	if !bytes.Equal(stored, content) {
		t.Fatal("the uploaded file differs")
	}

	s.reset(s.objects, map[string][]string{
		"/0": {"cut"}, "/1": {"503"}, "/2": {"corrupt"}, "/3": {"cut", "503", "corrupt"}, "/4": {"stall"},
	})
	target := filepath.Join(t.TempDir(), "file")
	err = makePartFile(target, int64(len(content)))
	if err != nil {
		t.Fatal(err)
	}
	err = forAll(s.known(smallPieces(url, target, content)), 4, downloadPiece)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, content) {
		t.Fatal("the downloaded file differs")
	}
}

// Errors that must stop the transfer, without showing the signed URL.
func TestTransferErrors(t *testing.T) {
	s, url := startFake(t, 300*time.Millisecond)
	path, content := randomFile(t, 1000)
	other, _ := randomFile(t, 1001)
	send := smallPieces(url, path, content)[0]
	object := packed(t, content, zstd.SpeedFastest)
	get := piece{path: other, name: "p", bytes: 1000, url: send.url, md5: fmt.Sprintf("%x", md5.Sum(object))}
	getLong := piece{path: other, name: "p", bytes: 999, url: send.url, md5: get.md5}
	getShort := piece{path: other, name: "p", bytes: 1001, url: send.url, md5: get.md5}
	cases := []struct {
		failures []string // of the object
		stored   []byte   // object before the transfer
		piece    piece
		work     func(context.Context, *worker, piece) error
		want     string // in the error
		requests int    // number of requests, to see which errors are tried again
	}{
		{[]string{"503", "503", "503", "503", "503", "503"}, nil, send, uploadPiece, "503 SlowDown", 6},
		{[]string{"cut", "cut", "cut", "cut", "cut", "cut"}, nil, send, uploadPiece, "failed 6 times", 6},
		{[]string{"403"}, nil, send, uploadPiece, "403 AccessDenied", 1},
		{[]string{"corrupt"}, nil, send, uploadPiece, "another content", 1},
		{nil, []byte("other"), send, uploadPiece, "somebody else", 1},
		{nil, object, get, uploadPiece, "differs from", 1}, // a piece to compare with another file
		{[]string{"403"}, object, get, downloadPiece, "403 AccessDenied", 1},
		{nil, []byte("not zstd"), get, downloadPiece, "failed 6 times", 6},
		{nil, packed(t, content, zstd.SpeedDefault), get, downloadPiece, "another content", 6},
		{nil, object, getLong, downloadPiece, "a longer content", 6},
		{nil, object, getShort, downloadPiece, "a shorter content", 6},
	}
	for i, c := range cases {
		objects := map[string][]byte{}
		if c.stored != nil {
			objects["/0"] = c.stored
		}
		s.reset(objects, map[string][]string{"/0": c.failures})
		err := forAll([]piece{c.piece}, 4, c.work)
		if err == nil || !strings.Contains(err.Error(), c.want) || strings.Contains(err.Error(), "secret") || s.requestCount() != c.requests {
			t.Fatalf("case %d: %v after %d requests", i, err, s.requestCount())
		}
	}
	h := httptest.NewServer(s)
	closed := smallPieces(h.URL, path, content)
	h.Close()
	err := forAll(closed, 1, uploadPiece)
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatal("no connection:", err)
	}
}

// A piece compressed by another version of the library has another MD5: it is fetched, and found to be the same.
func TestOtherCompression(t *testing.T) {
	s, url := startFake(t, time.Minute)
	path, content := randomFile(t, 100000)
	object := packed(t, content, zstd.SpeedFastest)
	s.reset(map[string][]byte{"/0": object}, map[string][]string{"/0": {"cut", "503"}})
	err := forAll(s.known(smallPieces(url, path, content)), 1, uploadPiece)
	if err != nil || s.requestCount() != 3 {
		t.Fatal(err, s.requestCount())
	}
	if bytes.Equal(object, packed(t, content, zstd.SpeedDefault)) {
		t.Fatal("both levels give the same bytes: the test shows nothing")
	}
}

// The whole path with pieces of the real size: upload plan, resumed upload, resumed download, files already there.
func TestResume(t *testing.T) {
	s, url := startFake(t, time.Minute)
	path, content := randomFile(t, 2*api.PieceSize+5)
	bytesTotal := int64(len(content))
	plan := api.UploadPlan{Path: "file", Bytes: bytesTotal}
	for number := 1; number <= 3; number++ {
		plan.Missing = append(plan.Missing, api.PieceURL{Number: number, URL: fmt.Sprintf("%s/%d", url, number)})
	}
	second := plan // an earlier push sent only the second piece
	second.Missing = plan.Missing[1:2]
	err := upload([]string{path}, []api.UploadPlan{second}, 32)
	if err != nil || s.requestCount() != 1 {
		t.Fatal(err, s.requestCount())
	}
	hash := fmt.Sprintf("%x", md5.Sum(s.objects["/2"]))
	resumed := api.UploadPlan{Path: "file", Bytes: bytesTotal, Missing: []api.PieceURL{plan.Missing[0], plan.Missing[2]},
		Present: []api.PieceDownload{{PieceURL: plan.Missing[1], MD5: hash}}}
	err = upload([]string{path}, []api.UploadPlan{resumed}, 32)
	if err != nil || s.requestCount() != 3 {
		t.Fatal(err, s.requestCount())
	}
	d := api.Download{Path: "file", Bytes: bytesTotal}
	for _, u := range plan.Missing {
		hash = fmt.Sprintf("%x", md5.Sum(s.objects[fmt.Sprint("/", u.Number)]))
		d.Pieces = append(d.Pieces, api.PieceDownload{PieceURL: u, MD5: hash})
	}

	// The .part file has the second piece and rubbish elsewhere.
	target := filepath.Join(t.TempDir(), "copy")
	part := bytes.Repeat([]byte("r"), len(content)+7)
	copy(part[api.PieceSize:], content[api.PieceSize:2*api.PieceSize])
	err = os.WriteFile(target+".part", part, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []int{5, 5} { // the second time, the file is there and nothing is fetched
		err = download([]string{target}, []api.Download{d}, 32)
		if err != nil || s.requestCount() != want {
			t.Fatal(err, s.requestCount())
		}
		err = finish([]string{target})
		if err != nil {
			t.Fatal(err)
		}
	}
	got, _ := os.ReadFile(target)
	if !bytes.Equal(got, content) || exists(target+".part") {
		t.Fatal("the downloaded file differs")
	}

	// Another file with this name is kept, whether its size differs or not. A git LFS pointer is replaced.
	for _, other := range [][]byte{[]byte("mine"), bytes.Repeat([]byte("m"), len(content))} {
		os.WriteFile(target, other, 0o644)
		err = download([]string{target}, []api.Download{d}, 32)
		if err == nil || !strings.Contains(err.Error(), "never replaced") {
			t.Fatal(err)
		}
	}
	os.WriteFile(target, []byte("version https://git-lfs.github.com/spec/v1\noid sha256:00\nsize 5\n"), 0o644)
	err = download([]string{target}, []api.Download{d}, 32)
	if err == nil {
		err = finish([]string{target})
	}
	got, _ = os.ReadFile(target)
	if err != nil || !bytes.Equal(got, content) {
		t.Fatal("the pointer was not replaced:", err)
	}
}
