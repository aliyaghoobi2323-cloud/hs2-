package engine

import (
	"testing"
	"time"
)

func setL493(t *testing.T, on bool) {
	old := l493On.Load()
	l493On.Store(on)
	t.Cleanup(func() { l493On.Store(old) })
}

// The exit's only sub stops writing on a link that still reads (not dark:
// the dark open stays out). With l493 Iran opens a sub after a second of
// silence following full records and the exit's b449 moves its primary
// there; without it nothing opens and the bytes wait.
func TestL493RxStallOpens(t *testing.T) {
	for _, on := range []bool{true, false} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setB449(t, true)
			setB449Keep(t)
			setCloseHS(t, true)
			setL493(t, on)
			h := func(s *msub, _ int64) bool { return false } // never dark
			cs226SilentHook.Store(&h)
			t.Cleanup(func() { cs226SilentHook.Store(nil) })
			o0, m0, d0 := l493Stat.opens.Load(), b449Stat.moves.Load(), b449Stat.darkOpens.Load()
			n, iran, exit := newLitePair(t)
			lightOnly(iran)
			lightOnly(exit)
			b449DupOff(exit)
			hello := randBytes(300, 191)
			both(t, func() error { return xfer(exit, hello, 300, 0) }, func() error { return readN(iran, hello) })
			l0 := n.link(0)
			stop := make(chan struct{})
			defer close(stop)
			go func() { // Iran's request trickle: a new sub reads at once (fresh)
				for {
					select {
					case <-stop:
						return
					case <-time.After(100 * time.Millisecond):
					}
					if _, err := iran.Write([]byte("ping")); err != nil {
						return
					}
				}
			}()
			go func() {
				b := make([]byte, 64)
				for {
					if _, err := exit.Read(b); err != nil {
						return
					}
				}
			}()
			go func() { // a busy process: lite's duplication cap refuses the upgrade
				for {
					liteBud.add(time.Now().Unix(), 1_000_000, 100_000)
					select {
					case <-stop:
						return
					case <-time.After(200 * time.Millisecond):
					}
				}
			}()
			data, trailer := randBytes(3<<20, 192), randBytes(5000, 193)
			go func() {
				// l493d: pieces of whole chunks (32 KiB left a short record at
				// every write's end, so a hold after one read as a response's
				// end: no open, the timeout flake) and paced, so the hold at
				// 30 ms lands mid-transfer (unpaced, 3 MiB passed in ~40 ms
				// without -race: the err=nil flake)
				if xfer(exit, data, 2*mChunkMax, 2*time.Millisecond) == nil {
					xfer(exit, trailer, 5000, 0)
				}
			}()
			time.Sleep(30 * time.Millisecond) // some full records arrive first
			release := l0.exit.hold()         // the exit's only sub stops: writes block, no error
			t.Cleanup(release)
			t0 := time.Now()
			err := b449Read(iran, data, trailer, 5*time.Second)
			took := time.Since(t0)
			opens, moves, dark := l493Stat.opens.Load()-o0, b449Stat.moves.Load()-m0, b449Stat.darkOpens.Load()-d0
			if dark != 0 {
				t.Fatalf("dark opens %d: the link is not dark", dark)
			}
			if on {
				if err != nil || opens == 0 || moves == 0 {
					t.Fatalf("on: err=%v l493 opens %d moves %d links %d", err, opens, moves, n.count(planeLight))
				}
				t.Logf("on: all bytes in %v (opens %d, moves %d)", took.Round(time.Millisecond), opens, moves)
			} else {
				if err == nil || opens != 0 {
					t.Fatalf("off: err=%v opens %d: the test does not reproduce the wait", err, opens)
				}
				t.Logf("off (the wait): %v", err)
			}
			release()
			iran.Close()
			exit.Close()
		})
	}
}

// A response that ends with a short record and then pauses opens nothing.
func TestL493PauseAfterShortNoOpen(t *testing.T) {
	setB449(t, true)
	setL493(t, true)
	h := func(s *msub, _ int64) bool { return false }
	cs226SilentHook.Store(&h)
	t.Cleanup(func() { cs226SilentHook.Store(nil) })
	o0 := l493Stat.opens.Load()
	_, iran, exit := newLitePair(t)
	lightOnly(iran)
	lightOnly(exit)
	body := randBytes(40000, 194) // 2 full records and a short one
	both(t, func() error { return xfer(exit, body, 40000, 0) }, func() error { return readN(iran, body) })
	time.Sleep(2500 * time.Millisecond)
	if d := l493Stat.opens.Load() - o0; d != 0 {
		t.Fatalf("a response ending with a short record opened %d subs", d)
	}
	iran.Close()
	exit.Close()
}

// l493d HS2_L493_JOINFRESH: the exit's b449 target is a sub on another link
// that joined within l493JoinFreshFor even though it has read nothing since
// (pattern B: stale 1 s after its join, so subResendTargetLocked skips it);
// not one joined longer ago, not a dark one, and nothing with the key off.
func TestL493JoinFreshTarget(t *testing.T) {
	oldOn, oldFor := l493JoinFresh, l493JoinFreshFor
	t.Cleanup(func() { l493JoinFresh, l493JoinFreshFor = oldOn, oldFor })
	l493JoinFreshFor = 10 * time.Second
	_, iran, exit := newLitePair(t)
	defer iran.Close()
	defer exit.Close()
	hello := randBytes(300, 81)
	both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
	mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	exit.mu.Lock()
	defer exit.mu.Unlock()
	p := exit.primary.Load()
	var x *msub
	for _, s := range exit.subs {
		if s != p && !s.dead {
			x = s
		}
	}
	if p == nil || x == nil {
		t.Fatalf("primary %v other %v", p, x)
	}
	now := time.Now()
	oldJoin, oldRecv := x.l485Join, x.lastRecv.Load()
	defer func() { x.l485Join = oldJoin; x.lastRecv.Store(oldRecv) }()
	x.l485Join = monoNano(now.Add(-4 * time.Second)) // joined 4 s ago, read nothing since
	x.lastRecv.Store(x.l485Join)
	l493JoinFresh = false
	if got := exit.l493JoinFreshTargetLocked(p, now); got != nil {
		t.Fatalf("off: target %d", got.idx)
	}
	l493JoinFresh = true
	if got := exit.l493JoinFreshTargetLocked(p, now); got != x {
		t.Fatalf("on: target %v, want sub %d", got, x.idx)
	}
	x.dc.isDark = true
	if got := exit.l493JoinFreshTargetLocked(p, now); got != nil {
		t.Fatalf("dark sub taken: %d", got.idx)
	}
	x.dc.isDark = false
	x.l485Join = monoNano(now.Add(-11 * time.Second))
	if got := exit.l493JoinFreshTargetLocked(p, now); got != nil {
		t.Fatalf("sub joined 11 s ago taken: %d", got.idx)
	}
}

// l493d HS2_L493_DUPHOLD: the chain lab j showed. The exit's one-copy
// primary stops (writes block) with its queue full, b449 arms; the stall
// stretches the dup window past 2*mHeavyWindow, so the next window decision
// reads the conn as quiet: off, dup turns back on and b449's next tick
// disarms (the stuck primary is never moved). On, dup stays off and b449
// stays armed.
func TestL493DupHoldStall(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setB449(t, true)
			setL546(t, false)          // l546 HS2_L546_DUPRATE holds the same window by itself: test l493d alone
			b449StuckFor = time.Minute // b449 arms but does not move here: the window decision is what is tested
			old := l493DupHold
			l493DupHold = on
			t.Cleanup(func() { l493DupHold = old })
			n, iran, exit := newLitePair(t)
			defer iran.Close()
			defer exit.Close()
			lightOnly(iran)
			lightOnly(exit)
			b449DupOff(exit)
			hello := randBytes(300, 201)
			both(t, func() error { return xfer(exit, hello, 300, 0) }, func() error { return readN(iran, hello) })
			release := n.link(0).exit.hold() // the exit's only sub stops: writes block, no error
			t.Cleanup(release)
			go xfer(exit, randBytes(2<<20, 202), 32<<10, 0)
			mWaitFor(t, "b449 armed", 3*time.Second, func() bool {
				exit.mu.Lock()
				defer exit.mu.Unlock()
				p := exit.primary.Load()
				return exit.b449Arm && p != nil && p.queueLocked() > 0
			})
			exit.mu.Lock()
			exit.dupOff = true
			exit.dupStart, exit.dupBytes = time.Now().Add(-3*mHeavyWindow), 64<<10 // a window the stall stretched
			exit.noteWriteLocked(100)
			off := exit.dupOff
			exit.b449TickLocked(time.Now())
			armed := exit.b449Arm
			exit.mu.Unlock()
			if on && (!off || !armed) {
				t.Fatalf("on: dupOff=%v b449 armed=%v, want dup kept off and b449 armed", off, armed)
			}
			if !on && (off || armed) {
				t.Fatalf("off: dupOff=%v b449 armed=%v: the test does not reproduce dup back on -> b449 skipped", off, armed)
			}
			release()
		})
	}
}
