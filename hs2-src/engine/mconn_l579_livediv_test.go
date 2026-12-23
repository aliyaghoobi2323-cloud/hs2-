package engine

import "testing"

func withL579(t *testing.T, on bool) {
	t.Helper()
	old := l579On.Load()
	l579On.Store(on)
	t.Cleanup(func() { l579On.Store(old) })
}

// l579Pool: Iran IPs a and b; heard: the links that read just now, the others
// 5 s ago with a write pending.
func l579Pool(heard ...int) (*LinkManager, []*mcLink) {
	m, ls := pathLinks("a>x", "a>y", "b>x", "b>y")
	now := ctrlNow()
	for i, ml := range m.links {
		if ml.mtr == nil {
			ml.mtr = &linkMeter{}
		}
		ml.mtr.lastRd.Store(now - 5e9)
		ml.mtr.pendSince.Store(now - 4e9)
		ml.mtr.lastWr.Store(now)
		for _, h := range heard {
			if h == i {
				ml.mtr.lastRd.Store(now)
			}
		}
	}
	return m, ls
}

// The connection's sub is on a>x and every link of b is dark: the open that
// asks for a heard link gets a>y, not a dark link of b.
func TestL579HeardLinkOnOwnIP(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, false)
	withL517(t, true)
	for _, stuck := range []bool{false, true} {
		pick := func(on bool, live bool, heard ...int) int {
			withL579(t, on)
			m, ls := l579Pool(heard...)
			av := l517Avoid(Link(ls[0]))
			if live {
				av = l480WithLiveAlways(av)
			}
			if stuck { // lb_call_late.go's open
				av = append(av, callStuckMark{path: "a>x"})
			}
			l, rel, ok := m.pickPlaneCall(planeLight, av)
			if !ok {
				return -1
			}
			rel()
			return linkIndex(ls, l)
		}
		for i := 0; i < 10; i++ {
			if got := pick(true, true, 0, 1); got != 1 {
				t.Fatalf("stuck=%v: want the heard a>y (1), got %d", stuck, got)
			}
			if got := pick(false, true, 0, 1); got != 2 && got != 3 {
				t.Fatalf("stuck=%v off: want today's b (2 or 3), got %d", stuck, got)
			}
			if got := pick(true, true, 0, 1, 3); got != 3 { // b>y heard: the other IP stays first
				t.Fatalf("stuck=%v: want the heard b>y (3), got %d", stuck, got)
			}
			if got := pick(true, true); got != 2 && got != 3 { // nothing heard: unchanged
				t.Fatalf("stuck=%v none heard: want b, got %d", stuck, got)
			}
			if got := pick(true, false, 0, 1); got != 2 && got != 3 { // no mark: unchanged
				t.Fatalf("stuck=%v no mark: want b, got %d", stuck, got)
			}
		}
	}
}
