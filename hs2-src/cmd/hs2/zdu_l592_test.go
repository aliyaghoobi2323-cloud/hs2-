//go:build linux

package main

import (
	"os"
	"strings"
	"testing"
	"time"
)

// l592: a hand-off that cannot get its links is refused before anything is
// spawned or paused; HS2_L592_FORCE=1 in UNIT.next overrides.
func TestL592StartCheckRefuses(t *testing.T) {
	r := newRig(t, okTime)
	r.behave = goodChild
	r.o.startCheck = func() string { return "87% of the path weight is cut" }
	if got := r.o.handover(); got != "refused-links" {
		t.Fatalf("result %q\n%s", got, r.logText())
	}
	if !strings.Contains(r.logText(), "zdu: handover refused: links: 87%") || strings.Contains(r.logText(), "spawned") {
		t.Fatal(r.logText())
	}
	p := r.o.runDir + "/" + r.o.unit + ".next"
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, append(b, "\nHS2_L592_FORCE=1\n"...), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.o.handover(); got != "ok" {
		t.Fatalf("forced: result %q\n%s", got, r.logText())
	}
}

// The warm wait ends at once, below the need, when the engine says give up.
func TestL592WarmWaitGivesUp(t *testing.T) {
	old := zduGiveUp
	t.Cleanup(func() { zduGiveUp = old })
	zduGiveUp = func(links, need int) string {
		if links < need {
			return "cut"
		}
		return ""
	}
	l, w := zduWarmWait(func() (int, int) { return 24, 0 }, func() int { return 1 }, func() int { return 84 })
	if w > 500*time.Millisecond || zduWarmOK(l, 1, 84) {
		t.Fatalf("%d links after %v", l, w)
	}
}
