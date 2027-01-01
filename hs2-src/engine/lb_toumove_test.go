package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// touMoveSetup: iran's first sub is on a plain link that has had the mark long
// enough, every later one on a link in the carrier; lite's own upgrade is refused.
func touMoveSetup(t *testing.T, on bool) (n *tNet, iran, exit *mConn, plain *linkMeter, to *atomic.Bool) {
	t.Helper()
	old, oh := touMoveOn, mconnCloseHS.Load()
	touMoveOn = on
	mconnCloseHS.Store(true)
	touLastStat.links.Add(1)
	stop := make(chan struct{})
	t.Cleanup(func() {
		close(stop)
		touMoveOn = old
		mconnCloseHS.Store(oh)
		touMoveHook.Store(nil)
		touLastStat.links.Add(-1)
	})
	n, iran, exit = newLitePair(t)
	go func() {
		for {
			liteBud.add(time.Now().Unix(), 1_000_000, 100_000)
			select {
			case <-stop:
				return
			case <-time.After(100 * time.Millisecond):
			}
		}
	}()
	plain, to = &linkMeter{}, new(atomic.Bool)
	udp := &linkMeter{udp: true}
	h := func(s *msub) (*linkMeter, bool) {
		if s.idx == 0 {
			return plain, to.Load()
		}
		return udp, to.Load()
	}
	to.Store(true)
	touMoveHook.Store(&h)
	plain.touLastAt.Store(ctrlNow() - int64(time.Minute))
	plain.touLossy.Store(true)
	return
}

func touMoveTalk(t *testing.T, iran, exit *mConn, seed uint64, d time.Duration) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		seed++
		a, b := randBytes(200, seed), randBytes(300, seed+1000)
		both(t, func() error { return xfer(iran, a, 200, 0) }, func() error { return readNTimeout(exit, a, 3*time.Second) })
		both(t, func() error { return xfer(exit, b, 300, 0) }, func() error { return readNTimeout(iran, b, 3*time.Second) })
	}
}

// A light connection on a marked plain link gets a sub in the carrier, which
// leads; the plain one, its last outside the carrier, stays as the second copy.
// When the carrier's link dies the connection goes on at once.
func TestTouMove(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			n, iran, exit, plain, _ := touMoveSetup(t, on)
			d0, k0 := touMoveStat.dropped.Load(), touMoveStat.kept.Load()
			touMoveTalk(t, iran, exit, 1, 1500*time.Millisecond)
			if c := n.count(planeLight); c != 1 {
				t.Fatalf("not marked: %d opens, want 1", c)
			}
			plain.touLast.Store(true)
			touMoveTalk(t, iran, exit, 100, 4*time.Second)
			c, live := n.count(planeLight), liveSubs(iran)
			if !on {
				if c != 1 {
					t.Fatalf("off: %d opens, want 1", c)
				}
				return
			}
			if c != 2 || live != 2 || liveSubs(exit) != 2 {
				t.Fatalf("on: %d opens, %d subs live here, %d there; want 2, 2, 2", c, live, liveSubs(exit))
			}
			if p := iran.primary.Load(); p == nil || p.idx != 1 {
				t.Fatalf("primary %+v, want sub 1", p)
			}
			if d, k := touMoveStat.dropped.Load()-d0, touMoveStat.kept.Load()-k0; d != 0 || k != 1 {
				t.Fatalf("%d given up, %d kept; want 0, 1", d, k)
			}
			touMoveTalk(t, iran, exit, 300, 3*time.Second)
			if c := n.count(planeLight); c != 2 {
				t.Fatalf("it went on opening: %d", c)
			}
			l := n.link(1) // UDP dies: nothing gets through, no error
			l.iran.drop.Store(true)
			l.exit.drop.Store(true)
			t0 := time.Now()
			touMoveTalk(t, iran, exit, 500, 500*time.Millisecond)
			if d := time.Since(t0); d > time.Second {
				t.Fatalf("the carrier's death was felt: %v", d)
			}
		})
	}
}

// With another sub outside the carrier the plain lossy one is given up.
func TestTouMoveGivesUp(t *testing.T) {
	n, iran, exit, plain, _ := touMoveSetup(t, true)
	h := func(s *msub) (*linkMeter, bool) {
		if s.idx == 0 {
			return plain, true
		}
		return &linkMeter{}, true // a clean plain link of another path
	}
	touMoveHook.Store(&h)
	d0 := touMoveStat.dropped.Load()
	plain.touLast.Store(true)
	touMoveTalk(t, iran, exit, 1, 4*time.Second)
	if c, d := n.count(planeLight), touMoveStat.dropped.Load()-d0; c != 2 || d != 1 || liveSubs(iran) != 1 || liveSubs(exit) != 1 {
		t.Fatalf("%d opens, %d given up, %d subs here, %d there; want 2, 1, 1, 1", c, d, liveSubs(iran), liveSubs(exit))
	}
}

// The mark must be touMoveSettle old, and there must be links to go to.
func TestTouMoveWaits(t *testing.T) {
	n, iran, exit, plain, to := touMoveSetup(t, true)
	plain.touLast.Store(true)
	to.Store(false)
	touMoveTalk(t, iran, exit, 1, 2500*time.Millisecond)
	if c := n.count(planeLight); c != 1 {
		t.Fatalf("nowhere to go: %d opens, want 1", c)
	}
	plain.touLastAt.Store(ctrlNow())
	to.Store(true)
	touMoveTalk(t, iran, exit, 100, 1500*time.Millisecond)
	if c := n.count(planeLight); c != 1 {
		t.Fatalf("mark just set: %d opens, want 1", c)
	}
	touMoveTalk(t, iran, exit, 200, 4*time.Second)
	if c := n.count(planeLight); c != 2 {
		t.Fatalf("settled: %d opens, want 2", c)
	}
}

func TestTouMoveReadyOf(t *testing.T) {
	l := func(marked, usable bool) touLastLink {
		m := &linkMeter{}
		m.touLast.Store(marked)
		return touLastLink{mtr: m, path: "a>b", usable: usable}
	}
	for i, c := range []struct {
		ls   []touLastLink
		want bool
	}{
		{nil, false},
		{[]touLastLink{l(true, true)}, false},
		{[]touLastLink{l(true, true), l(false, true)}, true},
		{[]touLastLink{l(true, true), l(true, true), l(false, true)}, false},
		{[]touLastLink{l(true, true), l(false, false)}, false},
	} {
		if got := touMoveReadyOf(c.ls); got != c.want {
			t.Errorf("%d: %v", i, got)
		}
	}
}

func TestTouMoveRate(t *testing.T) {
	now := time.Now()
	touMoveStat.sec.Store(0)
	n := int64(0)
	for i := 0; i < 1000; i++ {
		if touMoveAllow(now) {
			n++
		}
	}
	if n != touMovePerSec {
		t.Fatalf("%d in a second, want %d", n, touMovePerSec)
	}
	touMoveStat.sec.Store(0)
}

// A connection whose manager sleeps (a rescued raw one) is woken by touMoveKick.
func TestTouMoveKick(t *testing.T) {
	_, _, _, plain, to := touMoveSetup(t, true)
	m := &mConn{iran: true, lite: true, mode: planeLight, kick: make(chan struct{}, 1)}
	m.subs = []*msub{{m: m}} // no manage loop: a kick stays
	woken := func() bool {
		rrConns.Store(m, struct{}{})
		touMoveKick(time.Now(), to.Load())
		rrConns.Delete(m)
		select {
		case <-m.kick:
			return true
		default:
			return false
		}
	}
	if woken() {
		t.Fatal("woken without a mark")
	}
	plain.touLast.Store(true)
	if !woken() {
		t.Fatal("not woken")
	}
	m.touMoveN, m.touMoveAt = touMoveTries, time.Now()
	if woken() {
		t.Fatal("woken with no try left")
	}
	m.touMoveAt = time.Now().Add(-2 * touMoveAgain)
	to.Store(false)
	if woken() {
		t.Fatal("woken with nowhere to go")
	}
	to.Store(true)
	if !woken() {
		t.Fatal("not woken a minute later")
	}
}

// A clean link's users stay.
func TestTouMoveClean(t *testing.T) {
	n, iran, exit, plain, _ := touMoveSetup(t, true)
	plain.touLast.Store(true)
	plain.touLossy.Store(false)
	touMoveTalk(t, iran, exit, 1, 2500*time.Millisecond)
	if c := n.count(planeLight); c != 1 {
		t.Fatalf("clean: %d opens, want 1", c)
	}
}

func TestTouLossNote(t *testing.T) {
	type c struct{ segs, bad uint64 }
	for i, x := range []struct {
		cs   []c
		want bool
	}{
		{[]c{{5000, 900}, {5099, 990}}, false}, // from the mark on, and too few
		{[]c{{5000, 900}, {5050, 910}, {5100, 911}}, true},
		{[]c{{5000, 0}, {5100, 1}, {5200, 2}}, false},
		{[]c{{5000, 0}, {6000, 5}, {6100, 8}}, true}, // the last window counts
		{[]c{{0, 0}, {40, 0}, {60, 30}}, false},
	} {
		m := &linkMeter{}
		for _, y := range x.cs {
			if !m.touLossy.Load() {
				m.touLossNote(y.segs, y.bad)
			}
		}
		if m.touLossy.Load() != x.want {
			t.Errorf("%d: lossy %v", i, !x.want)
		}
	}
}
