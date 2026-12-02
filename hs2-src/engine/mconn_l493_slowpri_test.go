package engine

import (
	"testing"
	"time"
)

// l493e SLOWPRI: lab k3H/664106. The exit's one-copy primary is slow (its
// link policed ~20 KB/s), not stopped: it dequeues every ~0.8 s, which
// restarts b449's no-dequeue window each time, so b449 never moves it (off:
// 3 MiB do not arrive in 8 s, no move). On: the dequeue rate over 2 s is
// under the threshold with a fresh sub on another link: the primary moves
// and every byte arrives, in order, exactly once.
func TestL493SlowPriMoves(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{true: "on", false: "off"}[on], func(t *testing.T) {
			setB449(t, true)
			b449StuckFor = 1500 * time.Millisecond // production's window (a dequeue every ~0.8 s restarts it)
			b449HardFor = time.Minute
			setB449Keep(t)
			setCloseHS(t, true)
			old := l493SlowPri
			l493SlowPri = on
			t.Cleanup(func() { l493SlowPri = old })
			m0, s0 := b449Stat.moves.Load(), l493SlowStat.moves.Load()
			_, iran, exit := newLitePair(t)
			hello := randBytes(300, 91)
			both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
			mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			b449DupOff(exit)
			stop := make(chan struct{})
			defer close(stop)
			go func() { // Iran's request/ack trickle: the exit's second sub reads (fresh)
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
			exit.mu.Lock()
			p := exit.primary.Load()
			exit.mu.Unlock()
			p.rw.(*tSub).rate.Store(20 << 10) // policed, not stopped
			data, trailer := randBytes(3<<20, 92), randBytes(5000, 93)
			go func() {
				if xfer(exit, data, 32<<10, 0) == nil {
					xfer(exit, trailer, 5000, 0)
				}
			}()
			err := b449Read(iran, data, trailer, 8*time.Second)
			moved, slow := b449Stat.moves.Load()-m0, l493SlowStat.moves.Load()-s0
			p.rw.(*tSub).rate.Store(0)
			iran.Close()
			exit.Close()
			if on && (err != nil || slow == 0) {
				t.Fatalf("on: err=%v moves %d slowpri %d, want the slow primary moved and every byte delivered", err, moved, slow)
			}
			if !on && (err == nil || moved != 0) {
				t.Fatalf("off: err=%v moves %d: the test does not reproduce a slow primary b449 never moves", err, moved)
			}
			t.Logf("on=%v err=%v moves %d slowpri %d", on, err, moved, slow)
		})
	}
}

// l493f: lab m7S/331562. The primary crawls at ~150 KB/s (over the 32 KB/s
// rule) with the writer blocked; Iran's dark open adds a sub on another link
// during the stall. nojoin: no sub joined since the watch began: no move,
// 3 MiB do not arrive in 8 s. join: the second sub "joins" (l485Join) after
// the watch began: the primary moves there and every byte arrives.
func TestL493SlowPriJoined(t *testing.T) {
	for _, join := range []bool{false, true} {
		t.Run(map[bool]string{true: "join", false: "nojoin"}[join], func(t *testing.T) {
			setB449(t, true)
			b449StuckFor = 1500 * time.Millisecond
			b449HardFor = time.Minute
			setB449Keep(t)
			setCloseHS(t, true)
			old := l493SlowPri
			l493SlowPri = true
			t.Cleanup(func() { l493SlowPri = old })
			j0 := l493SlowStat.jmoves.Load()
			_, iran, exit := newLitePair(t)
			hello := randBytes(300, 94)
			both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
			mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
			b449DupOff(exit)
			go func() {
				b := make([]byte, 64)
				for {
					if _, err := exit.Read(b); err != nil {
						return
					}
				}
			}()
			exit.mu.Lock()
			p := exit.primary.Load()
			exit.mu.Unlock()
			p.rw.(*tSub).rate.Store(150 << 10) // crawls, over the 32 KB/s rule
			data, trailer := randBytes(3<<20, 95), randBytes(5000, 96)
			go func() {
				if xfer(exit, data, 32<<10, 0) == nil {
					xfer(exit, trailer, 5000, 0)
				}
			}()
			mWaitFor(t, "slow watch", 4*time.Second, func() bool {
				exit.mu.Lock()
				defer exit.mu.Unlock()
				return exit.l493SlowP == p
			})
			time.Sleep(50 * time.Millisecond)
			if join {
				exit.mu.Lock()
				for _, x := range exit.subs {
					if x != p && !x.dead {
						x.l485Join = monoNano(time.Now())
					}
				}
				exit.mu.Unlock()
			}
			err := b449Read(iran, data, trailer, 8*time.Second)
			jm := l493SlowStat.jmoves.Load() - j0
			p.rw.(*tSub).rate.Store(0)
			iran.Close()
			exit.Close()
			if join && (err != nil || jm == 0) {
				t.Fatalf("join: err=%v joined moves %d, want the crawling primary moved to the joined sub", err, jm)
			}
			if !join && (err == nil || jm != 0) {
				t.Fatalf("nojoin: err=%v joined moves %d, want no move (no sub joined in the stall)", err, jm)
			}
			t.Logf("join=%v err=%v joined moves %d", join, err, jm)
		})
	}
}
