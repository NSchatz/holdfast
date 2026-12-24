package main

// A hold only delays work, shown on the whole daemon: the scheduler with its Tautulli client, the
// operator's pause over the API, the engine's feed, the notifications and the summary, joined as
// runServer joins them. When a scan starts after a hold is internal/server's putoff_test.go, on a
// clock of its own; here only the order of things is looked at.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/NSchatz/holdfast/internal/config"
)

// holdsLab is a daemon over a library of files that are no media, so that each is decided by one
// probe and nothing is encoded. The probe of a file waits while the file `hold` exists.
type holdsLab struct {
	*testing.T
	dir, lib, base, hold, probes string
	streams                      atomic.Int32

	mu   sync.Mutex
	sent []string // what was sent about a scan, and not about a file
}

func newHoldsLab(t *testing.T) *holdsLab {
	t.Helper()
	ffprobe, err := exec.LookPath(envOr("HOLDFAST_FFPROBE", "ffprobe"))
	if err != nil {
		t.Fatalf("::error:: ffprobe is required: %v", err)
	}
	dir := t.TempDir()
	l := &holdsLab{T: t, dir: dir, lib: filepath.Join(dir, "media"),
		hold: filepath.Join(dir, "hold"), probes: filepath.Join(dir, "probes")}
	if err := os.MkdirAll(l.lib, 0o755); err != nil {
		t.Fatal(err)
	}
	shim := filepath.Join(dir, "ffprobe")
	writeFile(t, shim, fmt.Sprintf(`#!/bin/sh
case "$*" in
*%s/*.mkv*)
	printf '%%s\n' "$*" >> %q
	while [ -e %q ]; do sleep 0.05; done
	;;
esac
exec %q "$@"
`, l.lib, l.probes, l.hold, ffprobe), 0o755)
	t.Setenv("HOLDFAST_FFPROBE", shim)
	return l
}

func (l *holdsLab) serve() (stop func()) {
	l.Helper()
	tautulli := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"response":{"result":"success","data":{"stream_count":"%d"}}}`, l.streams.Load())
	}))
	l.Cleanup(tautulli.Close)
	notified := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if body, _ := io.ReadAll(r.Body); strings.Contains(string(body), "transcode scan") {
			l.mu.Lock()
			l.sent = append(l.sent, string(body))
			l.mu.Unlock()
		}
	}))
	l.Cleanup(notified.Close)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		l.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()
	l.base = "http://" + addr
	ref := func(name, value string) string {
		writeFile(l.T, filepath.Join(l.dir, name), value+"\n", 0o400)
		return "file:" + filepath.Join(l.dir, name)
	}
	// scan_interval_sec is left at its default: no scan comes round by itself. The preset and the
	// one thread are for the encoder check of the start, which is the only encode there is.
	cfgPath := filepath.Join(l.dir, "config.yaml")
	writeFile(l.T, cfgPath, "library_roots:\n  - "+l.lib+"\nstate_dir: "+filepath.Join(l.dir, "state")+
		"\nserver_addr: "+addr+"\nworkers: 1\nvmaf_enable: false\npreset: ultrafast\nx265_cpus: 1"+
		"\nserver_auth_token: "+ref("control.token", "control")+
		"\nnotify_url: "+ref("notify.url", "generic+"+notified.URL+"/hook")+
		"\ntautulli_url: "+tautulli.URL+"\ntautulli_api_key: "+ref("tautulli.key", "key")+"\n", 0o600)
	cfg, err := config.Load(cfgPath)
	if err != nil {
		l.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- runServer(ctx, cfg, discardLog(), io.Discard) }()
	return func() {
		cancel()
		select {
		case <-done:
		case <-time.After(waitHTTPFloor):
			l.Error("runServer did not end")
		}
	}
}

// until waits for the daemon to say or do something. The wait is a hang guard, not a speed claim.
func (l *holdsLab) until(what string, there func() bool) {
	l.Helper()
	for deadline := time.Now().Add(waitHTTPFloor); !there(); time.Sleep(25 * time.Millisecond) {
		if time.Now().After(deadline) {
			l.Fatalf("%s did not come about; the summary is %s", what, httpGet(l.T, l.base+"/api/summary"))
		}
	}
}

// untilIdle waits until no scan runs and one is put off by hold, or none is where hold is nil.
func (l *holdsLab) untilIdle(hold any) {
	l.Helper()
	l.until(fmt.Sprintf("an idle daemon with a scan put off by %v", hold), func() bool {
		var got map[string]any
		if err := json.Unmarshal([]byte(httpGet(l.T, l.base+"/api/summary")), &got); err != nil {
			l.Fatal(err)
		}
		by, there := got["scan_put_off_by"]
		return there && by == hold && got["scanning"] == false
	})
}

// probed is the library's files in the order they were first probed.
func (l *holdsLab) probed() []string {
	l.Helper()
	b, err := os.ReadFile(l.probes)
	if err != nil && !os.IsNotExist(err) {
		l.Fatal(err)
	}
	var files []string
	for line := range strings.Lines(string(b)) {
		_, name, _ := strings.Cut(line, l.lib+"/")
		name, _, _ = strings.Cut(name, ".mkv")
		if !slices.Contains(files, name) {
			files = append(files, name)
		}
	}
	return files
}

func (l *holdsLab) post(path string) {
	l.Helper()
	if code := httpPostCode(l.T, l.base+path, "control"); code != http.StatusOK {
		l.Fatalf("POST %s = %d, want 200", path, code)
	}
}

func TestServe_AHoldOnlyDelaysTheScan(t *testing.T) {
	l := newHoldsLab(t)
	add := func(name string) { writeFile(t, filepath.Join(l.lib, name+".mkv"), "no media", 0o644) }
	add("b")
	add("c")
	writeFile(t, l.hold, "", 0o600)
	l.streams.Store(1)
	defer l.serve()()
	waitHTTP(t, l.base+"/api/summary", waitHTTPFloor)

	// Somebody is watching as the daemon starts: the scan of the start is put off.
	l.untilIdle("media is currently streaming (Tautulli)")
	if got := l.probed(); got != nil {
		t.Fatalf("%v were probed while somebody was watching", got)
	}
	// A file that arrives while the scan waits is seen by it, though the start listed the library
	// before the file was there.
	add("a")

	// The stream ends and the scan starts. A resume asks at once, where the scan loop would ask
	// within a minute.
	l.streams.Store(0)
	l.post("/api/pause")
	l.post("/api/resume")
	l.until("the first probe", func() bool { return len(l.probed()) > 0 })

	// The operator pauses while the first file is being worked on. That file is finished, the
	// others wait, and nobody is told that the library is done.
	l.post("/api/pause")
	if err := os.Remove(l.hold); err != nil {
		t.Fatal(err)
	}
	l.untilIdle("paused")
	if got, want := l.probed(), []string{"a"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v were probed before the pause took hold, want %v", got, want)
	}

	// The resume starts a scan that takes the rest, and that one is the library's.
	l.post("/api/resume")
	l.untilIdle(nil)
	if got, want := l.probed(), []string{"a", "b", "c"}; !reflect.DeepEqual(got, want) {
		t.Errorf("%v have been probed after the resume, want %v", got, want)
	}
	sent := func() []string { l.mu.Lock(); defer l.mu.Unlock(); return slices.Clone(l.sent) }
	l.until("a message about each of the two scans", func() bool { return len(sent()) == 2 })
	for i, want := range []string{"transcode scan on hold (paused): ", "transcode scan complete: "} {
		if got := sent()[i]; !strings.Contains(got, want) {
			t.Errorf("message %d is %q, want %q", i+1, got, want)
		}
	}
}
