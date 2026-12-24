package engine

import (
	"testing"
	"time"
)

// l543 HS2_L543_HEAVYKEEP: a heavy lite (non-call) download whose exit
// primary rides a path that is cut. Before the cut the download runs at
// steady state with a long in-flight span (the ack marks say 3 MB written
// and not consumed, as on a long fat path); then the primary's link
// swallows everything and 2.5 MB more is written into it. The lite visit
// switches the primary; the old records ring (rate cap <= rrRingMax = 1 MB)
// holds only part of the lost range (l540 r1B "resent 0 covered false"), the
// keep-sized ring holds all of it.

func setL543(t *testing.T, on bool) {
	t.Helper()
	old := l543On.Load()
	l543On.Store(on)
	t.Cleanup(func() { l543On.Store(old) })
}

// l543Prep (l611): changes the exit conn before the scenario writes.
var l543Prep func(exit *mConn)

type l543Run struct {
	covered  bool
	arrived  bool
	err      error
	ringCap  int
	kWant    int
	l543Mem  int64
	resentB  uint64
	switched bool
}

func l543Scenario(t *testing.T, on bool) l543Run {
	t.Helper()
	setDarkcall(t)
	setRRRingCap(t, 32<<10) // the production default (setDarkcall's 4 MB hid the case)
	withCs226(t, true)
	setL543(t, on)
	n, iran, exit := darkswPairDC(t)
	if l543Prep != nil {
		l543Prep(exit)
	}
	exit.mu.Lock()
	p := exit.primary.Load()
	exit.mu.Unlock()
	l := exitLinkOf(n, p)
	if l == nil {
		t.Fatal("no link for the exit primary")
	}
	f := newDcFake()
	darkcallReadSet(f.read)
	var cutOff uint64
	var cut bool
	const warmInfl = 3 << 20
	darkcallMarksSet(func(s *msub) (uint32, uint32, bool) {
		if s != p {
			return 0, 0, true
		}
		// called under exit.mu (write path, darkcall visit)
		if !cut {
			return warmInfl, 0, true // steady state: 3 MB in flight
		}
		u := uint32(exit.sendOff-cutOff) + 64
		return u, 0, true
	})
	// steady state: 1 MB, consumed by Iran as it comes
	warm := randBytes(1<<20, 41)
	got := make(chan error, 1)
	go func() { got <- readN(iran, warm) }()
	if err := xfer(exit, warm, 16<<10, time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := <-got; err != nil {
		t.Fatal("warm:", err)
	}
	// the cut
	exit.mu.Lock()
	cut, cutOff = true, exit.sendOff
	exit.mu.Unlock()
	withCs226Silent(t, func(s *msub, _ int64) bool { return s == p })
	l.exit.drop.Store(true)
	f.set(p, "dark")
	sw0, cov0, rs0 := cs226Stat.sw.Load(), darkcallStat.covered.Load(), darkcallStat.resent.Load()
	data := randBytes(5<<19, 42) // 2.5 MB
	go func() { got <- readN(iran, data) }()
	if err := xfer(exit, data, 16<<10, 0); err != nil {
		t.Fatal(err)
	}
	var res l543Run
	exit.rkMu.Lock()
	res.ringCap, res.kWant = len(exit.rk.buf), exit.rk.kWant
	exit.rkMu.Unlock()
	res.l543Mem = l543Stat.mem.Load()
	dcVisitLite(exit, 3)
	exit.mu.Lock()
	res.switched = exit.primary.Load() != p && cs226Stat.sw.Load() != sw0
	exit.mu.Unlock()
	res.covered = darkcallStat.covered.Load() != cov0
	res.resentB = darkcallStat.resent.Load() - rs0
	select {
	case res.err = <-got:
		res.arrived = res.err == nil
	case <-time.After(4 * time.Second):
	}
	if res.arrived {
		noExtra(t, iran, exit)
		more, up := randBytes(100_000, 43), randBytes(50_000, 44)
		both(t,
			func() error { return xfer(exit, more, 4000, 0) },
			func() error { return readN(iran, more) },
			func() error { return xfer(iran, up, 4000, 0) },
			func() error { return readN(exit, up) },
		)
	}
	t.Logf("on=%v switched=%v covered=%v resent=%d arrived=%v err=%v ring=%d kWant=%d l543mem=%d",
		on, res.switched, res.covered, res.resentB, res.arrived, res.err, res.ringCap, res.kWant, res.l543Mem)
	if res.arrived {
		closeAndWait(t, iran, exit)
	} else {
		iran.Close()
		exit.Close()
	}
	return res
}

// Key off (today): the switch happens but the ring does not cover the lost
// range; the download stays stuck (in production: reset ~30 s later).
func TestL543HeavyKeepOffStuck(t *testing.T) {
	r := l543Scenario(t, false)
	if !r.switched {
		t.Fatal("no switch")
	}
	if r.covered || r.arrived {
		t.Fatalf("key off covered=%v arrived=%v: the case is not reproduced", r.covered, r.arrived)
	}
}

// Key on: the ring was sized to the in-flight span before the cut; the
// switch resends the whole lost range; every byte arrives once, in order,
// and the conn goes on both ways.
func TestL543HeavyKeepOnCovered(t *testing.T) {
	r := l543Scenario(t, true)
	if !r.switched {
		t.Fatal("no switch")
	}
	if !r.covered {
		t.Fatalf("not covered (ring %d kWant %d)", r.ringCap, r.kWant)
	}
	if !r.arrived {
		t.Fatalf("download did not arrive: %v", r.err)
	}
	if r.kWant == 0 || r.ringCap <= rrRingMax {
		t.Fatalf("ring not sized by l543: cap %d kWant %d", r.ringCap, r.kWant)
	}
}

// The budget: a ring grows past rrRingCap from l543Max only; when it is
// spent the old cap applies; release and shrink give every byte back.
func TestL543BudgetAccounting(t *testing.T) {
	setL543(t, true)
	setRRRingCap(t, 32<<10)
	old := l543Max.Load()
	l543Max.Store(l543Stat.mem.Load() + 512<<10)
	t.Cleanup(func() { l543Max.Store(old) })
	mem0, big0, l0 := rrStat.mem.Load(), rrStat.big.Load(), l543Stat.mem.Load()
	r := &rescueRing{on: true, rec: true, kWant: 4 << 20}
	p := make([]byte, 16<<10)
	for i := 0; i < 256; i++ {
		r.add(p)
	}
	if r.kB == 0 || r.kB > 512<<10 {
		t.Fatalf("kB %d: not charged to l543Max within its cap", r.kB)
	}
	if got := l543Stat.mem.Load() - l0; got != int64(r.kB) {
		t.Fatalf("l543 mem %d != kB %d", got, r.kB)
	}
	if len(r.buf) > rrRingCap+r.kB+r.big {
		t.Fatalf("buf %d > base+kB+big", len(r.buf))
	}
	r.release()
	if rrStat.mem.Load() != mem0 || rrStat.big.Load() != big0 || l543Stat.mem.Load() != l0 {
		t.Fatalf("leak: mem %d big %d l543 %d", rrStat.mem.Load()-mem0, rrStat.big.Load()-big0, l543Stat.mem.Load()-l0)
	}
}

func TestL543BudgetFrom(t *testing.T) {
	ram := func(v int64) func() int64 { return func() int64 { return v } }
	if b, s := l543BudgetFrom("300", ram(0)); b != 300<<20 || s != "env" {
		t.Fatal(b, s)
	}
	if b, _ := l543BudgetFrom("", ram(8<<30)); b != (8<<30)/10 {
		t.Fatal(b)
	}
	if b, _ := l543BudgetFrom("", ram(100<<20)); b != 64<<20 {
		t.Fatal(b)
	}
	if b, _ := l543BudgetFrom("x", ram(64<<30)); b != 2048<<20 {
		t.Fatal(b)
	}
}
