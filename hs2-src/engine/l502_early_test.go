package engine

import (
	"testing"
	"time"
)

// The early rescue opens one hedge-role sub at HS2_L502_EARLY_MS only when
// the connection received nothing and every live sub's link is in
// retransmit; never with a healthy link, after a byte, twice, or with the
// key off.
func TestL502EarlyRescue(t *testing.T) {
	o666 := l666On.Swap(false) // l666: its extra mark is TestL666MarkOnlyRescue's
	t.Cleanup(func() { l666On.Store(o666) })
	oOn, oFR, oMin := l502On.Load(), l499FirstRescueOn.Load(), l502MinNs.Load()
	sick := map[any]bool{}
	h := func(s *msub, _ int64) (bool, bool) { return sick[s.key], sick[s.key] }
	l502SickHook.Store(&h)
	t.Cleanup(func() {
		l502On.Store(oOn)
		l499FirstRescueOn.Store(oFR)
		l502MinNs.Store(oMin)
		l502SickHook.Store(nil)
	})
	l502On.Store(true)
	l499FirstRescueOn.Store(true)
	l502MinNs.Store(int64(350 * time.Millisecond))
	now := time.Now()
	newM := func() (*mConn, []*msub, chan []any) {
		got := make(chan []any, 4)
		m := &mConn{iran: true, h3: true, lite: true, mode: planeLight}
		m.open = func(_ mPlane, a []any) (mSub, any, error) { got <- a; return nil, nil, errMConnClosed }
		live := []*msub{{key: 1, idx: 0}, {key: 2, idx: 1}}
		for _, s := range live {
			s.lastRecv.Store(monoNano(now))
		}
		return m, live, got
	}
	o0 := l502Stat.opens.Load()

	// before the window: wait for it, no open
	m, live, got := newM()
	sick[1], sick[2] = true, true
	if d := m.l502EarlyLocked(live, now.Add(100*time.Millisecond)); d < 200*time.Millisecond || d > 300*time.Millisecond {
		t.Fatalf("before the window: %v", d)
	}
	// both links in retransmit: one open with the hedge role, avoiding both
	if d := m.l502EarlyLocked(live, now.Add(400*time.Millisecond)); d <= 0 || l502Stat.opens.Load() != o0+1 || !m.l502Done {
		t.Fatalf("no early open: %v %d", d, l502Stat.opens.Load()-o0)
	}
	select {
	case a := <-got:
		if _, live := l480TakeLive(a); !hasHedgeMark(a) || !live || len(a) != 4 {
			t.Fatalf("avoid: %v", a)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("openLight not called")
	}
	for i := 0; i < 50; i++ { // openLight's error path clears lightOpening
		m.mu.Lock()
		o := m.lightOpening
		m.mu.Unlock()
		if !o {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if d := m.l502EarlyLocked(live, now.Add(500*time.Millisecond)); d != 0 || l502Stat.opens.Load() != o0+1 {
		t.Fatal("opened twice")
	}

	// one healthy link: keep polling, no open
	m, live, _ = newM()
	sick[2] = false
	if d := m.l502EarlyLocked(live, now.Add(400*time.Millisecond)); d != l502Poll || l502Stat.opens.Load() != o0+1 {
		t.Fatalf("healthy link: %v", d)
	}
	// past the window: done
	if d := m.l502EarlyLocked(live, now.Add(1600*time.Millisecond)); d != 0 || !m.l502Done {
		t.Fatal("past the window")
	}
	// received a byte: never
	m, live, _ = newM()
	sick[2] = true
	m.r.next = 5
	if d := m.l502EarlyLocked(live, now.Add(400*time.Millisecond)); d != 0 || l502Stat.opens.Load() != o0+1 {
		t.Fatal("received bytes: opened")
	}
	// key off, FIRSTRESCUE off, no hedge3 exit, Kharej: never
	for i, f := range []func(*mConn){
		func(*mConn) { l502On.Store(false) },
		func(*mConn) { l502On.Store(true); l499FirstRescueOn.Store(false) },
		func(m *mConn) { l499FirstRescueOn.Store(true); m.h3 = false },
		func(m *mConn) { m.iran = false },
	} {
		m, live, _ = newM()
		f(m)
		if d := m.l502EarlyLocked(live, now.Add(400*time.Millisecond)); d != 0 || l502Stat.opens.Load() != o0+1 {
			t.Fatalf("case %d: %v", i, d)
		}
	}
}

// l502b: the early buffer is held past its window only with both keys, on an
// Iran hedge3 conn that has received nothing, up to l502Until.
func TestL502ReplayHold(t *testing.T) {
	oR, oOn := l502Replay.Load(), l502On.Load()
	t.Cleanup(func() { l502Replay.Store(oR); l502On.Store(oOn) })
	now := time.Now()
	m := &mConn{iran: true, h3: true}
	m.early.until = now
	l502On.Store(true)
	l502Replay.Store(false)
	if m.l502HoldLocked(now.Add(300 * time.Millisecond)) {
		t.Fatal("replay key off: held")
	}
	l502Replay.Store(true)
	if !m.l502HoldLocked(now.Add(300 * time.Millisecond)) {
		t.Fatal("not held")
	}
	if m.l502HoldLocked(now.Add(l502Until + 100*time.Millisecond)) {
		t.Fatal("held past l502Until")
	}
	m.r.next = 1
	if m.l502HoldLocked(now.Add(300 * time.Millisecond)) {
		t.Fatal("held after a received byte")
	}
	m.r.next, m.h3 = 0, false
	if m.l502HoldLocked(now.Add(300 * time.Millisecond)) {
		t.Fatal("held without hedge3")
	}
}
