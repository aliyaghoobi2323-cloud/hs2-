package engine

import (
	"net"
	"testing"
	"time"
)

// l583Sim drives an exit call's darkcall visits on a made-up clock. A sub's
// link acks and reads until its cut time (from the start; <0: never cut); sub 2 joins at join.
type l583Sim struct {
	m    *mConn
	s    []*msub
	cut  map[int]time.Duration
	back map[int]time.Duration // reads and acks again from here
	at   time.Duration
	log  []int // primary after each switch
	when []time.Duration
}

const l583Tick = 200 * time.Millisecond

func l583Start(t *testing.T, on, iran bool, cut map[int]time.Duration) *l583Sim {
	old598 := l598On.Swap(false) // l598 (on by default) mends the same wait: off here
	t.Cleanup(func() { l598On.Store(old598) })
	t.Helper()
	cs223Keys(t)
	setDarkcall(t)
	holdDarkcallLoop(t)
	setDarkcallTimes(time.Second, 3*time.Second)
	setB342(t, true, 85*time.Millisecond)
	old := l583On.Load()
	l583On.Store(on)
	t.Cleanup(func() { l583On.Store(old) })
	m, s := l574Conn(iran, 2, 0, time.Now())
	x := &l583Sim{m: m, s: s, cut: cut, back: map[int]time.Duration{}}
	tcs := map[*msub]*net.TCPConn{}
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
	darkcallReadSet(func(s *msub) (*net.TCPConn, string, int64, uint64, uint32, uint8, uint32, bool) {
		if tcs[s] == nil {
			tcs[s] = &net.TCPConn{}
		}
		live := x.at - 10*time.Millisecond
		if c, ok := x.cut[s.idx]; ok && c >= 0 && x.at > c {
			live = c
			if b, ok := x.back[s.idx]; ok && x.at >= b {
				live = x.at - 10*time.Millisecond
			}
		}
		return tcs[s], "2>" + string(rune('a'+s.idx)), int64(time.Hour + live), uint64(time.Hour + live), 100, 0, 0, true
	})
	return x
}

func (x *l583Sim) join(idx int) {
	to := &msub{m: x.m, idx: idx, missEnd: x.m.sendOff}
	x.m.subs = append(x.m.subs, to)
	x.s = append(x.s, to)
}

func (x *l583Sim) run(base time.Time, until time.Duration, step func(at time.Duration)) {
	for ; x.at <= until; x.at += l583Tick {
		now := base.Add(x.at)
		x.m.mu.Lock()
		if step != nil {
			step(x.at)
		}
		x.m.callLikeAt = now
		for _, s := range x.s {
			s.lastRecv.Store(monoNano(now))
		}
		p := x.m.primary.Load()
		x.m.darkcallLocked(now, int64(time.Hour+x.at))
		if q := x.m.primary.Load(); q != p {
			x.log, x.when = append(x.log, q.idx), append(x.when, x.at)
		}
		x.m.mu.Unlock()
	}
}

// BC1's shape: primary and second sub cut together, one tick apart in the
// evidence; a fresh sub on a sound link joins at 1.2 s.
func TestL583NotToQuietSub(t *testing.T) {
	for _, on := range []bool{false, true} {
		x := l583Start(t, on, false, map[int]time.Duration{0: 50 * time.Millisecond, 1: 210 * time.Millisecond})
		x.run(time.Now(), 6*time.Second, func(at time.Duration) {
			if at == 1200*time.Millisecond {
				x.join(2)
			}
		})
		t.Logf("on=%v: primaries %v at %v", on, x.log, x.when)
		if len(x.log) == 0 || x.log[len(x.log)-1] != 2 {
			t.Fatalf("on=%v: never reached the live sub", on)
		}
		last := x.when[len(x.when)-1]
		if !on && (len(x.log) != 2 || last < 3*time.Second) {
			t.Fatalf("key off: the defect is not shown (%v at %v)", x.log, x.when)
		}
		if on && (len(x.log) != 1 || last > 1400*time.Millisecond) {
			t.Fatalf("key on: %v at %v, want only sub 2 within 1.4 s", x.log, x.when)
		}
	}
}

// The target was sound at the switch and is cut right after: the next switch
// does not wait for darkcallGap.
func TestL583EarlySecondSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		x := l583Start(t, on, false, map[int]time.Duration{0: 50 * time.Millisecond, 1: 700 * time.Millisecond})
		x.run(time.Now(), 6*time.Second, func(at time.Duration) {
			if at == 1200*time.Millisecond {
				x.join(2)
			}
		})
		t.Logf("on=%v: primaries %v at %v", on, x.log, x.when)
		if len(x.log) != 2 || x.log[0] != 1 || x.log[1] != 2 {
			t.Fatalf("on=%v: primaries %v", on, x.log)
		}
		if late := x.when[1] > 1600*time.Millisecond; late == on {
			t.Fatalf("on=%v: second switch at %v", on, x.when[1])
		}
	}
}

// Links that die and come back in turn: at most l583Max switches ride inside
// one darkcallGap; healthy links: none.
func TestL583NoFlap(t *testing.T) {
	x := l583Start(t, true, false, map[int]time.Duration{})
	x.join(2)
	x.run(time.Now(), 12*time.Second, func(at time.Duration) { // the primary is always the one cut
		p := x.m.primary.Load().idx
		if _, ok := x.cut[p]; !ok {
			clear(x.cut)
			x.cut[p] = at
		}
	})
	t.Logf("primaries %v at %v", x.log, x.when)
	for i := range x.when {
		n := 0
		for _, w := range x.when[i:] {
			if w-x.when[i] < 3*time.Second {
				n++
			}
		}
		if n > 1+l583Max {
			t.Fatalf("%d switches within 3 s of %v: %v", n, x.when[i], x.when)
		}
	}
	h := l583Start(t, true, false, map[int]time.Duration{})
	h.join(2)
	h.run(time.Now(), 5*time.Second, nil)
	if len(h.log) != 0 {
		t.Fatalf("a healthy call switched: %v", h.log)
	}
}

// Iran's silent-receive scan finds no candidate in the visit that then
// switches: the switch's XS still goes out.
func TestL583ScanKeepsSwitchXS(t *testing.T) {
	setXS261(t, true, true)
	for _, on := range []bool{false, true} {
		x := l583Start(t, on, true, map[int]time.Duration{})
		m, now := x.m, time.Now()
		m.mu.Lock()
		m.dc.rxAt = now.Add(-xsRxAfter - 100*time.Millisecond)
		m.xsRxSilentLocked(m.subs, now, int64(time.Hour)) // no looks yet: no candidate
		sent := m.xsSendLocked(m.subs[1], now, false)
		m.mu.Unlock()
		if sent != on {
			t.Fatalf("on=%v: the switch's XS sent=%v", on, sent)
		}
	}
}
