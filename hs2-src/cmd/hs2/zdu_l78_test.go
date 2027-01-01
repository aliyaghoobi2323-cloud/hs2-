//go:build linux

package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// l78: a line with half-born links left out starts the hand-off; they are
// closed in the drain only (not before GO, nor in probation), every tick.
func TestZDUL78HalfBornDrain(t *testing.T) {
	r := newRig(t, okTime)
	r.behave = goodChild
	r.statsU = 1
	const line = "ZDU-OK links=93 zdu=90 half=3"
	r.o.peers = func() (bool, string) { return true, line }
	r.o.writePeers()
	if b, _ := os.ReadFile(filepath.Join(r.dir, "u.peers")); string(b) != line+"\n" {
		t.Fatalf("u.peers %q", b)
	}
	var calls, early atomic.Int32
	r.o.halfBorn = func() int {
		if !strings.HasPrefix(r.status(t), "OK") && calls.Load() == 0 {
			early.Add(1)
		}
		if calls.Add(1) == 1 {
			return 3
		}
		return 0
	}
	if got := r.o.handover(); got != "ok" {
		t.Fatalf("%q\n%s", got, r.logText())
	}
	for i := 0; i < 200 && calls.Load() < 3; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if calls.Load() < 3 || early.Load() != 0 {
		t.Fatalf("calls %d, before the commit %d", calls.Load(), early.Load())
	}
	if n := strings.Count(r.logText(), "drain: closed 3 half-born links"); n != 1 {
		t.Fatalf("%d log lines\n%s", n, r.logText())
	}
}
