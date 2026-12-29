package tests

import (
	"bytes"
	"io"
	"log"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// proxy stands between kawalog and the two servers. It replaces the address of S4 in the answers of kawalogd by its own,
// so the transfers also pass through it, and it can break them.
type proxy struct {
	url     string // of the proxy
	catalog httputil.ReverseProxy
	s4      httputil.ReverseProxy
	mutex   sync.Mutex
	faults  map[string][]string // for the next transfers, by method: 503, cut, lost or corrupt
	count   map[string]int      // number of transfers, by method
}

func startProxy(t *testing.T) *proxy {
	p := &proxy{}
	quiet := log.New(io.Discard, "", 0) // a killed client is no error here
	p.catalog = httputil.ReverseProxy{Rewrite: toCatalog, ModifyResponse: p.replaceAddress, ErrorLog: quiet}
	p.s4 = httputil.ReverseProxy{Rewrite: toS4, ErrorLog: quiet}
	p.expect(nil)
	h := httptest.NewServer(p)
	t.Cleanup(h.Close)
	p.url = h.URL
	return p
}

// expect sets the faults to come and starts to count.
func (p *proxy) expect(faults map[string][]string) {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.faults = map[string][]string{}
	maps.Copy(p.faults, faults)
	p.count = map[string]int{}
}

// next counts a transfer and returns its fault, "" for none.
func (p *proxy) next(method string) string {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	p.count[method]++
	if len(p.faults[method]) == 0 {
		return ""
	}
	fault := p.faults[method][0]
	p.faults[method] = p.faults[method][1:]
	return fault
}

func (p *proxy) transfers(method string) int {
	p.mutex.Lock()
	defer p.mutex.Unlock()
	return p.count[method]
}

func toCatalog(r *httputil.ProxyRequest) {
	r.SetURL(&url.URL{Scheme: "http", Host: address})
}

func toS4(r *httputil.ProxyRequest) {
	r.Out.URL.Path = strings.TrimPrefix(r.Out.URL.Path, "/s4")
	r.Out.URL.RawPath = strings.TrimPrefix(r.Out.URL.RawPath, "/s4")
	endpoint, _ := url.Parse(*bucket.Options().BaseEndpoint)
	r.SetURL(endpoint)
}

func (p *proxy) replaceAddress(a *http.Response) error {
	content, err := io.ReadAll(a.Body)
	if err != nil {
		return err
	}
	endpoint := strings.TrimSuffix(*bucket.Options().BaseEndpoint, "/")
	content = bytes.ReplaceAll(content, []byte(endpoint), []byte(p.url+"/s4"))
	a.Body = io.NopCloser(bytes.NewReader(content))
	a.ContentLength = int64(len(content))
	a.Header.Set("Content-Length", strconv.Itoa(len(content)))
	return nil
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !strings.HasPrefix(r.URL.Path, "/s4/") {
		p.catalog.ServeHTTP(w, r)
		return
	}
	switch p.next(r.Method) {
	case "":
		p.s4.ServeHTTP(w, r)
	case "503":
		http.Error(w, "<Error><Code>SlowDown</Code></Error>", 503)
	case "cut": // the connection drops in the middle of an upload
		io.CopyN(io.Discard, r.Body, r.ContentLength/2)
		panic(http.ErrAbortHandler)
	case "lost": // S4 has done its work, but its answer does not arrive
		p.s4.ServeHTTP(httptest.NewRecorder(), r)
		panic(http.ErrAbortHandler)
	case "corrupt": // a download with another content
		answer := httptest.NewRecorder()
		p.s4.ServeHTTP(answer, r)
		w.Write(bytes.Repeat([]byte("x"), answer.Body.Len()))
	}
}
