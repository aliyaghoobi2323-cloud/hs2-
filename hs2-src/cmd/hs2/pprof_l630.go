//go:build linux

package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// l630: profiles switched on and off in the running process. HS2_PPROF is
// read once at start and a ZDU hand-off keeps the old environment, so on a
// server with users it could only be turned on by a cold restart.
//
//	touch /run/hs2/UNIT.pprof.on     (UNIT without .service, e.g. hs2-out)
//	curl --unix-socket /run/hs2/pprof-PID.sock -o heap.pb 'http://x/debug/pprof/heap?gc=1'
//	rm /run/hs2/UNIT.pprof.on
//
// Every pprofMarkPoll one lstat looks for the marker; that is the whole cost
// while it is absent (no socket, no goroutine per request, no sampling
// change: the memory profile runs at Go's default rate in every hs2 build,
// so a heap profile covers the time since the process started).
// The marker must be a root-owned regular file, not group/other writable. The
// socket is the one of HS2_PPROF=unix (0600, per pid, so the old and the new
// process of a hand-off each serve their own) and is closed, with the
// profiles still running, when the marker goes or pprofMarkTTL after its
// mtime (touch it again for more; a first line such as "30m" sets another
// time, 1 h at most). A marker left behind never opens the socket again.
// HS2_L630_PPROFMARK=0 turns the watch off.
const (
	pprofMarkTTL    = 15 * time.Minute
	pprofMarkMaxTTL = time.Hour
)

var pprofMarkPoll = 3 * time.Second

// startPprofWatch returns a stop function (tests; the daemon runs it for life).
func startPprofWatch() (stop func()) {
	if os.Getenv("HS2_L630_PPROFMARK") == "0" {
		return func() {}
	}
	sweepStalePprofSocks(pprofRunDir) // of a process that was killed while it served
	w := &pprofWatch{path: filepath.Join(pprofRunDir, zduUnit()+".pprof.on")}
	quit, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(pprofMarkPoll)
		defer t.Stop()
		for {
			select {
			case <-quit:
				return
			case <-t.C:
				w.step(time.Now())
			}
		}
	}()
	return func() { close(quit); <-done }
}

type pprofWatch struct {
	path  string
	srv   *http.Server // nil: closed
	ln    *renamedUnix
	mtime time.Time // of the marker last looked at
	until time.Time // its end (monotonic)
	said  string    // last refusal logged
}

func (w *pprofWatch) step(now time.Time) {
	if w.srv == nil && (pprofSock.Load() != nil || pprofStopped.Load()) {
		return // HS2_PPROF serves for the whole life of the process
	}
	fi, err := os.Lstat(w.path)
	if err != nil {
		w.close("marker removed")
		w.mtime, w.said = time.Time{}, ""
		return
	}
	if err := zduSafeFile(w.path, false); err != nil {
		w.close("marker refused")
		w.mtime = time.Time{}
		w.refuse(err.Error())
		return
	}
	if !fi.ModTime().Equal(w.mtime) {
		w.mtime = fi.ModTime()
		age := max(now.Sub(w.mtime), 0) // an mtime in the future counts as now
		w.until = now.Add(pprofMarkFor(w.path) - age)
	}
	if !now.Before(w.until) {
		w.close("time is up")
		return
	}
	if w.srv != nil {
		return
	}
	ln, err := pprofListen("unix")
	if err != nil {
		w.refuse(err.Error())
		return
	}
	w.said = ""
	w.ln = ln.(*renamedUnix)
	w.srv = &http.Server{Handler: pprofLiveMux()}
	pprofSock.Store(&w.ln.path)
	if pprofStopped.Load() { // the process is on its way out (removePprofSock ran)
		w.close("process ends")
		return
	}
	go w.srv.Serve(w.ln)
	log.Printf("pprof: serving profiles on unix:%s until %s (%s)", w.ln.path, w.until.UTC().Format("15:04:05Z"), w.path)
}

func (w *pprofWatch) close(why string) {
	if w.srv == nil {
		return
	}
	w.srv.Close() // also ends running profiles
	w.ln.Close()  // Serve may not have taken it yet
	pprofSock.Store(nil)
	w.srv, w.ln = nil, nil
	log.Printf("pprof: socket closed (%s)", why)
}

func (w *pprofWatch) refuse(why string) {
	if w.said != why {
		w.said = why
		log.Printf("pprof: %s not honoured: %s", w.path, why)
	}
}

// pprofMarkFor: the serving time asked for in the marker's first line.
func pprofMarkFor(path string) time.Duration {
	f, err := os.Open(path)
	if err != nil {
		return pprofMarkTTL
	}
	defer f.Close()
	b := make([]byte, 32)
	n, _ := f.Read(b)
	s, _, _ := strings.Cut(string(b[:n]), "\n")
	if d, err := time.ParseDuration(strings.TrimSpace(s)); err == nil && d > 0 {
		return min(d, pprofMarkMaxTTL)
	}
	return pprofMarkTTL
}

// pprofLiveMux: the production socket, without the heap dump (it stops the
// world for as long as it writes and holds key material).
func pprofLiveMux() http.Handler {
	h := noFullStacks(pprofMux())
	return http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/debug/hs2heapdump") {
			http.Error(rw, fmt.Sprintf("%s is not served here", r.URL.Path), http.StatusForbidden)
			return
		}
		h.ServeHTTP(rw, r)
	})
}
