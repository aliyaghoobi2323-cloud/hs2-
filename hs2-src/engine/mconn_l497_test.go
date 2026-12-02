package engine

import (
	"testing"
	"time"
)

func withL497(t *testing.T, on bool) {
	t.Helper()
	old := l497On.Load()
	l497On.Store(on)
	t.Cleanup(func() { l497On.Store(old) })
}

// l497Clock pins l497Now to nowc for the test.
func l497Clock(t *testing.T, nowc int64) {
	t.Helper()
	f := func() int64 { return nowc }
	l497NowHook.Store(&f)
	t.Cleanup(func() { l497NowHook.Store(nil) })
}

const l497T0 = int64(100 * time.Second)

func l497SetFresh(l *mcLink) {
	l.mtr.lastRd.Store(l497T0 - int64(100*time.Millisecond))
	l.mtr.lastWr.Store(l497T0 - int64(150*time.Millisecond))
	l.mtr.pendSince.Store(0)
}

// blackholed: wrote for 1.5 s, read nothing for 2 s.
func l497SetStale(l *mcLink) {
	l.mtr.lastRd.Store(l497T0 - int64(2*time.Second))
	l.mtr.pendSince.Store(l497T0 - int64(1500*time.Millisecond))
	l.mtr.lastWr.Store(l497T0 - int64(50*time.Millisecond))
}

func pickCallRescueN(t *testing.T, m *LinkManager, ls []*mcLink, avoid []int, n int) []int {
	t.Helper()
	got := make([]int, len(ls))
	for i := 0; i < n; i++ {
		var av []any
		for _, j := range avoid {
			av = append(av, Link(ls[j]))
		}
		av = append(av, callRescueMark{})
		l, rel, ok := m.pickPlaneCall(planeLight, av)
		if !ok {
			t.Fatal("no link picked")
		}
		got[linkIndex(ls, l)]++
		rel()
	}
	return got
}

// cl6B: both call subs on the blackholed group; today the rescue takes a
// light link that is itself silent (2, 3); FRESHPICK takes the fresh one
// (4) even though it carries a download.
func TestL497FreshPickCallRescue(t *testing.T) {
	withDupPaths(t, false)
	withCs286(t, true)
	l497Clock(t, l497T0)
	for _, on := range []bool{false, true} {
		withL497(t, on)
		m, ls := pathLinks("a>x", "a>x", "b>y", "b>y", "c>z")
		l497SetStale(ls[0])
		l497SetStale(ls[1])
		l497SetStale(ls[2])
		l497SetStale(ls[3])
		l497SetFresh(ls[4])
		m.links[4].heavy = 1
		p0, s0 := l497Stat.picks.Load(), l497Stat.stale.Load()
		got := pickCallRescueN(t, m, ls, []int{0, 1}, 20)
		if !on {
			if got[2]+got[3] != 20 {
				t.Fatalf("off: expected today's light (silent) pick, got %v", got)
			}
			if d := l497Stat.stale.Load() - s0; d != 20 {
				t.Fatalf("off: stale counted %d, want 20", d)
			}
			continue
		}
		if got[4] != 20 {
			t.Fatalf("on: rescue not on the fresh link: %v", got)
		}
		if l497Stat.picks.Load()-p0 != 20 || l497Stat.stale.Load() != s0 {
			t.Fatalf("on: picks %d stale %d", l497Stat.picks.Load()-p0, l497Stat.stale.Load()-s0)
		}
	}
}

// No fresh link at all: today's pick. A fresh first pick that shares the
// avoided sub's path stays when every link apart is silent; today cs286
// moves it onto the silent path.
func TestL497FallbackAndKeep(t *testing.T) {
	withDupPaths(t, false)
	withCs286(t, true)
	withL497(t, true)
	l497Clock(t, l497T0)
	m, ls := pathLinks("a>x", "a>x", "b>y", "b>y")
	for _, l := range ls {
		l497SetStale(l)
	}
	f0 := l497Stat.fall.Load()
	if got := pickCallRescueN(t, m, ls, []int{0}, 10); got[0] != 0 || got[1]+got[2]+got[3] != 10 {
		t.Fatalf("fallback: %v", got)
	}
	if l497Stat.fall.Load()-f0 != 10 {
		t.Fatal("fallback not counted")
	}
	for _, on := range []bool{false, true} {
		withL497(t, on)
		m, ls = pathLinks("a>x", "a>x", "b>y", "b>y")
		l497SetStale(ls[0])
		l497SetFresh(ls[1])
		l497SetStale(ls[2])
		l497SetStale(ls[3])
		got := pickCallRescueN(t, m, ls, []int{0}, 10)
		if on && got[1] != 10 {
			t.Fatalf("on: fresh same-path pick not kept: %v", got)
		}
		if !on && got[1] != 0 {
			t.Fatalf("off: expected cs286 to move off a>x: %v", got)
		}
	}
}

// The freshness rule itself.
func TestL497FreshAt(t *testing.T) {
	ml := &managedLink{mtr: &linkMeter{}}
	now := l497T0
	if l497FreshAt(ml, now) {
		t.Fatal("never read: not fresh")
	}
	ml.mtr.lastRd.Store(now - int64(300*time.Millisecond))
	ml.mtr.lastWr.Store(now - int64(10*time.Millisecond))
	ml.mtr.pendSince.Store(now - int64(10*time.Millisecond))
	if !l497FreshAt(ml, now) {
		t.Fatal("read 300 ms ago: fresh")
	}
	ml.mtr.lastRd.Store(now - int64(2*time.Second))
	ml.mtr.lastWr.Store(now - int64(3*time.Second)) // idle, owes nothing
	if !l497FreshAt(ml, now) {
		t.Fatal("idle link that owes no answer, read 2 s ago: fresh")
	}
	ml.mtr.lastWr.Store(now - int64(10*time.Millisecond))
	ml.mtr.pendSince.Store(now - int64(200*time.Millisecond))
	if !l497FreshAt(ml, now) {
		t.Fatal("written 200 ms ago, unanswered < fresh age: fresh")
	}
	ml.mtr.pendSince.Store(now - int64(500*time.Millisecond))
	if l497FreshAt(ml, now) {
		t.Fatal("unanswered 500 ms: not fresh")
	}
	ml.mtr.lastWr.Store(now - int64(5*time.Second))
	ml.mtr.lastRd.Store(now - int64(4*time.Second))
	if l497FreshAt(ml, now) {
		t.Fatal("read 4 s ago: past the idle age")
	}
}
