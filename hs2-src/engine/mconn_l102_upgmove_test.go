package engine

import (
	"testing"
	"time"
)

func setL102(t *testing.T, on, peer bool) {
	t.Helper()
	old, oldP := l102On.Load(), l102PeerHook.Load()
	l102On.Store(on)
	h := func(*msub) bool { return peer }
	l102PeerHook.Store(&h)
	t.Cleanup(func() { l102On.Store(old); l102PeerHook.Store(oldP) })
}

// The first link of a connection freezes (the packets of one direction or of
// both are lost without a word) and the upgrade starts on it. Without the key
// every rescue refuses it and what was in flight never comes; with it both
// streams arrive whole, once and in order, and the connection goes on.
func TestL102UpgradeFreeze(t *testing.T) {
	for _, c := range []struct {
		name                string
		down, up, stuck, on bool
	}{
		{"key off, exit to Iran", true, false, false, false},
		{"key off, both", true, true, false, false},
		{"key off, Iran to exit", false, true, false, false},
		{"exit to Iran", true, false, false, true},
		{"both", true, true, false, true},
		{"writer stuck", false, true, true, true},
		{"Iran to exit", false, true, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			setDeadlineFix(t, true)
			setL102(t, c.on, true)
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
			l0.iran.drop.Store(c.up)
			l0.exit.drop.Store(c.down)
			wrote := make(chan error, 1)
			gotI := make(chan error, 1)
			if c.up && !c.down && !c.stuck { // Iran has all of the exit's raw bytes, the exit lacks ours
				go func() { gotI <- readN(iran, resp) }()
			}
			upErr := make(chan error, 1)
			if !c.up { // the pipe needs a reader
				go func() { upErr <- readN(exit, req) }()
			}
			go func() { _, err := exit.Write(resp); wrote <- err }()
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if !c.stuck { // else nobody reads the pipe: Write stands until its deadline
				if err := <-wrote; err != nil {
					t.Fatal(err)
				}
				wrote <- nil
			}
			up := req
			if !c.up {
				if err := <-upErr; err != nil {
					t.Fatal(err)
				}
				up = nil
			}
			time.Sleep(20 * time.Millisecond)
			forceUpgrade(iran)
			mWaitFor(t, "UPGRADE taken", 2*time.Second, func() bool {
				exit.mu.Lock()
				defer exit.mu.Unlock()
				return exit.upgraded && (c.stuck || iran.rLimit.Load() >= 0)
			})
			set := map[any]bool{iran.raw1.key: true}
			if !c.on {
				t.Cleanup(func() { rescueSilentLinks(nil) })
				rescueSilentLinks(set) // what there was: refused
				lost := 0
				for _, x := range []struct {
					hit bool
					f   func() error
				}{{c.up, func() error { return readN(exit, req) }}, {c.down, func() error { return readN(iran, resp) }}} {
					if !x.hit {
						continue
					}
					got := make(chan error, 1)
					go func() { got <- x.f() }()
					select {
					case err := <-got:
						t.Fatalf("it came (%v): not the state the test is about", err)
					case <-time.After(700 * time.Millisecond):
						lost++
					}
				}
				if lost == 0 {
					t.Fatal("nothing was lost")
				}
				return
			}
			more, more2 := randBytes(40000, 5), randBytes(30000, 6)
			down := append(append([]byte{}, resp...), more2...)
			if c.up && !c.down && !c.stuck { // Iran has all of the exit's raw bytes and its reader is off raw; the exit lacks ours
				if err := <-gotI; err != nil {
					t.Fatal(err)
				}
				down = more2
			}
			go func() { gotI <- readN(iran, down) }()
			if c.up && !c.down && !c.stuck {
				mWaitFor(t, "Iran's reader off raw", 2*time.Second, func() bool { return !iran.rawR.Load() })
			}
			st := splitHalfStat.served.Load()
			if !l102Move(iran, set, time.Now()) {
				t.Fatal("over the rate bound")
			}
			both(t,
				func() error { return readN(exit, append(append([]byte{}, up...), more...)) },
				func() error { return <-gotI },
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

// An exit that did not announce it is never asked: it would call the RESCUE a
// protocol error and end the connection.
func TestL102OldExit(t *testing.T) {
	setDeadlineFix(t, true)
	setL102(t, true, false)
	n, iran, exit := newRescuePair(t)
	n.link(0).exit.drop.Store(true)
	if _, err := exit.Write(randBytes(3000, 1)); err != nil {
		t.Fatal(err)
	}
	forceUpgrade(iran)
	mWaitFor(t, "UPGRADE answered", 2*time.Second, func() bool { return iran.rLimit.Load() >= 0 })
	s0, old := splitHalfStat.hs.Load(), l102Stat.old.Load()
	l102Move(iran, map[any]bool{iran.raw1.key: true}, time.Now())
	iran.mu.Lock()
	moved := iran.splitHs || iran.rscPhase != 0
	iran.mu.Unlock()
	if moved || splitHalfStat.hs.Load() != s0 || l102Stat.old.Load() != old+1 {
		t.Fatal("an older exit was asked")
	}
	if l102On.Store(false); infoExt()&capExtUpgMove != 0 {
		t.Fatal("announced with the key off")
	}
}

// What a look at a link says (other: when another link heard).
func TestL102Look(t *testing.T) {
	ms := int64(time.Millisecond)
	type look struct {
		at             int64
		acked          uint64
		unacked        uint32
		backoff        uint8
		lastAck, other int64 // ms ago, ms (absolute)
		want           bool
	}
	run := func(name string, rtt uint32, ls ...look) {
		t.Helper()
		s := &l102LinkSt{}
		for i, l := range ls {
			if got := s.look(tcpStat{bytesAcked: l.acked, unacked: l.unacked, backoff: l.backoff, rttUs: rtt,
				lastAck: time.Duration(l.lastAck) * time.Millisecond}, l.other*ms, l.at*ms); got != l.want {
				t.Errorf("%s, look %d: frozen %v, want %v", name, i, got, l.want)
			}
		}
	}
	run("frozen", 76000,
		look{10000, 5, 3, 0, 10, 9990, false}, look{10300, 5, 3, 1, 310, 10290, false},
		look{10900, 5, 3, 2, 910, 10890, false}, look{11000, 5, 3, 2, 1010, 10990, false},
		look{11100, 5, 3, 2, 1110, 11090, true}, look{11200, 5, 3, 2, 1210, 11090, true}, look{11300, 6, 1, 0, 5, 11290, false})
	run("the whole path pauses for 3 s", 76000,
		look{10000, 5, 3, 0, 10, 9990, false}, look{10300, 5, 3, 1, 310, 10040, false},
		look{10900, 5, 3, 2, 910, 10040, false}, look{12000, 5, 3, 3, 2010, 10040, false},
		look{13050, 5, 3, 3, 3060, 13040, false}, look{14000, 5, 3, 3, 4010, 13990, false}, // back: others hear, our retransmission is not due
		look{14300, 5, 3, 4, 4310, 14290, false}, look{14400, 8, 0, 0, 20, 14390, false})
	run("... and this link stays dead", 76000,
		look{10000, 5, 3, 0, 10, 9990, false}, look{10300, 5, 3, 1, 310, 10040, false}, look{10900, 5, 3, 2, 910, 10040, false},
		look{12000, 5, 3, 3, 2010, 10040, false}, look{13050, 5, 3, 3, 3060, 13040, false},
		look{14300, 5, 3, 4, 4310, 14290, false}, look{14500, 5, 3, 4, 4510, 14490, true})
	run("RTT from 80 to 800 ms", 80000,
		look{10000, 5, 9, 0, 10, 9990, false}, look{10300, 5, 9, 1, 310, 10290, false},
		look{10800, 6, 9, 2, 5, 10790, false}, look{11100, 9, 9, 0, 5, 11090, false})
	run("loses packets, duplicate acks come", 76000,
		look{10000, 5, 30, 0, 10, 9990, false}, look{11500, 5, 30, 3, 40, 11490, false})
	run("nobody else hears", 76000,
		look{10000, 5, 3, 0, 10, 5000, false}, look{10900, 5, 3, 2, 910, 5000, false}, look{11500, 5, 3, 2, 1510, 5000, false})
}
