//go:build linux

package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func l630Setup(t *testing.T) (w *pprofWatch, sock string, get func(string) (int, string)) {
	oldDir, oldUID := pprofRunDir, zduRootUID
	pprofRunDir, zduRootUID = filepath.Join(t.TempDir(), "run"), uint32(os.Getuid())
	os.Mkdir(pprofRunDir, 0o700)
	pprofStopped.Store(false)
	pprofSock.Store(nil)
	w = &pprofWatch{path: filepath.Join(pprofRunDir, "u.pprof.on")}
	t.Cleanup(func() {
		w.close("test")
		pprofRunDir, zduRootUID = oldDir, oldUID
		pprofStopped.Store(false)
	})
	sock = filepath.Join(pprofRunDir, fmt.Sprintf("pprof-%d.sock", os.Getpid()))
	c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	return w, sock, func(path string) (int, string) {
		r, err := c.Get("http://x" + path)
		if err != nil {
			return 0, err.Error()
		}
		defer r.Body.Close()
		b, _ := io.ReadAll(r.Body)
		return r.StatusCode, string(b)
	}
}

func l630Mark(t *testing.T, w *pprofWatch, body string, mtime time.Time) {
	t.Helper()
	if err := os.WriteFile(w.path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(w.path, mtime, mtime); err != nil {
		t.Fatal(err)
	}
}

func l630Gone(t *testing.T, sock, when string) {
	t.Helper()
	if ents, _ := os.ReadDir(filepath.Dir(sock)); len(ents) > 1 || (len(ents) == 1 && ents[0].Name() != "u.pprof.on") {
		t.Fatalf("%s: left in the run dir: %v", when, ents)
	}
	if pprofSock.Load() != nil {
		t.Fatalf("%s: still marked as serving", when)
	}
}

var l630Sink [][]byte

// Off without the marker, on with it (0600, heap data there, full stacks and
// the heap dump refused), off when it goes, also for a profile under way.
func TestL630PprofMarkOnOff(t *testing.T) {
	w, sock, get := l630Setup(t)
	now := time.Now()
	w.step(now)
	l630Gone(t, sock, "no marker")
	for range 64 {
		l630Sink = append(l630Sink, make([]byte, 1<<20))
	}
	l630Mark(t, w, "", now)
	w.step(now)
	fi, err := os.Lstat(sock)
	if err != nil || fi.Mode()&os.ModeSocket == 0 || fi.Mode().Perm() != 0o600 {
		t.Fatalf("socket: %v %v", fi, err)
	}
	if runtime.MemProfileRate != 512*1024 {
		t.Fatalf("MemProfileRate %d", runtime.MemProfileRate)
	}
	if c, b := get("/debug/pprof/heap?gc=1&debug=1"); c != 200 || !strings.Contains(b, "TestL630PprofMarkOnOff") {
		t.Fatalf("heap: %d, allocations from before the marker missing", c)
	}
	l630Sink = nil
	for path, want := range map[string]int{
		"/debug/pprof/goroutine?debug=1":         200,
		"/debug/pprof/goroutine?debug=2":         403,
		"/debug/pprof/goroutine?debug=3":         403,
		"/debug/pprof/%67oroutine?debug=2":       403,
		"/debug/pprof/goroutine?debug=2&debug=1": 403,
		"/debug/hs2heapdump":                     403,
		"/debug/pprof/cmdline":                   404,
		"/debug/pprof/":                          200,
	} {
		if c, _ := get(path); c != want {
			t.Errorf("%s: %d, want %d", path, c, want)
		}
	}
	w.step(now.Add(time.Minute))
	if _, err := os.Lstat(sock); err != nil {
		t.Fatal("closed while the marker is there")
	}
	done := make(chan time.Duration, 1)
	go func() { t0 := time.Now(); get("/debug/pprof/profile?seconds=20"); done <- time.Since(t0) }()
	time.Sleep(300 * time.Millisecond)
	os.Remove(w.path)
	w.step(now.Add(time.Minute))
	l630Gone(t, sock, "marker removed")
	if d := <-done; d > 5*time.Second {
		t.Fatalf("a running profile outlived the socket by %v", d)
	}
	// the profiler is free again
	l630Mark(t, w, "", now)
	w.step(now)
	for i := 0; ; i++ {
		if c, _ := get("/debug/pprof/profile?seconds=1"); c == 200 {
			break
		} else if i == 20 {
			t.Fatalf("CPU profile after the cut one: %d", c)
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// The time runs from the marker's mtime, so a new process (a ZDU hand-off, a
// restart) serves for the rest of it, and a forgotten marker never reopens.
func TestL630PprofMarkTTL(t *testing.T) {
	w, sock, _ := l630Setup(t)
	open := func() bool { _, err := os.Lstat(sock); return err == nil }
	now := time.Now()
	l630Mark(t, w, "", now)
	w.step(now)
	w.step(now.Add(pprofMarkTTL - time.Second))
	if !open() {
		t.Fatal("closed early")
	}
	w.step(now.Add(pprofMarkTTL))
	l630Gone(t, sock, "time up")
	w.step(now.Add(pprofMarkTTL + time.Minute))
	l630Gone(t, sock, "time long up")

	next := &pprofWatch{path: w.path} // the new process
	defer next.close("test")
	next.step(now.Add(10 * time.Minute))
	if !open() {
		t.Fatal("the new process does not serve")
	}
	next.step(now.Add(pprofMarkTTL))
	l630Gone(t, sock, "new process, time up")
	(&pprofWatch{path: w.path}).step(now.Add(time.Hour))
	l630Gone(t, sock, "old marker, new process")

	l630Mark(t, w, "", now.Add(20*time.Minute)) // touched again
	w.step(now.Add(20 * time.Minute))
	if !open() {
		t.Fatal("touch does not renew")
	}
	os.Remove(w.path)
	w.step(now)

	for body, want := range map[string]time.Duration{"30m\n": 30 * time.Minute, "9h": pprofMarkMaxTTL, "x": pprofMarkTTL, "-1m": pprofMarkTTL} {
		l630Mark(t, w, body, now)
		if d := pprofMarkFor(w.path); d != want {
			t.Errorf("%q: %v, want %v", body, d, want)
		}
	}
	l630Mark(t, w, "", now.Add(100*time.Hour)) // mtime in the future
	w.step(now)
	w.step(now.Add(pprofMarkTTL))
	l630Gone(t, sock, "future mtime")
}

func TestL630PprofMarkRefused(t *testing.T) {
	w, sock, _ := l630Setup(t)
	now := time.Now()
	try := func(name string) {
		t.Helper()
		w.step(now)
		l630Gone(t, sock, name)
		if w.said == "" {
			t.Fatalf("%s: no reason logged", name)
		}
		os.RemoveAll(w.path)
		w.step(now)
	}
	l630Mark(t, w, "", now)
	os.Chmod(w.path, 0o666)
	try("world-writable")
	l630Mark(t, w, "", now)
	zduRootUID++
	try("other owner")
	zduRootUID--
	os.Symlink("/etc/hostname", w.path)
	try("symlink")
	os.Mkdir(w.path, 0o700)
	try("directory")
	// made loose while serving: closed
	l630Mark(t, w, "", now)
	w.step(now)
	os.Chmod(w.path, 0o666)
	try("loosened while serving")
}

// The process's end removes the socket and nothing opens it again; with
// HS2_PPROF set the marker changes nothing.
func TestL630PprofMarkExitAndEnv(t *testing.T) {
	w, sock, get := l630Setup(t)
	now := time.Now()
	l630Mark(t, w, "", now)
	w.step(now)
	removePprofSock()
	if _, err := os.Lstat(sock); err == nil {
		t.Fatal("socket left at exit")
	}
	w.close("test")
	w.step(now)
	l630Gone(t, sock, "after exit")

	pprofStopped.Store(false)
	t.Setenv("HS2_PPROF", "unix")
	startPprof()
	defer removePprofSock()
	w.step(now)
	os.Remove(w.path)
	w.step(now)
	if c, _ := get("/debug/pprof/heap"); w.srv != nil || c != 200 {
		t.Fatalf("HS2_PPROF=unix: %d, watcher serving %v", c, w.srv != nil)
	}
	if c, _ := get("/debug/pprof/goroutine?debug=2"); c != 403 {
		t.Fatalf("HS2_PPROF=unix goroutine?debug=2: %d", c)
	}
}

// l662: a late second Close of an old listener (http.Server.Serve's own, when
// its goroutine ends after the switch) must leave the next one's socket alone.
func TestL662PprofLateClose(t *testing.T) {
	_, sock, _ := l630Setup(t)
	a, err := pprofListen("unix")
	if err != nil {
		t.Fatal(err)
	}
	a.Close()
	b, err := pprofListen("unix")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	a.Close()
	if _, err := os.Lstat(sock); err != nil {
		t.Fatal("the late Close of the old listener removed the new socket")
	}
}

func TestL630PprofWatchLoop(t *testing.T) {
	w, sock, _ := l630Setup(t)
	old := pprofMarkPoll
	pprofMarkPoll = 10 * time.Millisecond
	defer func() { pprofMarkPoll = old }()
	t.Setenv("HS2_UNIT", "u.service")
	wait := func(want bool) bool {
		for range 300 {
			if _, err := os.Lstat(sock); (err == nil) == want {
				return true
			}
			time.Sleep(10 * time.Millisecond)
		}
		return false
	}
	t.Setenv("HS2_L630_PPROFMARK", "0")
	l630Mark(t, w, "", time.Now())
	startPprofWatch()
	time.Sleep(100 * time.Millisecond)
	if _, err := os.Lstat(sock); err == nil {
		t.Fatal("HS2_L630_PPROFMARK=0 serves")
	}
	os.Setenv("HS2_L630_PPROFMARK", "")
	c := exec.Command("true")
	if err := c.Run(); err != nil {
		t.Skip(err)
	}
	stale := filepath.Join(pprofRunDir, fmt.Sprintf("pprof-%d.sock", c.Process.Pid))
	ln, err := net.Listen("unix", stale)
	if err != nil {
		t.Fatal(err)
	}
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	ln.Close()
	stop := startPprofWatch()
	defer stop()
	if _, err := os.Lstat(stale); err == nil {
		t.Fatal("a killed process's socket is still there after the next start")
	}
	if !wait(true) {
		t.Fatal("not opened")
	}
	os.Remove(w.path)
	if !wait(false) {
		t.Fatal("not closed")
	}
}
