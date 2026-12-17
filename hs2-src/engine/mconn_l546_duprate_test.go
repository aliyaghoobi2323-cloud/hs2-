package engine

import (
	"testing"
	"time"
)

func setL546(t *testing.T, on bool) {
	t.Helper()
	old := l546DupRate.Load()
	l546DupRate.Store(on)
	t.Cleanup(func() { l546DupRate.Store(old) })
}

// l546Writer replays the l543 r3B writer 40 times: a heavy lite download
// (9 MB in a 3.7 s window: its 64 KB Writes stalled on a full primary), the
// next Write starting `idle` after the last returned. It returns the bytes
// of the Writes that ran with dup on: each of their chunks may be the ONLY
// copy on a non-primary sub (the primary's queue is full), and the next 9 MB
// of stream put that hole beyond the 6 MB HEAVYKEEP ring.
func l546Writer(t *testing.T, on bool, idle time.Duration) int {
	t.Helper()
	setL546(t, on)
	m := &mConn{lite: true, mode: planeLight}
	lone := 0
	for i := 0; i < 40; i++ {
		now := time.Now()
		m.dupStart, m.dupBytes, m.dupOff = now.Add(-3700*time.Millisecond-idle), 9<<20, true
		m.l546WEnd = now.Add(-idle - 5*time.Millisecond)
		m.noteWriteLocked(32 << 10)
		if !m.dupOff {
			lone += 32 << 10
		}
	}
	return lone
}

// Off: every stall looks quiet and re-opens dup (r3B: 13.5 MB gap > 6 MB
// ring). On: none.
func TestL546DupRateBusyWriter(t *testing.T) {
	if 9<<20 <= 6<<20 {
		t.Fatal("scenario: window bytes do not exceed the ring")
	}
	off := l546Writer(t, false, 0)
	if off == 0 {
		t.Fatalf("off: dup never re-opened (the r3B case is not reproduced)")
	}
	on := l546Writer(t, true, 0)
	if on != 0 {
		t.Fatalf("on: %d bytes written with dup on after a busy stall, want 0", on)
	}
	t.Logf("dup-on bytes after busy stalls: off %d, on %d (held %d)", off, on, l546Stat.held.Load())
}

// On: a conn idle between Writes (burst, think time, burst) still re-opens
// dup as before: light users keep their copies.
func TestL546DupRateIdleStillDups(t *testing.T) {
	on := l546Writer(t, true, 2*time.Second)
	off := l546Writer(t, false, 2*time.Second)
	if on == 0 || on != off {
		t.Fatalf("idle writer: dup-on bytes on %d off %d, want equal and > 0", on, off)
	}
}
