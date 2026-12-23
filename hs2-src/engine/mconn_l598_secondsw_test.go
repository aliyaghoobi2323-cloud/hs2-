package engine

import (
	"net"
	"testing"
	"time"
)

func l598Start(t *testing.T, on, iran bool, cut map[int]time.Duration) *l583Sim {
	t.Helper()
	x := l583Start(t, false, iran, cut)
	old := l598On.Load()
	l598On.Store(on)
	t.Cleanup(func() { l598On.Store(old) })
	return x
}

func l598Join(x *l583Sim, idx int, when time.Duration) func(time.Duration) {
	return func(at time.Duration) {
		if at == when {
			x.join(idx)
		}
	}
}

// The gate's XB11 shape: primary and second sub cut together, a fresh sound
// sub joins 1.2 s in; no RTO evidence anywhere (backoff 0).
func TestL598SecondSwitchNoGap(t *testing.T) {
	for _, iran := range []bool{false, true} {
		for _, on := range []bool{false, true} {
			x := l598Start(t, on, iran, map[int]time.Duration{0: 50 * time.Millisecond, 1: 210 * time.Millisecond})
			n0 := l598Stat.sw.Load()
			x.run(time.Now(), 8*time.Second, l598Join(x, 2, 1200*time.Millisecond))
			t.Logf("iran=%v on=%v: primaries %v at %v", iran, on, x.log, x.when)
			if len(x.log) != 2 || x.log[0] != 1 || x.log[1] != 2 {
				t.Fatalf("iran=%v on=%v: primaries %v, want [1 2]", iran, on, x.log)
			}
			if gap := x.when[1] - x.when[0]; on && gap > 1200*time.Millisecond || !on && gap < 3*time.Second {
				t.Fatalf("iran=%v on=%v: second switch %v after the first", iran, on, gap)
			}
			if n := l598Stat.sw.Load() - n0; on && n != 1 || !on && n != 0 {
				t.Fatalf("on=%v: %d early switches counted", on, n)
			}
		}
	}
}

// The target must be dead for a whole l598Dead: a link that lost its acks for
// 800 ms and came back (a loss episode) is not left early, nor is one that
// still reads while its acks stall.
func TestL598LossyTargetStays(t *testing.T) {
	x := l598Start(t, true, false, map[int]time.Duration{0: 50 * time.Millisecond, 1: 700 * time.Millisecond})
	x.back[1] = 1500 * time.Millisecond
	x.run(time.Now(), 4*time.Second, l598Join(x, 2, 600*time.Millisecond))
	t.Logf("primaries %v at %v", x.log, x.when)
	for i, p := range x.log {
		if i > 0 && x.when[i]-x.when[0] < 3*time.Second {
			t.Fatalf("left a live target early: sub %d at %v", p, x.when[i])
		}
	}

	y := l598Start(t, true, false, map[int]time.Duration{0: 50 * time.Millisecond})
	tcs := map[*msub]*net.TCPConn{}
	darkcallReadSet(func(s *msub) (*net.TCPConn, string, int64, uint64, uint32, uint8, uint32, bool) {
		if tcs[s] == nil {
			tcs[s] = &net.TCPConn{}
		}
		rd, ack := y.at-10*time.Millisecond, y.at-10*time.Millisecond
		if s.idx == 0 && y.at > 50*time.Millisecond {
			rd, ack = 50*time.Millisecond, 50*time.Millisecond
		}
		if s.idx == 1 && y.at > 700*time.Millisecond {
			ack = 700 * time.Millisecond // acks stall, the link still reads
		}
		return tcs[s], "2>" + string(rune('a'+s.idx)), int64(time.Hour + rd), uint64(time.Hour + ack), 100, 0, 0, true
	})
	y.run(time.Now(), 3*time.Second, l598Join(y, 2, 600*time.Millisecond))
	t.Logf("still reading: primaries %v at %v", y.log, y.when)
	if len(y.log) != 1 {
		t.Fatalf("a target that still reads was left early: %v at %v", y.log, y.when)
	}
}

// No sound sub: the call stays, and the bypass is not used up: the sub that
// joins later is taken at once.
func TestL598WaitsForSoundSub(t *testing.T) {
	x := l598Start(t, true, false, map[int]time.Duration{0: 50 * time.Millisecond, 1: 210 * time.Millisecond})
	x.run(time.Now(), 5*time.Second, l598Join(x, 2, 2400*time.Millisecond))
	t.Logf("primaries %v at %v", x.log, x.when)
	if len(x.log) != 2 || x.log[1] != 2 || x.when[1] > 2600*time.Millisecond {
		t.Fatalf("primaries %v at %v, want sub 2 by 2.6 s", x.log, x.when)
	}
}

// The primary is always the link that dies: at most l598Max early switches in
// any l598Win; healthy links: no switch.
func TestL598NoFlap(t *testing.T) {
	x := l598Start(t, true, false, map[int]time.Duration{})
	x.join(2)
	x.run(time.Now(), 60*time.Second, func(at time.Duration) {
		p := x.m.primary.Load().idx
		if _, ok := x.cut[p]; !ok {
			clear(x.cut)
			x.cut[p] = at
		}
	})
	t.Logf("%d switches: %v", len(x.when), x.when)
	early := []time.Duration{}
	for i := 1; i < len(x.when); i++ {
		if x.when[i]-x.when[i-1] < 3*time.Second {
			early = append(early, x.when[i])
		}
	}
	if len(early) == 0 {
		t.Fatal("no early switch: the test shows nothing")
	}
	for i := l598Max; i < len(early); i++ {
		if early[i]-early[i-l598Max] < l598Win {
			t.Fatalf("more than %d early switches in %v: %v", l598Max, l598Win, early)
		}
	}
	h := l598Start(t, true, false, map[int]time.Duration{})
	h.join(2)
	h.run(time.Now(), 10*time.Second, nil)
	if len(h.log) != 0 {
		t.Fatalf("a healthy call switched: %v", h.log)
	}
}
