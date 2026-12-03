package engine

import (
	"testing"
	"time"
)

// TestL501Slow: a link with a write pending and nothing read for
// l501SlowFor is slow; a link that read after its last write, or whose
// pending write is fresh, is not.
func TestL501Slow(t *testing.T) {
	now := ctrlNow() + int64(time.Hour)
	ms := int64(time.Millisecond)
	slow := &linkMeter{}
	slow.lastRd.Store(now - 500*ms)
	slow.pendSince.Store(now - 450*ms)
	slow.lastWr.Store(now - 10*ms)
	if !l501Slow(slow, now) {
		t.Fatal("pending 450 ms, nothing read 500 ms: want slow")
	}
	answered := &linkMeter{}
	answered.lastWr.Store(now - 300*ms)
	answered.lastRd.Store(now - 20*ms)
	if l501Slow(answered, now) {
		t.Fatal("read after the last write: not slow")
	}
	fresh := &linkMeter{}
	fresh.lastRd.Store(now - 500*ms)
	fresh.pendSince.Store(now - 50*ms)
	fresh.lastWr.Store(now - 50*ms)
	if l501Slow(fresh, now) {
		t.Fatal("write pending only 50 ms: not slow")
	}
	if l501Slow(nil, now) {
		t.Fatal("nil meter: not slow")
	}
}

// TestL501EarlyDur: the key widens the early window to HS2_L501_WIN_MS and
// never narrows it; off, it is unchanged.
func TestL501EarlyDur(t *testing.T) {
	old := l501On.Load()
	defer l501On.Store(old)
	l501On.Store(false)
	if d := l501EarlyDur(200 * time.Millisecond); d != 200*time.Millisecond {
		t.Fatalf("off: %v", d)
	}
	l501On.Store(true)
	if d := l501EarlyDur(200 * time.Millisecond); d != l501Win {
		t.Fatalf("on: %v want %v", d, l501Win)
	}
	if d := l501EarlyDur(l501Win + time.Second); d != l501Win+time.Second {
		t.Fatalf("on, wider default kept: %v", d)
	}
}

// TestL501TickOnce: an Iran lite h3 conn that sent its request and received
// nothing waits until HS2_L501_MS, then opens one rescue sub with the hedge
// and fast marks; it never opens a second.
func TestL501TickOnce(t *testing.T) {
	old := l501On.Load()
	defer l501On.Store(old)
	l501On.Store(true)
	got := make(chan []any, 2)
	m := newMConn(1, true, func(p mPlane, avoid []any) (mSub, any, error) {
		got <- avoid
		return nil, nil, errMConnClosed
	})
	m.lite, m.h3, m.mode, m.sendOff = true, true, planeLight, 5
	live := []*msub{{m: m, key: "k0"}}
	m.mu.Lock()
	if d := m.l501TickLocked(live, m.zsBorn.Add(100*time.Millisecond)); d <= 0 || d > l501After {
		m.mu.Unlock()
		t.Fatalf("young conn: wait %v", d)
	}
	m.l501TickLocked(live, m.zsBorn.Add(l501After+time.Millisecond))
	m.lightOpening = false
	if d := m.l501TickLocked(live, m.zsBorn.Add(l501After+100*time.Millisecond)); d != 0 || !m.l501Done {
		m.mu.Unlock()
		t.Fatalf("second tick: %v done %v", d, m.l501Done)
	}
	m.mu.Unlock()
	select {
	case av := <-got:
		hm, fm := false, false
		for _, a := range av {
			switch a.(type) {
			case hedgeMark:
				hm = true
			case l501FastMark:
				fm = true
			}
		}
		if !hm || !fm {
			t.Fatalf("avoid %v: want hedge and fast marks", av)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no rescue open")
	}
	select {
	case <-got:
		t.Fatal("a second rescue open")
	case <-time.After(100 * time.Millisecond):
	}
}
