package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// An idle lite conn, single on link 0 (the duplication cap refuses lite's
// upgrade), whose link goes silent: with HS2_L511_IDLEMOVE a replacement sub
// is opened on another link and made primary, and the conn lives on when
// link 0 dies; without it nothing is opened and the conn ends with link 0.
func TestL511IdleMove(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			old := l511On.Load()
			l511On.Store(on)
			t.Cleanup(func() { l511On.Store(old) })
			o1, o2, o3 := mconnSubResend.Load(), stripeResend.Load(), keepStallOn.Load()
			t.Cleanup(func() { mconnSubResend.Store(o1); stripeResend.Store(o2); keepStallOn.Store(o3) })
			mconnSubResend.Store(true) // prod (envdef): the sub resend (KEEP) covers a dead sub's bytes
			stripeResend.Store(true)
			keepStallOn.Store(true)
			o0, d0 := l511Stat.opens.Load(), l511Stat.done.Load()
			n, iran, exit := newLitePair(t)
			stop := make(chan struct{})
			defer close(stop)
			go func() { // a busy process: lite's duplication cap refuses the upgrade (prod)
				for {
					liteBud.add(time.Now().Unix(), 1_000_000, 100_000)
					select {
					case <-stop:
						return
					case <-time.After(100 * time.Millisecond):
					}
				}
			}()
			hello := randBytes(100, 511)
			both(t, func() error { return xfer(iran, hello, 100, 0) }, func() error { return readN(exit, hello) })
			both(t, func() error { return xfer(exit, hello, 100, 0) }, func() error { return readN(iran, hello) })
			l0 := n.link(0)
			var dark atomic.Bool
			h := func(s *msub, _ int64) bool { return dark.Load() && any(s.rw) == any(l0.iran) }
			l511SilentHook.Store(&h)
			t.Cleanup(func() { l511SilentHook.Store(nil) })
			time.Sleep(1500 * time.Millisecond)
			if c := n.count(planeLight); c != 1 {
				t.Fatalf("before the silence: %d light opens, want 1 (the cap should hold lite's upgrade)", c)
			}
			dark.Store(true)
			if on {
				mWaitFor(t, "a replacement sub", 3*time.Second, func() bool { return n.count(planeLight) == 2 && liveSubs(exit) == 2 })
				mWaitFor(t, "the fresh sub as primary", time.Second, func() bool {
					p := iran.primary.Load()
					return p != nil && any(p.rw) == any(n.link(1).iran)
				})
				if l := n.link(1); len(l.avoid) == 0 || l.avoid[0] != 0 {
					t.Fatalf("replacement avoid %v, want link 0 first", l.avoid)
				}
			} else {
				time.Sleep(2500 * time.Millisecond)
				if c := n.count(planeLight); c != 1 {
					t.Fatalf("off: %d light opens, want 1", c)
				}
			}
			l0.iran.Close() // the link dies (both ends see it)
			l0.exit.Close()
			msg := randBytes(200, 512)
			if on {
				both(t, func() error { return xfer(iran, msg, 200, 0) }, func() error { return readNTimeout(exit, msg, 3*time.Second) })
				both(t, func() error { return xfer(exit, msg, 200, 0) }, func() error { return readNTimeout(iran, msg, 3*time.Second) })
				if o, d := l511Stat.opens.Load()-o0, l511Stat.done.Load()-d0; o < 1 || d < 1 {
					t.Fatalf("stats: opens %d done %d", o, d)
				}
			} else {
				if err := readNTimeout(iran, msg, 3*time.Second); err == nil {
					t.Fatal("off: the conn lived on without a second sub")
				}
			}
			iran.Close()
			exit.Close()
		})
	}
}
