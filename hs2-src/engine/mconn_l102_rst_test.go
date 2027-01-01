package engine

import (
	"fmt"
	"testing"
	"time"
)

// die ends a link at once: what was written and not read is gone and each end
// reads a link's error, not a FIN.
func (l *tLink) die() {
	l.iran.cut.Store(true)
	l.exit.cut.Store(true)
	l.iran.Close()
	l.exit.Close()
}

// The first link of a connection ends with an RST in the middle of its
// upgrade, with raw bytes of either side or both lost on it. Key off: the
// connection ends there. Key on: both streams arrive whole, once and in order.
func TestL102UpgradeRST(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, c := range []struct {
			name     string
			down, up bool
			answered bool // the exit's UPGRADE was read before the link died
		}{
			{"exit to Iran", true, false, true},
			{"Iran to exit", false, true, true},
			{"both", true, true, true},
			{"both, no answer yet", true, true, false},
		} {
			t.Run(fmt.Sprintf("on=%v/%s", on, c.name), func(t *testing.T) {
				setDeadlineFix(t, true)
				setL102(t, on, true)
				n, iran, exit := newRescuePair(t)
				a, b := randBytes(3000, 1), randBytes(5000, 2)
				both(t,
					func() error { return xfer(iran, a, 1000, 0) },
					func() error { return readN(exit, a) },
					func() error { return xfer(exit, b, 1000, 0) },
					func() error { return readN(iran, b) },
				)
				l0 := n.link(0)
				req, resp := randBytes(7000, 3), randBytes(9000, 4)
				more, more2 := randBytes(40000, 5), randBytes(30000, 6)
				l0.iran.drop.Store(c.up)
				l0.exit.drop.Store(c.down)
				gotE, gotI := make(chan error, 1), make(chan error, 1)
				go func() { gotE <- readN(exit, append(append([]byte{}, req...), more...)) }()
				go func() { gotI <- readN(iran, append(append([]byte{}, resp...), more2...)) }()
				if _, err := exit.Write(resp); err != nil {
					t.Fatal(err)
				}
				if _, err := iran.Write(req); err != nil {
					t.Fatal(err)
				}
				time.Sleep(20 * time.Millisecond)
				if !c.answered {
					n.hook = func(l *tLink) { l.exit.stall(300 * time.Millisecond) }
				}
				forceUpgrade(iran)
				mWaitFor(t, "UPGRADE taken", 2*time.Second, func() bool {
					exit.mu.Lock()
					defer exit.mu.Unlock()
					return exit.upgraded && (!c.answered || iran.rLimit.Load() >= 0)
				})
				l0.die()
				go xfer(iran, more, 4000, 0)
				go xfer(exit, more2, 4000, 0)
				bad := 0
				for _, ch := range []chan error{gotE, gotI} {
					select {
					case err := <-ch:
						if err != nil {
							bad++
							if on {
								t.Errorf("a stream broke: %v", err)
							}
						}
					case <-time.After(6 * time.Second):
						bad++
						if on {
							t.Error("a stream did not arrive")
						}
					}
				}
				if !on {
					if bad == 0 {
						t.Fatal("nothing broke: not the state the test is about")
					}
					return
				}
				if bad == 0 {
					closeAndWait(t, iran, exit)
				}
			})
		}
	}
}

// No RESCUE can be sent (no other link): the connection ends as before, soon.
func TestL102RSTNoLink(t *testing.T) {
	setDeadlineFix(t, true)
	setL102(t, true, true)
	oh := l597Hold
	l597Hold = time.Second
	defer func() { l597Hold = oh }()
	n, iran, exit := newRescuePair(t)
	l0 := n.link(0)
	l0.exit.drop.Store(true)
	if _, err := exit.Write(randBytes(3000, 1)); err != nil {
		t.Fatal(err)
	}
	forceUpgrade(iran)
	mWaitFor(t, "UPGRADE answered", 2*time.Second, func() bool { return iran.rLimit.Load() >= 0 })
	n.fail.Store(true)
	h0 := l597Holds.Load()
	go iran.Read(make([]byte, 100))
	go exit.Read(make([]byte, 100))
	l0.die()
	if l := n.link(1); l != nil {
		l.die()
	}
	t0 := time.Now()
	for i, m := range []*mConn{iran, exit} {
		select {
		case <-m.GetDieCh():
			t.Logf("%s ended after %v", []string{"iran", "exit"}[i], time.Since(t0).Round(time.Millisecond))
		case <-time.After(40 * time.Second): // the hold of a connection without any sub: 25 s
			m.mu.Lock()
			t.Errorf("%s did not end: phase %d splitHs %v subs %d hs %v rst %v/%v hold %v", []string{"iran", "exit"}[i], m.rscPhase, m.splitHs, len(m.subs), m.handshaking, m.l102RstCh != nil, m.l102RstOver, m.rstHold)
			m.mu.Unlock()
		}
	}
	mWaitFor(t, "the hold given back", 2*time.Second, func() bool { return l597Holds.Load() <= h0 })
}

// The sub the RESCUE is to go on dies while the move waits for the locks: its
// death was over before the RESCUE was queued on it, so nobody saw that the
// answer would never come, and the connection stood for good. It goes on over
// another link, or ends when there is none.
func TestL102MoveSubDies(t *testing.T) {
	for _, other := range []bool{true, false} {
		t.Run(fmt.Sprintf("other=%v", other), func(t *testing.T) {
			setDeadlineFix(t, true)
			setL102(t, true, true)
			n, iran, exit := newRescuePair(t)
			l0 := n.link(0)
			resp := randBytes(9000, 4)
			l0.exit.drop.Store(true)
			if _, err := exit.Write(resp); err != nil {
				t.Fatal(err)
			}
			forceUpgrade(iran)
			mWaitFor(t, "UPGRADE answered", 2*time.Second, func() bool {
				iran.mu.Lock()
				defer iran.mu.Unlock()
				return iran.rLimit.Load() >= 0 && !iran.handshaking
			})
			got := make(chan error, 1)
			go func() { got <- readN(iran, resp) }()
			n.fail.Store(!other)
			iran.wmu.Lock()
			l102Move(iran, map[any]bool{iran.raw1.key: true}, time.Now())
			mWaitFor(t, "the cut", 2*time.Second, iran.rscCut.Load)
			iran.mu.Lock()
			var s2 *msub
			for _, s := range iran.subs {
				if s != iran.raw1 {
					s2 = s
				}
			}
			iran.mu.Unlock()
			n.link(1).iran.cut.Store(true)
			n.link(1).iran.Close()
			mWaitFor(t, "the sub's death", 2*time.Second, func() bool {
				iran.mu.Lock()
				defer iran.mu.Unlock()
				return s2.dead
			})
			iran.wmu.Unlock()
			select {
			case err := <-got:
				if other && err != nil {
					t.Fatalf("the stream broke: %v", err)
				}
				if !other && err == nil {
					t.Fatal("it came without a link")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("it stands")
			}
		})
	}
}
