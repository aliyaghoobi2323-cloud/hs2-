package engine

import (
	"testing"
	"time"
)

// A half is dead only with bytes out, two timeouts in a row and no ack at all.
func TestSplitHalfStep(t *testing.T) {
	ms := int64(time.Millisecond)
	type look struct {
		at             int64 // ms
		acked          uint64
		unacked        uint32
		backoff        uint8
		lastAck, rttUs int64 // ms, us
		dead           bool
	}
	run := func(name string, ls ...look) {
		t.Helper()
		var s splitHalfSt
		for i, l := range ls {
			since := s.step(tcpStat{bytesAcked: l.acked, unacked: l.unacked, backoff: l.backoff,
				lastAck: time.Duration(l.lastAck) * time.Millisecond, rttUs: uint32(l.rttUs)}, l.at*ms)
			if (since != 0) != l.dead {
				t.Errorf("%s, look %d: dead %v, want %v", name, i, since != 0, l.dead)
			}
		}
	}
	run("frozen", look{10000, 5, 3, 0, 10, 76000, false}, look{10600, 5, 3, 1, 610, 76000, false},
		look{11100, 5, 3, 2, 1110, 76000, true})
	run("loses packets: duplicate acks come", look{10000, 5, 30, 0, 10, 76000, false}, look{11500, 5, 30, 3, 40, 76000, false})
	run("one timeout", look{10000, 5, 3, 0, 10, 76000, false}, look{11500, 5, 3, 1, 1510, 76000, false})
	run("slow but moving", look{10000, 5, 300, 2, 900, 76000, false}, look{11000, 6, 300, 2, 1900, 76000, false}, look{11900, 7, 300, 2, 2800, 76000, false})
	run("idle for long, then a write", look{10000, 5, 0, 0, 60000, 76000, false}, look{10100, 5, 1, 0, 60100, 76000, false}, look{10900, 5, 1, 2, 60900, 76000, false})
	run("closed window: nothing out", look{10000, 5, 0, 4, 60000, 76000, false})
	run("far away", look{10000, 5, 3, 0, 10, 400000, false}, look{11400, 5, 3, 2, 1410, 400000, false}, look{11900, 5, 3, 2, 1910, 400000, true})
}

// The exit's half of the first link dies with an answer in flight, and the
// upgrade starts on it. RESCUE in the upgrade brings the answer and what came
// after, once and in order; so it does when the exit had not answered UPGRADE
// yet, because its raw writer stood on the link.
func TestSplitHsRescue(t *testing.T) {
	for _, stuck := range []bool{false, true} {
		name := "answered"
		if stuck {
			name = "writer stuck"
		}
		t.Run(name, func(t *testing.T) {
			setDeadlineFix(t, true)
			n, iran, exit := newRescuePair(t)
			for _, m := range []*mConn{iran, exit} {
				m.mu.Lock()
				m.raw1.dcMtr, m.raw1.dcSet = &linkMeter{split: true}, true
				m.mu.Unlock()
			}
			a, b := randBytes(3000, 1), randBytes(5000, 2)
			both(t,
				func() error { return xfer(iran, a, 1000, 0) },
				func() error { return readN(exit, a) },
				func() error { return xfer(exit, b, 1000, 0) },
				func() error { return readN(iran, b) },
			)
			l0 := n.link(0)
			resp, req := randBytes(9000, 4), randBytes(7000, 3)
			l0.iran.drop.Store(true) // Iran's last bytes are lost too
			wrote := make(chan error, 1)
			if !stuck { // else nobody reads the pipe: Write stands until its deadline
				l0.exit.drop.Store(true)
			}
			go func() { _, err := exit.Write(resp); wrote <- err }()
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if !stuck {
				if err := <-wrote; err != nil {
					t.Fatal(err)
				}
				wrote <- nil
			}
			time.Sleep(20 * time.Millisecond)
			forceUpgrade(iran)
			mWaitFor(t, "UPGRADE taken", 2*time.Second, func() bool {
				exit.mu.Lock()
				defer exit.mu.Unlock()
				return exit.upgraded && (stuck || iran.rLimit.Load() >= 0)
			})
			if !iran.rawR.Load() || stuck != exit.rawW.Load() {
				t.Fatal("not the state the test is about")
			}
			st := splitHalfStat.served.Load()
			splitHsRescues(map[any]bool{iran.raw1.key: true})
			more, more2 := randBytes(40000, 5), randBytes(30000, 6)
			both(t,
				func() error { return readN(exit, append(append([]byte{}, req...), more...)) },
				func() error { return readN(iran, append(append([]byte{}, resp...), more2...)) },
				func() error { return xfer(iran, more, 4000, 0) },
				func() error {
					if err := <-wrote; err != nil {
						return err
					}
					return xfer(exit, more2, 4000, 0)
				},
			)
			if splitHalfStat.served.Load() != st+1 {
				t.Fatal("RESCUE was not served in the upgrade")
			}
			mWaitFor(t, "the first sub gone on both sides", 2*time.Second, func() bool { return liveSubs(iran) == 1 && liveSubs(exit) == 1 })
			closeAndWait(t, iran, exit)
		})
	}
}

// Iran's half of the first link dies: Iran gets all of the exit's raw bytes and
// its reader leaves raw, while its own last ones are lost. That may be so when
// the link is looked at, or become so between the look and the cut (as in the
// stuck case above, when the reader empties the pipe first: 1 run in 9 with
// -race). RESCUE was given up then, nobody asked again, and the exit ended the
// connection 30 s later ("missing bytes never arrived").
func TestSplitHsRescueReaderDone(t *testing.T) {
	for _, chosen := range []bool{false, true} {
		t.Run(map[bool]string{false: "before the look", true: "before the cut"}[chosen], func(t *testing.T) {
			setDeadlineFix(t, true)
			n, iran, exit := newRescuePair(t)
			for _, m := range []*mConn{iran, exit} {
				m.mu.Lock()
				m.raw1.dcMtr, m.raw1.dcSet = &linkMeter{split: true}, true
				m.mu.Unlock()
			}
			n.link(0).iran.drop.Store(true)
			req, resp, more, more2 := randBytes(7000, 3), randBytes(9000, 4), randBytes(40000, 5), randBytes(30000, 6)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			both(t,
				func() error { _, err := exit.Write(resp); return err },
				func() error { return readN(iran, resp) },
			)
			forceUpgrade(iran)
			got := make(chan error, 1)
			go func() { got <- readN(iran, more2) }()
			mWaitFor(t, "Iran's reader off raw", 2*time.Second, func() bool { return !iran.rawR.Load() })
			rescueSweep(time.Now()) // the ring stays
			st := splitHalfStat.served.Load()
			if chosen {
				iran.mu.Lock()
				iran.splitHs = true
				iran.mu.Unlock()
				go iran.splitHsRescue()
			} else {
				splitHsRescues(map[any]bool{iran.raw1.key: true})
			}
			both(t,
				func() error { return readN(exit, append(append([]byte{}, req...), more...)) },
				func() error { return <-got },
				func() error { return xfer(iran, more, 4000, 0) },
				func() error { return xfer(exit, more2, 4000, 0) },
			)
			if splitHalfStat.served.Load() != st+1 {
				t.Fatal("RESCUE was not served in the upgrade")
			}
			mWaitFor(t, "the first sub gone on both sides", 2*time.Second, func() bool { return liveSubs(iran) == 1 && liveSubs(exit) == 1 })
			closeAndWait(t, iran, exit)
		})
	}
}
