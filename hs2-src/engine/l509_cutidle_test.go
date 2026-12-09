package engine

import (
	"testing"
	"time"
)

func TestL509CutIdleHold(t *testing.T) {
	old := l509CutIdle.Load()
	defer l509CutIdle.Store(old)
	l509CutIdle.Store(0)
	if l509CutIdleHold(true, false, time.Second) {
		t.Fatal("off: held")
	}
	l509CutIdle.Store(int64(30 * time.Second))
	h0 := l509Stat.held.Load()
	for _, c := range []struct {
		cut, force bool
		since      time.Duration
		want       bool
	}{
		{true, false, time.Second, true},
		{true, false, 29 * time.Second, true},
		{true, false, 30 * time.Second, false},
		{true, true, time.Second, false},   // the forced reclaim is unchanged
		{false, false, time.Second, false}, // not a cut-drained link
	} {
		if got := l509CutIdleHold(c.cut, c.force, c.since); got != c.want {
			t.Fatalf("%+v: got %v", c, got)
		}
	}
	if d := l509Stat.held.Load() - h0; d != 2 {
		t.Fatalf("held +%d, want 2", d)
	}
	if l509CutIdleLine() == "" {
		t.Fatal("no log part")
	}
}
