package engine

import (
	"sync/atomic"
	"testing"
	"time"
)

// p107: a download that is records from byte 0 (hedged: no ring). Its first sub
// froze with 50 KB on it, a fresh sub joined and became the primary. Its writes
// must not make the write path let go of what lies on the frozen sub: nothing
// else holds it. Every byte arrives, once and in order.
func TestP107FrozenSubKeepsItsBytes(t *testing.T) {
	l79Setup(t, true)
	l607On.Store(true)
	n, iran, exit := newLitePair(t)
	hello := randBytes(300, 79)
	both(t, func() error { return xfer(iran, hello, 300, 0) }, func() error { return readN(exit, hello) })
	mWaitFor(t, "two subs", mLiteAfter+4*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
	l := n.link(0)
	l79NoAck.Store(true)
	var dark atomic.Bool
	h := func(s *msub) (bool, bool) { d := s.idx == 0 && dark.Load(); return d, !d }
	l595DarkHook.Store(&h)
	l595Hold.Store(false)
	t.Cleanup(func() { iran.Close(); exit.Close(); l79NoAck.Store(false) })

	data := randBytes(1<<20, 80)
	l.exit.drop.Store(true)
	exit.mu.Lock()
	exit.rscCap = false
	exit.dupOff, exit.dupStart = true, time.Now() // one copy, as a paced download
	var s0, s1 *msub
	for _, s := range exit.subs {
		if s.idx == 0 {
			s0 = s
		} else {
			s1 = s
		}
	}
	if s0 == nil || s1 == nil {
		exit.mu.Unlock()
		t.Fatal("a sub left before the freeze")
	}
	s0.lastRecv.Store(monoNano(time.Now()))
	atomic.StoreInt64((*int64)(&s0.subSrtt), int64(76*time.Millisecond))
	exit.prefPrimary = s0
	exit.setPrimaryLocked()
	exit.mu.Unlock()
	if err := xfer(exit, data[:50000], 16<<10, 0); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "50 KB on the frozen sub alone", time.Second, func() bool {
		exit.mu.Lock()
		defer exit.mu.Unlock()
		b := 0
		for _, r := range s0.sent {
			b += r.c.n
		}
		return b == 50000 && len(s1.sent) == 0 && len(s1.q) == 0
	})
	exit.mu.Lock()
	s0.dcMtr, s0.dcSet = &linkMeter{}, true
	s0.dcMtr.lastRd.Store(ctrlNow()) // the last thing heard from the link
	s0.dcMtr.l676At.Store(ctrlNow())
	exit.mu.Unlock()
	time.Sleep(subKeepAgeMin + 50*time.Millisecond) // older than the keep age
	exit.mu.Lock()
	exit.dupOff, exit.dupStart = true, time.Now()
	exit.prefPrimary = s1
	exit.setPrimaryLocked()
	exit.mu.Unlock()
	got := make(chan error, 1)
	go func() { got <- readN(iran, data) }()
	if err := xfer(exit, data[50000:200000], 16<<10, 0); err != nil { // over the floor (64 KB), under the scope (256 KB)
		t.Fatal(err)
	}
	dark.Store(true)
	go xfer(exit, data[200000:], 16<<10, 0)
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(6 * time.Second):
		exit.mu.Lock()
		left := len(s0.sent)
		exit.mu.Unlock()
		iran.r.mu.Lock()
		next := iran.r.next
		iran.r.mu.Unlock()
		t.Fatalf("the download stands at %d, chunks kept on the frozen sub: %d", next, left)
	}
}

// What the age is counted to: a link heard lately as before; a silent one up to
// its last evidence; at the exit reads alone are none.
func TestP107WriteProof(t *testing.T) {
	ms := func(d int) int64 { return int64(d) * int64(time.Millisecond) }
	now := time.Now()
	for _, c := range []struct {
		name    string
		iran    bool
		rd, ack int // ms ago
		lo, hi  int // the proof, ms ago
	}{
		{"healthy", false, 5, 90, 0, 0},
		{"exit: reads, no acks", false, 5, 700, 700, 760},
		{"exit: silent", false, 700, 0, 700, 760},
		{"Iran: reads", true, 5, 700, 0, 0},
		{"Iran: silent", true, 700, 0, 700, 760},
	} {
		x := &msub{m: &mConn{iran: c.iran}, dcMtr: &linkMeter{}, dcSet: true}
		x.dcMtr.lastRd.Store(ctrlNow() - ms(c.rd))
		if c.ack > 0 {
			x.dcMtr.l676At.Store(ctrlNow() - ms(c.ack))
		}
		if d := now.Sub(subWriteProof(x, now)); d < time.Duration(ms(c.lo)) || d > time.Duration(ms(c.hi)) {
			t.Errorf("%s: counted to %v ago", c.name, d)
		}
	}
	if d := now.Sub(subWriteProof(&msub{m: &mConn{}}, now)); d != 0 {
		t.Errorf("no meter: %v", d)
	}
}
