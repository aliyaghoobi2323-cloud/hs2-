package engine

import (
	"testing"
	"time"
)

func withL580(t *testing.T, on bool, dark func(*msub) bool) {
	t.Helper()
	old := l580On.Load()
	l580On.Store(on)
	l580Hook.Store(&dark)
	t.Cleanup(func() { l580On.Store(old); l580Hook.Store(nil) })
}

// A raw call (budget capped: no upgrade) whose link goes dark: with the key
// RESCUE goes at the next look and the call goes on, every byte once and in
// order; without it nothing moves (the er92 watch needs a whole path).
func TestL580DarkCall(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			withL573(t, true, func(*msub) bool { return false })
			n, iran, exit := newRescuePair(t)
			withL580(t, on, func(s *msub) bool { return s == iran.raw1 && n.link(0).iran.drop.Load() })
			resetLiteBudget()
			liteBud.add(time.Now().Unix(), 1_000_000, 500_000)
			pkt := randBytes(160, 1)
			leg := func(from, to *mConn) error { // net.Pipe: a write waits for its reader
				w := make(chan error, 1)
				go func() { _, err := from.Write(pkt); w <- err }()
				if err := readN(to, pkt); err != nil {
					return err
				}
				return <-w
			}
			turn := func() error {
				if err := leg(iran, exit); err != nil {
					return err
				}
				return leg(exit, iran)
			}
			for t0 := time.Now(); time.Since(t0) < 3500*time.Millisecond; time.Sleep(20 * time.Millisecond) {
				if err := turn(); err != nil {
					t.Fatal(err)
				}
			}
			if !iran.rawW.Load() {
				t.Fatal("upgraded: the budget did not hold")
			}
			if _, ok := l580Calls.Load(iran); ok != on {
				t.Fatalf("registered %v", ok)
			}
			n.link(0).iran.drop.Store(true)
			n.link(0).exit.drop.Store(true)
			done := make(chan error, 1)
			t0 := time.Now()
			go func() { done <- turn() }()
			select {
			case err := <-done:
				if d := time.Since(t0); !on || err != nil || d > 500*time.Millisecond {
					t.Fatalf("answered in %v, err %v", d, err)
				}
				for range 20 {
					if err := turn(); err != nil {
						t.Fatal(err)
					}
				}
			case <-time.After(1200 * time.Millisecond):
				if on {
					t.Fatal("no answer")
				}
			}
		})
	}
}

// Not a call (one way only, or too slow): never watched.
func TestL580NotACall(t *testing.T) {
	withL580(t, true, func(*msub) bool { return true })
	for _, r := range [][2]uint64{{8000, 0}, {1000, 1000}, {2_000_000, 8000}} {
		m := &mConn{iran: true}
		m.rscCap = true
		now := time.Now()
		for i := range 5 {
			m.sendOff = uint64(i) * r[0]
			m.l580NoteLocked(now.Add(time.Duration(i)*time.Second), uint64(i)*r[1])
		}
		if _, ok := l580Calls.Load(m); ok {
			t.Fatalf("watched: %v", r)
		}
	}
}

// The link's look: silence and a pending write both count; a link of the
// same Iran IP is no alternative, one of another that read long ago neither.
func TestL580Link(t *testing.T) {
	m, ls := pathLinks("a>x", "a>y", "b>x")
	now := ctrlNow() + int64(time.Hour)
	at := func(i int, rd, wr, ps time.Duration) {
		ls[i].mtr.lastRd.Store(now - int64(rd))
		ls[i].mtr.lastWr.Store(now - int64(wr))
		ls[i].mtr.pendSince.Store(now - int64(ps))
	}
	ms := time.Millisecond
	at(0, 700*ms, 10*ms, 600*ms)
	if q := l580Quiet(ls[0].mtr, now); q != 600*ms {
		t.Fatalf("quiet %v", q)
	}
	at(0, 10*time.Second, 11*time.Second, 11*time.Second)
	if q := l580Quiet(ls[0].mtr, now); q != 0 {
		t.Fatalf("a link that owes no answer: quiet %v", q)
	}
	at(1, 0, 0, 0)
	at(2, time.Second, 0, time.Second)
	if m.l580Alt("a", now) {
		t.Fatal("no other IP was heard")
	}
	at(2, 100*ms, 0, 0)
	if !m.l580Alt("a", now) {
		t.Fatal("the other IP was heard")
	}
}
