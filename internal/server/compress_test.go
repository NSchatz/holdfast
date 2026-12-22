package server

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
	"github.com/NSchatz/holdfast/internal/secret"
	"github.com/NSchatz/holdfast/internal/sourceoffer"
	"github.com/NSchatz/holdfast/internal/store"
	"github.com/NSchatz/holdfast/internal/ui"
)

// send makes one request over a real connection with exactly the headers given. The
// transport neither asks for gzip nor undoes it, so what is read is what was sent.
func send(t *testing.T, method, url string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	tr := &http.Transport{DisableCompression: true, DisableKeepAlives: true}
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s %s: %v", method, url, err)
	}
	return resp, body
}

func gunzip(t *testing.T, z []byte) []byte {
	t.Helper()
	zr, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		t.Fatalf("the body is not gzip: %v", err)
	}
	b, err := io.ReadAll(zr)
	if err != nil {
		t.Fatalf("the gzip body is cut short or corrupt: %v", err)
	}
	return b
}

// checkLength holds a response to a Content-Length that is the length of what was sent.
func checkLength(t *testing.T, what string, resp *http.Response, body []byte) {
	t.Helper()
	if got := resp.Header.Get("Content-Length"); got != strconv.Itoa(len(body)) {
		t.Errorf("%s: Content-Length %q over a body of %d bytes", what, got, len(body))
	}
}

// seedDone adds n finished rows with recorded outcomes, so the reads carry a body worth compressing.
func seedDone(t *testing.T, st *store.SQLite, n int) {
	t.Helper()
	for i := range n {
		p, fp := fmt.Sprintf("/lib/show/episode-%03d.mkv", i), fmt.Sprintf("%d:%d", 100+i, i)
		mustClaim(t, st, p, fp)
		// Figures that differ from row to row, as a real ledger's do.
		src, dst := int64(4_000_000_000+i*37_123_457), int64(1_300_000_000+i*11_234_567)
		mean, low, chroma := 94+float64(i*7919%500)/97, 81+float64(i*104729%900)/89, 38+float64(i*1299709%700)/83
		if err := st.Finish(context.Background(), p, fp, store.Done, &store.Outcome{
			Encoder: "cpu", SourceBytes: &src, OutputBytes: &dst, VmafMean: &mean, VmafMin: &low,
			VmafModel: "vmaf_v0.6.1", VmafPixFmt: "yuv420p10le", VmafChroma: &chroma,
			VmafChromaMetric: "psnr_cb/psnr_cr min (dB)", VmafStream: "v:0",
		}, 3); err != nil {
			t.Fatal(err)
		}
	}
}

var gzipHeader = map[string]string{"Accept-Encoding": "gzip"}

func TestAcceptsGzip(t *testing.T) {
	for _, tc := range []struct {
		header []string
		want   bool
	}{
		{nil, false},
		{[]string{""}, false},
		{[]string{"gzip"}, true},
		{[]string{"GZip"}, true},
		{[]string{"x-gzip"}, true},
		{[]string{"gzip, deflate, br, zstd"}, true},
		{[]string{"deflate, br"}, false},
		{[]string{"br", "gzip"}, true},
		{[]string{"gzip;q=0"}, false},
		{[]string{"gzip ; Q=0.000"}, false},
		{[]string{"gzip;q=0.001"}, true},
		{[]string{"gzip;q=1"}, true},
		{[]string{"*"}, true},
		{[]string{"*;q=0"}, false},
		{[]string{"gzip;q=0, *"}, false},
		{[]string{"*, gzip;q=0"}, false},
		{[]string{"*;q=0, gzip"}, true},
		{[]string{"identity"}, false},
		{[]string{"identity, gzip;q=0.5"}, false},
		{[]string{"identity;q=0.5, gzip;q=0.5"}, true},
		{[]string{"identity;q=0.5, *"}, true},
		{[]string{"identity;q=0"}, false},
		{[]string{"gzip;q=high"}, false},
		{[]string{"gzip;q=NaN"}, false},
		{[]string{"gzip;q=1.5"}, false},
		{[]string{"gzip;q=-1"}, false},
		{[]string{"gzipped, notgzip"}, false},
	} {
		if got := acceptsGzip(tc.header); got != tc.want {
			t.Errorf("acceptsGzip(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}

// A read is compressed for a client that asks and only for it. One that does not gets
// byte for byte what the encoder wrote, and both are told what the answer varied on.
func TestCompress_AReadIsCompressedOnlyForAClientThatAsks(t *testing.T) {
	h := newHarness(t, "")
	seedDone(t, h.st, 49)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	url := ts.URL + "/api/history"

	plain, want := send(t, http.MethodGet, url, nil)
	if plain.StatusCode != http.StatusOK || plain.Header.Get("Content-Encoding") != "" {
		t.Fatalf("no Accept-Encoding: %d, Content-Encoding %q", plain.StatusCode, plain.Header.Get("Content-Encoding"))
	}
	checkLength(t, "plain", plain, want)
	var decoded historyResponse
	if err := json.Unmarshal(want, &decoded); err != nil || len(decoded.History) != 50 {
		t.Fatalf("the plain body is not the history: %d rows, %v", len(decoded.History), err)
	}
	var again bytes.Buffer
	if err := json.NewEncoder(&again).Encode(decoded); err != nil || !bytes.Equal(again.Bytes(), want) {
		t.Errorf("the plain body is not what the encoder writes: %v", err)
	}

	z, zbody := send(t, http.MethodGet, url, gzipHeader)
	if z.Header.Get("Content-Encoding") != "gzip" {
		t.Fatalf("Accept-Encoding: gzip was answered with Content-Encoding %q", z.Header.Get("Content-Encoding"))
	}
	checkLength(t, "gzip", z, zbody)
	if !bytes.Equal(gunzip(t, zbody), want) {
		t.Error("the compressed body does not decompress to the plain one")
	}
	if len(zbody) >= len(want)/2 {
		t.Errorf("gzip took %d bytes to %d", len(want), len(zbody))
	}
	t.Logf("a history page of %d rows: %d bytes, %d with gzip", len(decoded.History), len(want), len(zbody))

	refused, body := send(t, http.MethodGet, url, map[string]string{"Accept-Encoding": "gzip;q=0, *"})
	if refused.Header.Get("Content-Encoding") != "" || !bytes.Equal(body, want) {
		t.Error("gzip;q=0 did not get the plain body")
	}
	for name, resp := range map[string]*http.Response{"plain": plain, "gzip": z, "q=0": refused} {
		if resp.Header.Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s: Vary %q", name, resp.Header.Get("Vary"))
		}
		if resp.Header.Get("Content-Type") != mediaJSON {
			t.Errorf("%s: Content-Type %q", name, resp.Header.Get("Content-Type"))
		}
		if resp.Header.Get("ETag") != "" {
			t.Errorf("%s: a read carries an ETag", name)
		}
	}
}

// The size threshold, at its edge.
func TestCompress_ASmallBodyIsLeftAlone(t *testing.T) {
	h := newHarness(t, "")
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Accept-Encoding", "gzip")
	for _, tc := range []struct {
		size int
		want string
	}{{minCompressBytes - 1, ""}, {minCompressBytes, "gzip"}} {
		rec := httptest.NewRecorder()
		h.srv.writeRead(rec, r, "test", strings.Repeat("a", tc.size-3)) // two quotes and a newline
		if got := rec.Header().Get("Content-Encoding"); got != tc.want {
			t.Errorf("writeRead of %d bytes: Content-Encoding %q, want %q", tc.size, got, tc.want)
		}
		st := newStaticBody("text/css; charset=utf-8", bytes.Repeat([]byte("a"), tc.size))
		if got := st.gzip != nil; got != (tc.want == "gzip") {
			t.Errorf("a static body of %d bytes: compressed %v", tc.size, got)
		}
	}
}

// A value that cannot be encoded is a 500 that says so, not an empty 200.
func TestCompress_AReadThatCannotBeEncodedIsRefused(t *testing.T) {
	h := newHarness(t, "")
	rec := httptest.NewRecorder()
	h.srv.writeRead(rec, httptest.NewRequest(http.MethodGet, "/", nil), "test", func() {})
	if rec.Code != http.StatusInternalServerError || !strings.Contains(rec.Body.String(), "test") {
		t.Errorf("answered %d %q", rec.Code, rec.Body.String())
	}
}

// Refusals keep their bodies, whatever encoding the client accepts, and so does the one
// read that repeats its request's text.
func TestCompress_RefusalsAndTheSearchAreNeverCompressed(t *testing.T) {
	h := newHarnessWith(t, "control-tok", "read-tok")
	seedDone(t, h.st, 20)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	long := strings.Repeat("status=bogus&", 60)
	for _, tc := range []struct {
		method, path, token string
		want                int
	}{
		{http.MethodGet, "/api/history", "", http.StatusUnauthorized},
		{http.MethodGet, "/api/history?" + long, "read-tok", http.StatusBadRequest},
		{http.MethodGet, "/api/exclusions", "read-tok", http.StatusUnauthorized},
		{http.MethodGet, "/api/nothing", "", http.StatusNotFound},
		{http.MethodPost, SchemaPath, "", http.StatusMethodNotAllowed},
		{http.MethodHead, SchemaPath, "", http.StatusMethodNotAllowed},
		{http.MethodGet, "/api/search?path=episode", "control-tok", http.StatusOK},
	} {
		header := map[string]string{"Accept-Encoding": "gzip"}
		if tc.token != "" {
			header["Authorization"] = "Bearer " + tc.token
		}
		resp, body := send(t, tc.method, ts.URL+tc.path, header)
		if resp.StatusCode != tc.want {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, resp.StatusCode, tc.want)
		}
		if enc := resp.Header.Get("Content-Encoding"); enc != "" {
			t.Errorf("%s %s: Content-Encoding %q", tc.method, tc.path, enc)
		}
		if tc.want == http.StatusOK && len(body) < minCompressBytes {
			t.Errorf("the search answered %d bytes, too few to have been compressed anyway", len(body))
		}
	}
}

// The event stream is never compressed or held back: each event is readable as text
// before the next one exists, for a client that offers gzip.
func TestCompress_TheEventStreamStillFlushesEachEvent(t *testing.T) {
	h := newHarness(t, "")
	seedDone(t, h.st, 20)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	go h.hub.Run(ctx)
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	tr := &http.Transport{DisableCompression: true}
	defer tr.CloseIdleConnections()
	resp, err := tr.RoundTrip(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if enc := resp.Header.Get("Content-Encoding"); enc != "" {
		t.Fatalf("the event stream is sent as %q", enc)
	}
	var got []byte
	readEvent := func(what string) string {
		buf := make([]byte, 4096)
		for {
			if i := bytes.Index(got, []byte("\n\n")); i >= 0 {
				event := string(got[:i])
				got = got[i+2:]
				return event
			}
			n, err := resp.Body.Read(buf)
			got = append(got, buf[:n]...)
			if err != nil {
				t.Fatalf("waiting for %s: %v", what, err)
			}
		}
	}
	if first := readEvent("the first event"); !strings.HasPrefix(first, "event: snapshot\ndata: {") {
		t.Fatalf("the first event is %.60q", first)
	}
	// Only now is there a second event to send, so the first was not waiting for it.
	h.ctrl.Pause()
	for !strings.Contains(readEvent("the paused event"), `"paused":true`) {
	}
}

// The document is served in both encodings, each under its own validator, and a client
// that already holds one of them is told so without the body.
func TestSchemaEndpoint_IsCompressedAndRevalidated(t *testing.T) {
	h := newHarnessWith(t, "control-tok", "read-tok")
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	url := ts.URL + SchemaPath
	want, err := h.srv.SurfaceJSON()
	if err != nil {
		t.Fatal(err)
	}

	plain, body := send(t, http.MethodGet, url, nil)
	if !bytes.Equal(body, want) {
		t.Error("a client without gzip did not get the document's own bytes")
	}
	z, zbody := send(t, http.MethodGet, url, gzipHeader)
	if z.Header.Get("Content-Encoding") != "gzip" || !bytes.Equal(gunzip(t, zbody), want) {
		t.Error("a client with gzip did not get the document compressed")
	}
	checkLength(t, "plain", plain, body)
	checkLength(t, "gzip", z, zbody)
	t.Logf("the surface document: %d bytes, %d with gzip", len(body), len(zbody))
	plainTag, gzipTag := plain.Header.Get("ETag"), z.Header.Get("ETag")
	if plainTag == gzipTag || len(plainTag) < 10 || !strings.HasPrefix(plainTag, `"`) || !strings.HasPrefix(gzipTag, `"`) {
		t.Fatalf("the two encodings carry the validators %s and %s", plainTag, gzipTag)
	}

	for _, tc := range []struct {
		name, accept, match, tag string
		want                     int
	}{
		{"plain, its own", "", plainTag, plainTag, http.StatusNotModified},
		{"gzip, its own", "gzip", gzipTag, gzipTag, http.StatusNotModified},
		{"in a list", "gzip", `"other", ` + gzipTag, gzipTag, http.StatusNotModified},
		{"weakened by a proxy", "gzip", "W/" + gzipTag, gzipTag, http.StatusNotModified},
		{"any", "gzip", "*", gzipTag, http.StatusNotModified},
		{"plain holding the gzip one", "", gzipTag, plainTag, http.StatusOK},
		{"gzip holding the plain one", "gzip", plainTag, gzipTag, http.StatusOK},
		{"another build's", "gzip", `"0123456789abcdef"`, gzipTag, http.StatusOK},
		{"unquoted", "gzip", strings.Trim(gzipTag, `"`), gzipTag, http.StatusOK},
	} {
		resp, body := send(t, http.MethodGet, url, map[string]string{"Accept-Encoding": tc.accept, "If-None-Match": tc.match})
		if resp.StatusCode != tc.want {
			t.Errorf("%s: %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
		if tc.want == http.StatusNotModified && (len(body) != 0 || resp.Header.Get("Content-Encoding") != "" || resp.Header.Get("Content-Length") != "") {
			t.Errorf("%s: a 304 with a body or a body's headers: %v", tc.name, resp.Header)
		}
		// The caching rules go out under both statuses: always ask, per encoding.
		for name, want := range map[string]string{"ETag": tc.tag, "Cache-Control": "no-cache", "Vary": "Accept-Encoding"} {
			if got := resp.Header.Get(name); got != want {
				t.Errorf("%s: %s = %q, want %q", tc.name, name, got, want)
			}
		}
	}
}

// A document that changed, which is what an upgrade does, has another validator in both
// encodings, so a copy kept from the old build is never confirmed.
func TestStaticBody_AnotherDocumentHasAnotherValidator(t *testing.T) {
	doc := strings.Repeat(`{"holdfast_version": "v1"}`, 100)
	was := newStaticBody(mediaJSON, []byte(doc))
	is := newStaticBody(mediaJSON, []byte(strings.Replace(doc, "v1", "v2", 1)))
	if was.identity.etag == is.identity.etag || was.gzip.etag == is.gzip.etag {
		t.Error("two documents share a validator")
	}
}

// A conditional request opens nothing: with no credential every gated read answers its
// 401 whatever validator is presented, and with one it answers in full.
func TestCompress_NoGatedReadAnswersNotModified(t *testing.T) {
	h := newHarnessWith(t, "control-tok", "read-tok")
	ts := httptest.NewServer(h.srv)
	defer ts.Close()
	for _, p := range []string{"/api/summary", "/api/queue", "/api/history", "/api/health", PlaybackPath, NodesReadPath, "/api/exclusions"} {
		header := map[string]string{"If-None-Match": "*", "Accept-Encoding": "gzip"}
		if resp, _ := send(t, http.MethodGet, ts.URL+p, header); resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s with no credential: %d, want 401", p, resp.StatusCode)
		}
		header["Authorization"] = "Bearer control-tok"
		resp, body := send(t, http.MethodGet, ts.URL+p, header)
		if resp.StatusCode != http.StatusOK || len(body) == 0 {
			t.Errorf("%s with the credential: %d and %d bytes, want the whole answer", p, resp.StatusCode, len(body))
		}
		if resp.Header.Get("Vary") != "Accept-Encoding" {
			t.Errorf("%s: Vary %q", p, resp.Header.Get("Vary"))
		}
	}
}

// Text assets are compressed; a small one and an image are sent as they are. A Range is
// ignored, so its answer is the whole asset and never a part of the compressed bytes.
func TestUI_TextAssetsAreCompressed(t *testing.T) {
	script := []byte(strings.Repeat("console.log('holdfast');\n", 200))
	png := bytes.Repeat([]byte{0x89, 'P', 'N', 'G'}, 1000)
	tree := uiTree()
	tree["assets/"+uiScript].Data = script
	tree["assets/logo-CCCC.png"] = &fstest.MapFile{Data: png}
	offer, err := sourceoffer.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	site, err := ui.Load(tree, offer)
	if err != nil {
		t.Fatal(err)
	}
	st := newStore(t)
	ctrl := NewController(context.Background(), func(context.Context) error { return nil }, discard())
	srv := New(context.Background(), config.Config{}, secret.Value{}, secret.Value{}, st, ctrl, NewHub(st, ctrl, discard()), nil, discard())
	srv.SetUI(site)
	ts := httptest.NewServer(srv)
	defer ts.Close()

	for _, tc := range []struct {
		name, accept string
		want         []byte
		enc, vary    string
	}{
		{uiScript, "gzip", script, "gzip", "Accept-Encoding"},
		{uiScript, "", script, "", "Accept-Encoding"},
		{uiScript, "gzip;q=0", script, "", "Accept-Encoding"},
		{"index-BBBB.css", "gzip", []byte("body{}"), "", ""},
		{"logo-CCCC.png", "gzip", png, "", ""},
	} {
		for _, rng := range []string{"", "bytes=0-9"} {
			header := map[string]string{"Accept-Encoding": tc.accept}
			if rng != "" {
				header["Range"] = rng
			}
			what := fmt.Sprintf("%s (Accept-Encoding %q, Range %q)", tc.name, tc.accept, rng)
			resp, body := send(t, http.MethodGet, ts.URL+UIAssetsPrefix+tc.name, header)
			checkLength(t, what, resp, body)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" {
				t.Errorf("%s: %d, Content-Range %q", what, resp.StatusCode, resp.Header.Get("Content-Range"))
			}
			if resp.Header.Get("Content-Encoding") != tc.enc || resp.Header.Get("Vary") != tc.vary {
				t.Errorf("%s: Content-Encoding %q, Vary %q", what, resp.Header.Get("Content-Encoding"), resp.Header.Get("Vary"))
			}
			if tc.enc == "gzip" {
				body = gunzip(t, body)
			}
			if !bytes.Equal(body, tc.want) {
				t.Errorf("%s: the body is not the asset", what)
			}
			if cc := resp.Header.Get("Cache-Control"); cc != "public, max-age=31536000, immutable" {
				t.Errorf("%s: Cache-Control %q", what, cc)
			}
		}
	}
}

// The assets of the UI this binary embeds, where one was built into it: every one the page
// is sent with is smaller with gzip than without.
func TestUI_TheEmbeddedAssetsShrink(t *testing.T) {
	offer, err := sourceoffer.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	site, err := ui.Load(ui.Embedded(), offer)
	if errors.Is(err, ui.ErrNotBuilt) {
		t.Log("no UI was built into this test binary")
		return
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("the page: %d bytes, sent as it is", len(site.Page()))
	for _, name := range site.AssetNames() {
		asset, _ := site.Asset(name)
		st := newStaticBody(asset.ContentType, asset.Body)
		if !compressible(asset.ContentType) || len(asset.Body) < minCompressBytes {
			continue
		}
		if st.gzip == nil {
			t.Errorf("%s: %d bytes of text and not compressed", name, len(asset.Body))
			continue
		}
		t.Logf("%s: %d bytes, %d with gzip", name, len(asset.Body), len(st.gzip.body))
	}
}
