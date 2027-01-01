package engine

import (
	"bytes"
	"sync/atomic"
	"testing"
	"time"
)

func l88RingKeys(t *testing.T, on bool) {
	ok, oq, om := l88Ring.Load(), ul268On.Load(), *darkcallMarksP.Load()
	l88Ring.Store(on)
	ul268On.Store(true)
	t.Cleanup(func() { l88Ring.Store(ok); ul268On.Store(oq); darkcallMarksSet(om) })
}

// TestL88UpRingRescue: the exit read the start of an upload, 900 KB more are in
// flight when the link dies. Key off: the ring has the last 128 KB, the rescue
// finds no cover and the connection ends. Key on: every byte arrives once.
func TestL88UpRingRescue(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) {
			l88RingKeys(t, on)
			mem0, nc0 := ul268Stat.mem.Load(), l88RingStat.nocov.Load()
			n, iran, exit := newRescuePair(t)
			var read atomic.Int64
			darkcallMarksSet(func(s *msub) (uint32, uint32, bool) {
				return uint32(iran.rawSent.Load()), uint32(read.Load()), true
			})
			a := randBytes(262132, 1)
			both(t, func() error { return xfer(iran, a, 32<<10, 0) }, func() error { return readN(exit, a) })
			read.Store(262132)
			l0 := n.link(0)
			l0.iran.drop.Store(true)
			l0.exit.drop.Store(true)
			b := randBytes(900<<10, 2)
			if err := xfer(iran, b, 32<<10, 0); err != nil { // in flight on the dead link, lost
				t.Fatal(err)
			}
			got := make(chan error, 1)
			go func() { got <- readN(exit, b) }()
			rescueNow(t, iran)
			select {
			case err := <-got:
				if on != (err == nil) {
					t.Fatalf("on=%v: %v", on, err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("neither the bytes nor an end")
			}
			if d := l88RingStat.nocov.Load() - nc0; (d == 1) == on {
				t.Fatalf("on=%v: nocov %d", on, d)
			}
			if on {
				noExtra(t, iran, exit)
				c := randBytes(100<<10, 3)
				both(t, func() error { return xfer(iran, c, 9000, 0) }, func() error { return readN(exit, c) })
			}
			closeAndWait(t, iran, exit)
			mWaitFor(t, "the budget is given back", time.Second, func() bool { return ul268Stat.mem.Load() == mem0 })
		})
	}
}

// TestL88UpRingAbove: more in flight than l88RingMax: an end, never wrong bytes.
func TestL88UpRingAbove(t *testing.T) {
	l88RingKeys(t, true)
	n, iran, exit := newRescuePair(t)
	darkcallMarksSet(func(s *msub) (uint32, uint32, bool) { return uint32(iran.rawSent.Load()), 0, true })
	l0 := n.link(0)
	l0.iran.drop.Store(true)
	l0.exit.drop.Store(true)
	b := randBytes(l88RingMax+300<<10, 4)
	// one piece at a time: the write rate (ul268) would size the ring beyond the need
	iran.wmu.Lock()
	iran.ring.uRate = 0
	iran.wmu.Unlock()
	if err := xfer(iran, b, 64<<10, 0); err != nil {
		t.Fatal(err)
	}
	iran.wmu.Lock()
	size := len(iran.ring.buf)
	iran.wmu.Unlock()
	if size > l88RingMax {
		t.Skipf("the write rate made the ring %d", size)
	}
	p := make([]byte, 1)
	got := make(chan error, 1)
	go func() { _, err := exit.Read(p); got <- err }()
	rescueNow(t, iran)
	select {
	case err := <-got:
		if err == nil {
			t.Fatal("a byte was delivered although the ring lacks the start")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no end")
	}
	closeAndWait(t, iran, exit)
}

// TestL88UpRingBounds: what raises the cap, by how much, and the half budget.
func TestL88UpRingBounds(t *testing.T) {
	l88RingKeys(t, true)
	save := ul268MemMaxFix
	t.Cleanup(func() { ul268MemMaxFix = save })
	for _, c := range []struct {
		name    string
		w, r    uint32
		sent    int64
		iran    bool
		budget  int64
		want    int
		noMarks bool
	}{
		{name: "short upload", w: 90 << 10, sent: 90 << 10, iran: true, budget: 64 << 20},
		{name: "read by the exit", w: 9 << 20, r: 9<<20 - 50<<10, sent: 9 << 20, iran: true, budget: 64 << 20},
		{name: "in flight", w: 9 << 20, r: 8 << 20, sent: 9 << 20, iran: true, budget: 64 << 20, want: 2 << 20},
		{name: "300 KB", w: 300 << 10, r: 1, sent: 300 << 10, iran: true, budget: 64 << 20, want: 512 << 10},
		{name: "counter wrap", w: 100 << 10, r: ^uint32(0) - 200<<10, sent: 1 << 32, iran: true, budget: 64 << 20, want: 512 << 10},
		{name: "cap", w: 9 << 20, sent: 9 << 20, iran: true, budget: 64 << 20, want: l88RingMax},
		{name: "exit", w: 9 << 20, sent: 9 << 20, budget: 64 << 20},
		{name: "no marks", w: 9 << 20, sent: 9 << 20, iran: true, budget: 64 << 20, noMarks: true},
		{name: "half budget", w: 9 << 20, sent: 9 << 20, iran: true, budget: 3 << 20},
	} {
		ul268MemMaxFix = c.budget + 2*ul268Stat.mem.Load()
		darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return c.w, c.r, !c.noMarks })
		m := newMConn(1, c.iran, nil)
		m.raw1 = &msub{}
		m.ring.on, m.ring.u268 = true, c.iran
		m.rawSent.Store(c.sent)
		if m.l88UpRing(32 << 10); m.ring.kWant != c.want {
			t.Errorf("%s: kWant %d, want %d", c.name, m.ring.kWant, c.want)
		}
		m.Close()
	}
}

// TestL88UpRingRefusedCover: the need's growth refused by the budget leaves the
// cover the write rate gives (ul268) as it is.
func TestL88UpRingRefusedCover(t *testing.T) {
	save := ul268MemMaxFix
	t.Cleanup(func() { ul268MemMaxFix = save })
	ul268MemMaxFix = 1
	r := rescueRing{on: true, u268: true, kWant: 1 << 20}
	p := bytes.Repeat([]byte{7}, 16<<10)
	for range 12 {
		r.add(p)
	}
	if r.uOver || !r.uCov.Load() || len(r.buf) != rescueRingCap() {
		t.Fatalf("over %v cover %v ring %d", r.uOver, r.uCov.Load(), len(r.buf))
	}
	r.release()
}
