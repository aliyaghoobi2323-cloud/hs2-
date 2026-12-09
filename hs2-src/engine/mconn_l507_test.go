package engine

import (
	"testing"
	"time"
)

// TestL507Hedge: a call hedge is asked only when every live sub rides one
// Iran IP AND that IP is suspicious; the open carries the IP to avoid; off,
// nothing happens; rate-bounded per conn.
func TestL507Hedge(t *testing.T) {
	old := l507On.Load()
	t.Cleanup(func() { l507On.Store(old) })
	now := time.Now()
	mk := func(path string, dark, stalled bool) *msub {
		s := &msub{key: path}
		s.dc.ok, s.dc.path, s.dc.isDark = true, path, dark
		if stalled {
			s.dc.unacked, s.dc.ackAt = 100, now.Add(-2*darkcallAfter())
		} else {
			s.dc.ackAt = now
		}
		return s
	}
	got := make(chan []any, 4)
	newM := func() *mConn {
		m := &mConn{iran: true, lite: true, kick: make(chan struct{}, 1)}
		m.open = func(_ mPlane, avoid []any) (mSub, any, error) { got <- avoid; return nil, nil, errMConnClosed }
		return m
	}
	waitOpen := func() (string, bool) {
		select {
		case a := <-got:
			_, h, ok := takeL507Mark(a)
			return h, ok
		case <-time.After(2 * time.Second):
			return "", false
		}
	}
	noOpen := func(why string) {
		select {
		case <-got:
			t.Fatal("hedge opened: " + why)
		case <-time.After(50 * time.Millisecond):
		}
	}
	same := func(d bool) []*msub {
		return []*msub{mk("10.0.0.3>10.0.1.2", d, false), mk("10.0.0.3>10.0.1.5", false, false)}
	}
	// key off: nothing even on a dark one-IP call
	l507On.Store(false)
	m := newM()
	m.mu.Lock()
	m.l507HedgeLocked(same(true), now)
	m.mu.Unlock()
	noOpen("key off")
	l507On.Store(true)
	// one IP, healthy: no hedge (first-sub placement untouched)
	m.mu.Lock()
	m.l507HedgeLocked(same(false), now)
	m.mu.Unlock()
	noOpen("healthy one-IP call")
	// two IPs, one dark: darkcall's own business, no hedge
	m.mu.Lock()
	m.l507HedgeLocked([]*msub{mk("10.0.0.3>10.0.1.2", true, false), mk("10.0.0.4>10.0.1.2", false, false)}, now)
	m.mu.Unlock()
	noOpen("subs on two IPs")
	// one stalled, the other fine: not enough
	m.mu.Lock()
	m.l507HedgeLocked([]*msub{mk("10.0.0.3>10.0.1.2", false, true), mk("10.0.0.3>10.0.1.5", false, false)}, now)
	m.mu.Unlock()
	noOpen("one stalled sub")
	// l507c: one dark sub of two on one IP is not enough (a link, not the IP)
	m.mu.Lock()
	m.l507HedgeLocked(same(true), now)
	m.mu.Unlock()
	noOpen("one dark sub")
	// a single live sub, dark: not enough either (>= 2 needed)
	m.mu.Lock()
	m.l507HedgeLocked([]*msub{mk("10.0.0.3>10.0.1.2", true, false)}, now)
	m.mu.Unlock()
	noOpen("single dark sub")
	// one IP, every sub dark or stalled: hedge off 10.0.0.3
	both := []*msub{mk("10.0.0.3>10.0.1.2", true, false), mk("10.0.0.3>10.0.1.5", false, true)}
	m.mu.Lock()
	m.l507HedgeLocked(both, now)
	m.mu.Unlock()
	if h, ok := waitOpen(); !ok || h != "10.0.0.3" {
		t.Fatalf("dark one-IP call: open %v host %q", ok, h)
	}
	// rate bound: again at once -> none (wait for openLight to finish first)
	for i := 0; i < 100; i++ {
		m.mu.Lock()
		o := m.lightOpening
		m.mu.Unlock()
		if !o {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	m.mu.Lock()
	m.lightRetryAt = time.Time{}
	m.l507HedgeLocked(both, now.Add(100*time.Millisecond))
	m.mu.Unlock()
	noOpen("within l507Every")
	// every sub stalled on one IP: hedge (new conn)
	m2 := newM()
	m2.mu.Lock()
	m2.l507HedgeLocked([]*msub{mk("10.0.0.4>10.0.1.2", false, true), mk("10.0.0.4>10.0.1.5", false, true)}, now)
	m2.mu.Unlock()
	if h, ok := waitOpen(); !ok || h != "10.0.0.4" {
		t.Fatalf("stalled one-IP call: open %v host %q", ok, h)
	}
	// the looser call rule
	if (&mConn{}).l507CallLikeLocked(now) || !(&mConn{callLikeAt: now.Add(-10 * time.Second)}).l507CallLikeLocked(now) || !(&mConn{l487Reg: true}).l507CallLikeLocked(now) {
		t.Fatal("l507CallLikeLocked")
	}
	// Kharej side never
	m3 := newM()
	m3.iran = false
	m3.mu.Lock()
	m3.l507HedgeLocked(both, now)
	m3.mu.Unlock()
	noOpen("kharej")
	// an LB low mark on one sub's link: hedge even with no darkcall evidence
	lowKey := "l507low"
	rescueLow.Store(lowKey, true)
	t.Cleanup(func() { rescueLow.Delete(lowKey) })
	lo := mk("10.0.0.1>10.0.1.2", false, false)
	lo.key = lowKey
	m4 := newM()
	m4.mu.Lock()
	m4.l507HedgeLocked([]*msub{lo, mk("10.0.0.1>10.0.1.5", false, false)}, now)
	m4.mu.Unlock()
	if h, ok := waitOpen(); !ok || h != "10.0.0.1" {
		t.Fatalf("low-marked one-IP call: open %v host %q", ok, h)
	}
	if a, h, ok := takeL507Mark([]any{1, l507Mark{host: "x"}, 2}); !ok || h != "x" || len(a) != 2 {
		t.Fatal("takeL507Mark")
	}
}
