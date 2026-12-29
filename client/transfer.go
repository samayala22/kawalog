// Parallel upload and download of the pieces of files with signed URLs. Each piece is compressed on its own with zstd on
// its way to S4, and decompressed on its way back, so the disk only sees the files as they are.
package main

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/klauspost/compress/zstd"

	"kawalog/api"
)

// piece is a part of a local file and its object in S4.
type piece struct {
	path   string // local file
	name   string // for the messages
	offset int64  // position in the local file
	bytes  int64  // size in the local file
	url    string // signed URL
	md5    string // MD5 of the compressed piece in S4; empty for a piece to upload
	resume bool   // the .part file was there already: check before fetching
}

// worker is what a goroutine of the pool keeps from one piece to the next.
type worker struct {
	client     *http.Client  // shared by all workers
	encoder    *zstd.Encoder // level 3
	decoder    *zstd.Decoder
	compressed bytes.Buffer // piece to upload or to compare, after compress
}

// tries is the number of times that a piece is sent or fetched before giving up.
const tries = 6

// retryDelay is the pause after the first failure of a piece, doubled after each other one.
const retryDelay = time.Second

// stallTime is how long a transfer may stay without any progress before it is tried again.
const stallTime = 2 * time.Minute

// moved counts the compressed bytes sent or received by all workers, for the rate. Failed tries are taken back.
var moved atomic.Int64

// done counts the bytes of the finished pieces before compression, for the progress.
var done atomic.Int64

// newTransferClient has no total timeout, since a piece may take long on a slow connection; see stallTime.
func newTransferClient(workers int) *http.Client {
	dialer := net.Dialer{Timeout: 15 * time.Second}
	return &http.Client{Transport: &http.Transport{
		Proxy:               http.ProxyFromEnvironment,
		DialContext:         dialer.DialContext,
		TLSHandshakeTimeout: 15 * time.Second,
		MaxIdleConnsPerHost: workers, // the default of 2 reopens connections all the time
		IdleConnTimeout:     time.Minute,
		DisableCompression:  true,
		TLSNextProto:        map[string]func(string, *tls.Conn) http.RoundTripper{}, // HTTP/2 would use one connection
	}}
}

// pieceName is used in the messages.
func pieceName(path string, number int, bytes int64) string {
	count := api.PieceCount(bytes)
	if count == 1 {
		return path
	}
	return fmt.Sprintf("%s, piece %d of %d", path, number, count)
}

func newWorker(client *http.Client) (*worker, error) {
	encoder, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.EncoderLevelFromZstd(3)), zstd.WithEncoderConcurrency(1),
		zstd.WithZeroFrames(true)) // an empty file is a valid zstd file too
	if err != nil {
		return nil, err
	}
	decoder, err := zstd.NewReader(nil, zstd.WithDecoderConcurrency(1))
	return &worker{client: client, encoder: encoder, decoder: decoder}, err
}

// uploadPieces makes the pieces of an upload plan: those to send, and those of S4 to compare with the local file.
func uploadPieces(path string, plan api.UploadPlan) []piece {
	var pieces []piece
	for _, p := range plan.Present {
		pieces = append(pieces, piece{
			path:   path,
			name:   pieceName(plan.Path, p.Number, plan.Bytes),
			offset: int64(p.Number-1) * api.PieceSize,
			bytes:  api.PieceBytes(plan.Bytes, p.Number),
			url:    p.URL,
			md5:    p.MD5,
		})
	}
	for _, p := range plan.Missing {
		pieces = append(pieces, piece{
			path:   path,
			name:   pieceName(plan.Path, p.Number, plan.Bytes),
			offset: int64(p.Number-1) * api.PieceSize,
			bytes:  api.PieceBytes(plan.Bytes, p.Number),
			url:    p.URL,
		})
	}
	return pieces
}

// downloadPieces makes the pieces of a file to write in path.
func downloadPieces(path string, d api.Download) []piece {
	pieces := make([]piece, len(d.Pieces))
	for i, p := range d.Pieces {
		pieces[i] = piece{
			path:   path,
			name:   pieceName(d.Path, p.Number, d.Bytes),
			offset: int64(p.Number-1) * api.PieceSize,
			bytes:  api.PieceBytes(d.Bytes, p.Number),
			url:    p.URL,
			md5:    p.MD5,
		}
	}
	return pieces
}

// forAll runs work on all pieces with a pool of workers, and stops at the first error.
func forAll(pieces []piece, workers int, work func(context.Context, *worker, piece) error) error {
	ctx, stop := context.WithCancelCause(context.Background())
	defer stop(nil)
	client := newTransferClient(workers)
	defer client.CloseIdleConnections()
	var next atomic.Int64
	var group sync.WaitGroup
	for range min(workers, len(pieces)) {
		group.Add(1)
		go runWorker(ctx, stop, &group, client, pieces, &next, work)
	}
	group.Wait()
	return context.Cause(ctx)
}

func runWorker(ctx context.Context, stop context.CancelCauseFunc, group *sync.WaitGroup, client *http.Client,
	pieces []piece, next *atomic.Int64, work func(context.Context, *worker, piece) error) {
	defer group.Done()
	w, err := newWorker(client)
	if err != nil {
		stop(err)
		return
	}
	defer w.decoder.Close()
	for ctx.Err() == nil {
		i := next.Add(1) - 1
		if i >= int64(len(pieces)) {
			return
		}
		err = work(ctx, w, pieces[i])
		if err != nil {
			stop(fmt.Errorf("%s: %w", pieces[i].name, err)) // only the first cause is kept
			return
		}
		done.Add(pieces[i].bytes)
	}
}

// isTerminal tells whether f is attached to a terminal.
func isTerminal(f *os.File) bool {
	info, err := f.Stat()
	return err == nil && info.Mode()&os.ModeCharDevice != 0
}

// transfer runs forAll and prints the progress, then the rate. Periodic progress is shown only on a terminal.
func transfer(verb string, pieces []piece, t Transfer, work func(context.Context, *worker, piece) error) error {
	total := int64(0)
	for _, p := range pieces {
		total += p.bytes
	}
	moved.Store(0)
	done.Store(0)
	start := time.Now()
	var finished chan struct{}
	if !t.Quiet && isTerminal(os.Stderr) {
		finished = make(chan struct{})
		go printProgress(total, start, finished)
	}
	err := forAll(pieces, t.Workers, work)
	if finished != nil {
		close(finished)
	}
	if err != nil {
		return err
	}
	if !t.Quiet {
		fmt.Fprintf(os.Stderr, "%s of files: %s %s\n", size(total), verb, rate(moved.Load(), start))
	}
	return nil
}

func printProgress(total int64, start time.Time, finished chan struct{}) {
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-finished:
			return
		case <-ticker.C:
			fmt.Fprintf(os.Stderr, "  %s of %s done, %s\n", size(done.Load()), size(total), rate(moved.Load(), start))
		}
	}
}

func rate(bytes int64, start time.Time) string {
	seconds := max(time.Since(start).Seconds(), 0.001)
	return fmt.Sprintf("%s in %.0f s, %.0f Mbit/s", size(bytes), seconds, float64(bytes)*8/1e6/seconds)
}

func size(bytes int64) string {
	switch {
	case bytes >= 1e9:
		return fmt.Sprintf("%.2f GB", float64(bytes)/1e9)
	case bytes >= 1e6:
		return fmt.Sprintf("%.1f MB", float64(bytes)/1e6)
	case bytes >= 1e3:
		return fmt.Sprintf("%.1f kB", float64(bytes)/1e3)
	}
	return fmt.Sprintf("%d B", bytes)
}

// meter counts the bytes of one try, and gives it up when they stop coming.
type meter struct {
	reader io.Reader
	count  atomic.Int64
	stall  *time.Timer
	closed chan struct{} // closed when net/http does not need the reader any more, for an upload
	once   sync.Once
}

func (m *meter) Read(b []byte) (int, error) {
	n, err := m.reader.Read(b)
	m.count.Add(int64(n))
	moved.Add(int64(n))
	m.stall.Reset(stallTime)
	return n, err
}

func (m *meter) Close() error {
	m.once.Do(m.release)
	return nil
}

func (m *meter) release() {
	close(m.closed)
}

func (m *meter) wait() {
	<-m.closed
}

// refused is an error that will not change by trying again.
type refused struct {
	text string
}

func (r refused) Error() string {
	return r.text
}

// retry runs one of the try functions until it succeeds, is refused, or has failed too often.
func retry(ctx context.Context, w *worker, p piece, try func(context.Context, *worker, piece, int) error) error {
	delay := retryDelay
	for i := 1; ; i++ {
		err := try(ctx, w, p, i)
		var no refused
		if err == nil || errors.As(err, &no) {
			return err
		}
		if i == tries {
			return fmt.Errorf("failed %d times, last with: %w", tries, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay + time.Duration(rand.Int63n(int64(delay)))):
		}
		delay *= 2
	}
}

// compress puts the compressed piece of the local file in w.compressed.
func (w *worker) compress(p piece) error {
	f, err := os.Open(p.path)
	if err != nil {
		return err
	}
	defer f.Close()
	w.compressed.Reset()
	w.compressed.Grow(w.encoder.MaxEncodedSize(int(p.bytes))) // once per worker, instead of doubling several times
	w.encoder.ResetContentSize(&w.compressed, p.bytes)
	n, err := io.Copy(w.encoder, io.NewSectionReader(f, p.offset, p.bytes))
	if err != nil {
		return err
	}
	if n != p.bytes {
		return fmt.Errorf("the local file has become shorter")
	}
	return w.encoder.Close()
}

// samePiece tells whether the local file compresses to the piece in S4. If not, the contents may still be the same:
// another version of the zstd library may compress them differently.
func (w *worker) samePiece(p piece) (bool, error) {
	err := w.compress(p)
	return fmt.Sprintf("%x", md5.Sum(w.compressed.Bytes())) == p.md5, err
}

// uploadPiece sends a piece, or compares it with the one of S4 if it is already there.
func uploadPiece(ctx context.Context, w *worker, p piece) error {
	if p.md5 != "" {
		return comparePiece(ctx, w, p)
	}
	err := w.compress(p)
	if err != nil {
		return err
	}
	return retry(ctx, w, p, tryUpload)
}

// tryUpload sends w.compressed.
func tryUpload(ctx context.Context, w *worker, p piece, try int) error {
	ctx, cancel := context.WithCancel(ctx)
	body := meter{reader: bytes.NewReader(w.compressed.Bytes()), closed: make(chan struct{})}
	body.stall = time.AfterFunc(stallTime, cancel)
	defer body.stall.Stop()
	r, err := http.NewRequestWithContext(ctx, http.MethodPut, p.url, &body)
	if err != nil {
		cancel()
		return refused{"wrong URL from the server"}
	}
	defer body.wait() // net/http may still read after an early answer, and the next piece uses the same buffer
	defer cancel()
	r.ContentLength = int64(w.compressed.Len())
	r.Header.Set("If-None-Match", "*")
	a, err := w.client.Do(r)
	if err != nil {
		moved.Add(-body.count.Load())
		return withoutURL(err)
	}
	defer a.Body.Close()
	if a.StatusCode == http.StatusPreconditionFailed && try > 1 {
		return nil // the first try arrived and only its answer was lost
	}
	if a.StatusCode == http.StatusPreconditionFailed {
		return refused{"was uploaded by somebody else in the meantime; run the command again"}
	}
	if a.StatusCode != http.StatusOK {
		moved.Add(-body.count.Load())
		return statusError(a)
	}
	io.Copy(io.Discard, a.Body)
	if strings.Trim(a.Header.Get("ETag"), `"`) != fmt.Sprintf("%x", md5.Sum(w.compressed.Bytes())) {
		return refused{"S4 received another content"}
	}
	return nil
}

// downloadPiece fetches a piece, unless the local file has it from an interrupted download.
func downloadPiece(ctx context.Context, w *worker, p piece) error {
	if p.resume {
		same, err := w.samePiece(p)
		if err != nil || same {
			return err
		}
	}
	return retry(ctx, w, p, tryDownload)
}

func tryDownload(ctx context.Context, w *worker, p piece, _ int) error {
	f, err := os.OpenFile(p.path, os.O_WRONLY, 0)
	if err != nil {
		return refused{err.Error()}
	}
	defer f.Close()
	err = fetch(ctx, w, p, io.NewOffsetWriter(f, p.offset))
	if err != nil {
		return err
	}
	return f.Close()
}

// comparePiece checks that the local file has the same content as the piece in S4, which is only fetched in doubt.
func comparePiece(ctx context.Context, w *worker, p piece) error {
	same, err := w.samePiece(p)
	if err != nil || same {
		return err
	}
	return retry(ctx, w, p, tryCompare)
}

func tryCompare(ctx context.Context, w *worker, p piece, _ int) error {
	f, err := os.Open(p.path)
	if err != nil {
		return refused{err.Error()}
	}
	defer f.Close()
	return fetch(ctx, w, p, &comparer{local: io.NewSectionReader(f, p.offset, p.bytes)})
}

// comparer is a writer that refuses what differs from the local file.
type comparer struct {
	local  io.Reader
	buffer []byte
}

func (c *comparer) Write(b []byte) (int, error) {
	c.buffer = append(c.buffer[:0], b...)
	_, err := io.ReadFull(c.local, c.buffer)
	if err != nil {
		return 0, refused{err.Error()}
	}
	if !bytes.Equal(b, c.buffer) {
		return 0, refused{"the local file differs from the one of the same name in the catalog; files are never replaced"}
	}
	return len(b), nil
}

// fetch downloads a piece once and writes its decompressed content in out.
func fetch(ctx context.Context, w *worker, p piece, out io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return refused{"wrong URL from the server"}
	}
	stall := time.AfterFunc(stallTime, cancel)
	defer stall.Stop()
	a, err := w.client.Do(r)
	if err != nil {
		return withoutURL(err)
	}
	defer a.Body.Close()
	if a.StatusCode != http.StatusOK {
		return statusError(a)
	}
	hash := md5.New()
	body := meter{reader: a.Body, stall: stall}
	err = w.decompress(io.TeeReader(&body, hash), p.bytes, out)
	if err == nil && fmt.Sprintf("%x", hash.Sum(nil)) != p.md5 {
		err = fmt.Errorf("received another content")
	}
	if err != nil {
		moved.Add(-body.count.Load())
	}
	var local *os.PathError
	if errors.As(err, &local) {
		return refused{err.Error()} // such as a full disk
	}
	return err
}

// decompress reads in to its end and writes the content, which must have this size, in out. A longer one is not written
// further, since the next piece of the file comes there.
func (w *worker) decompress(in io.Reader, size int64, out io.Writer) error {
	err := w.decoder.Reset(in)
	if err != nil {
		return err
	}
	_, err = io.CopyN(out, w.decoder, size)
	if err == io.EOF {
		return fmt.Errorf("received a shorter content")
	}
	if err != nil {
		return err
	}
	n, err := io.Copy(io.Discard, io.LimitReader(w.decoder, 1))
	if err == nil && n > 0 {
		err = fmt.Errorf("received a longer content")
	}
	return err
}

// withoutURL removes the URL that net/http adds to its errors, since it holds a signature.
func withoutURL(err error) error {
	var e *url.Error
	if errors.As(err, &e) {
		return e.Err
	}
	return err
}

var s4Code = regexp.MustCompile(`<Code>([^<]*)</Code>`)

// statusError describes an answer of S4 other than a success. Trying again helps for some of them.
func statusError(a *http.Response) error {
	text := fmt.Sprintf("S4 answered %d", a.StatusCode)
	body, _ := io.ReadAll(io.LimitReader(a.Body, 4096))
	code := s4Code.FindSubmatch(body)
	if code != nil {
		text += " " + string(code[1])
	}
	if a.StatusCode >= 500 || a.StatusCode == http.StatusRequestTimeout || a.StatusCode == http.StatusTooManyRequests {
		return errors.New(text)
	}
	return refused{text}
}

// upload sends the files of the plans. paths are the local files, in the same order.
func upload(paths []string, plans []api.UploadPlan, t Transfer) error {
	var pieces []piece
	for i, plan := range plans {
		pieces = append(pieces, uploadPieces(paths[i], plan)...)
	}
	return transfer("sent", pieces, t, uploadPiece)
}

// download writes files next to their final place, with .part added, until finish renames them. paths are the final
// local files, in the same order. A file that is already there is kept if it is the same, and is an error otherwise.
func download(paths []string, downloads []api.Download, t Transfer) error {
	var missing, present []piece
	for i, d := range downloads {
		pieces := downloadPieces(paths[i], d)
		info, err := os.Stat(paths[i])
		if err == nil && !gitPointer(paths[i], info) {
			if info.Size() != d.Bytes {
				return fmt.Errorf("%s differs from the file in the catalog; files are never replaced", paths[i])
			}
			present = append(present, pieces...)
			continue
		}
		part := paths[i] + ".part"
		resuming := exists(part)
		err = makePartFile(part, d.Bytes)
		if err != nil {
			return err
		}
		for k := range pieces {
			pieces[k].path = part
			pieces[k].resume = resuming
		}
		missing = append(missing, pieces...)
	}
	err := forAll(present, t.Workers, comparePiece)
	if err != nil {
		return err
	}
	return transfer("received", missing, t, downloadPiece)
}

// finish gives the downloaded files their final names.
func finish(paths []string) error {
	for _, path := range paths {
		err := os.Rename(path+".part", path)
		if err != nil && !errors.Is(err, os.ErrNotExist) { // absent: the file was there before the download
			return err
		}
	}
	return nil
}

// cat downloads the pieces of a text file in order, verifies they are plain text, and writes them to out.
func cat(d api.Download, out io.Writer) error {
	pieces := downloadPieces("", d)
	client := newTransferClient(1)
	defer client.CloseIdleConnections()
	w, err := newWorker(client)
	if err != nil {
		return err
	}
	defer w.decoder.Close()
	var carry []byte
	for i, p := range pieces {
		err = retry(context.Background(), w, p, tryCat)
		if err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
		carry, err = checkText(w.compressed.Bytes(), carry, i == len(pieces)-1)
		if err != nil {
			return fmt.Errorf("%s: %w", d.Path, err)
		}
		_, err = out.Write(w.compressed.Bytes())
		if err != nil {
			return err
		}
	}
	return nil
}

func tryCat(ctx context.Context, w *worker, p piece, _ int) error {
	w.compressed.Reset()
	return fetch(ctx, w, p, &w.compressed)
}

// checkText refuses binary data: NUL bytes, non-text control characters, and invalid UTF-8.
func checkText(b, carry []byte, last bool) ([]byte, error) {
	if len(carry) > 0 {
		b = append(append([]byte(nil), carry...), b...)
	}
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			if !last && len(b) < utf8.UTFMax && !utf8.FullRune(b) {
				return append([]byte(nil), b...), nil // split across a piece boundary
			}
			return nil, fmt.Errorf("not a text file")
		}
		if (r < 0x20 && r != '\t' && r != '\n' && r != '\r' && r != '\f') || r == 0x7f {
			return nil, fmt.Errorf("not a text file")
		}
		b = b[n:]
	}
	return nil, nil
}

// makePartFile creates the file with its final size, or keeps the pieces of an interrupted download.
func makePartFile(path string, bytes int64) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	makeSparse(f)
	return f.Truncate(bytes)
}
