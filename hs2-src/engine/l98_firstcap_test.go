package engine

import (
	"testing"
	"time"
)

// TestL98FirstCap: RTT پینگ ۶ ثانیه است: بی سقف لینک تا ۱۸ ثانیه سالم شمرده می‌شود.
func TestL98FirstCap(t *testing.T) {
	o := l98FirstCap
	t.Cleanup(func() { l98FirstCap = o })
	m := &linkMeter{}
	m.rttMicros.Store(6_000_000)
	now := ctrlNow()
	set := func(rd time.Duration) {
		m.lastRd.Store(now - int64(rd))
		m.lastWr.Store(now)
		m.pendSince.Store(now - int64(rd))
	}
	set(2 * time.Second)
	l98FirstCap = 0
	if l576Stuck(m, now, 2*time.Second) || l98FirstStuck(m, now, 2*time.Second) {
		t.Fatal("key off: stuck")
	}
	l98FirstCap = 1500 * time.Millisecond
	if !l98FirstStuck(m, now, 2*time.Second) {
		t.Fatal("not stuck after 2 s")
	}
	if l98FirstStuck(m, now, time.Second) {
		t.Fatal("stuck while the open is young")
	}
	set(700 * time.Millisecond)
	if l98FirstStuck(m, now, 2*time.Second) {
		t.Fatal("stuck on a link that read 700 ms ago")
	}
}
