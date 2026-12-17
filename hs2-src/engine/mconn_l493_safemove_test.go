package engine

import (
	"testing"
	"time"
)

// l493 HS2_L493_SAFEMOVE (mconn_l493_safemove.go): lab l493t's "move ->
// only-copy reset". A download past the sub resend scope (no kept chunks)
// whose exit primary stops for longer than b449HardFor and then resumes (a
// policed link). Off: the hard move ends the primary with its queue's only
// copy and the conn is reset. On: the move is held, the primary resumes and
// every byte arrives, in order, exactly once.
func TestL493SafeMoveNoReset(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "safemove"}[on], func(t *testing.T) {
			err, hard, held := l493SafeMoveRun(t, on)
			if !on {
				if err == nil || hard == 0 {
					t.Fatalf("off: err=%v hard moves=%d, want the hard move's reset (the test does not reproduce it)", err, hard)
				}
				t.Logf("off (the reset): %v, hard moves %d", err, hard)
				return
			}
			if err != nil || hard != 0 || held == 0 {
				t.Fatalf("safemove: err=%v hard moves=%d held=%d, want every byte, no hard move, a held move", err, hard, held)
			}
		})
	}
}

func l493SafeMoveRun(t *testing.T, on bool) (error, uint64, uint64) {
	return l493SafeMoveRunT(t, on, true)
}

// l493SafeMoveRunT: trickle false: Iran writes nothing during the download
// (l554: Iran's own queue on the ended sub is not what the test looks at).
func l493SafeMoveRunT(t *testing.T, on, trickle bool) (error, uint64, uint64) {
	setB449(t, true) // stuck 600 ms, hard 3 s
	oldOn, oldMx, oldSc := l493SafeMove, l493SafeMoveMx, subResendScope
	l493SafeMove, l493SafeMoveMx = on, 20*time.Second
	subResendScope = 1 << 10 // the download is past the scope: no kept chunks (keep=false)
	t.Cleanup(func() { l493SafeMove, l493SafeMoveMx, subResendScope = oldOn, oldMx, oldSc })
	setCloseHS(t, true)
	h0, s0 := b449Stat.hard.Load(), l493SafeStat.held.Load()
	_, iran, exit := newLitePair(t)
	hello := randBytes(300, 71)
	both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
	mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	b449DupOff(exit)
	stop := make(chan struct{})
	defer close(stop)
	go func() { // Iran's request trickle
		for trickle {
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
	ts, ok := p.rw.(*tSub)
	if !ok {
		t.Fatalf("exit primary rw %T", p.rw)
	}
	release := ts.hold() // the primary's stream stops (no error), then resumes
	t.Cleanup(release)
	data, trailer := randBytes(2<<20, 72), randBytes(5000, 73)
	go func() {
		if xfer(exit, data, 32<<10, 0) == nil {
			xfer(exit, trailer, 5000, 0)
		}
	}()
	res := make(chan error, 1)
	go func() { res <- b449Read(iran, data, trailer, 15*time.Second) }()
	time.Sleep(4500 * time.Millisecond) // past b449HardFor (3 s)
	release()
	err := <-res
	iran.mu.Lock()
	ie := iran.err
	iran.mu.Unlock()
	exit.mu.Lock()
	ee := exit.err
	exit.mu.Unlock()
	t.Logf("read err %v; iran end %v; exit end %v", err, ie, ee)
	iran.Close()
	exit.Close()
	return err, b449Stat.hard.Load() - h0, l493SafeStat.held.Load() - s0
}
