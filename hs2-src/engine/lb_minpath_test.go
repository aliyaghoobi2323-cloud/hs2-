package engine

import (
	"context"
	"testing"
	"time"
)

// Production, 30 Dec: the path goes over to UDP with all its links on TCP, and
// the pool stands at its spare cap. It gets two links there, once, and no more.
// minPathOn: the key is off by default.
func minPathOn(t *testing.T) {
	o := lbMinPath
	lbMinPath = true
	t.Cleanup(func() { lbMinPath = o })
}

func TestMinPathNewCarrier(t *testing.T) {
	minPathOn(t)
	ps := []LBPath{
		{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true},
		{Local: "k", Remote: "b", Addr: "b:1", Weight: 50},
	}
	b := busyLB(t, ps, 0)
	now := time.Unix(1e9, 0)
	b.now = func() time.Time { return now }
	type link struct {
		k    *int
		path string
	}
	var ls []link
	dial := func() string {
		j, probe := b.acquire()
		k, name := new(int), b.paths[j].Name()
		b.result(j, probe, k, nil)
		b.attach(k, lbHooks{retire: func() bool { return false }, mtr: &linkMeter{path: name, udp: b.carrier[name]}})
		ls = append(ls, link{k, name})
		return name
	}
	for range 20 {
		dial()
	}
	b.setSpare(func(int) int { return 0 }) // at its spare cap
	got, room := map[string]int{}, true
	b.setMinDial(func(n int) int {
		if !room {
			return 0
		}
		for range n {
			got[dial()]++
		}
		return n
	})
	if b.fillMin() != 0 || len(got) != 0 {
		t.Fatal("asked for a whole pool")
	}
	v := ps[1].Name()
	b.SetCarrier(v, true)
	room = false
	b.fillMin()
	if j, _ := b.acquire(); len(b.minPins) != 0 || j < 0 {
		t.Fatal("a pin without a dial stays")
	} else {
		b.links[j]--
	}
	room = true
	b.fillMin()
	if len(got) != 0 {
		t.Fatal("asked again within the gap")
	}
	for range 12 {
		now = now.Add(5 * time.Second)
		b.fillMin()
	}
	if got[v] != 2 || len(got) != 1 || b.ownLinksLocked(1) != 2 || b.links[1] != 12 {
		t.Fatalf("got %v, own %d of %d", got, b.ownLinksLocked(1), b.links[1])
	}
	// the old links leave, the two stay: still enough
	for _, l := range ls[:20] {
		if l.path == v {
			b.release(l.k)
		}
	}
	now = now.Add(time.Minute)
	if b.fillMin() != 0 || b.links[1] != 2 {
		t.Fatal(b.links)
	}
	// a path that was shut: its probe is asked for once the cooldown is over
	b.until[1] = now.Add(time.Minute)
	if b.fillMin() != 0 {
		t.Fatal("asked while it cools")
	}
	now = now.Add(2 * time.Minute)
	if b.fillMin() != 1 || got[v] != 3 || !b.until[1].IsZero() {
		t.Fatal(got, b.until[1])
	}
	b.release(ls[len(ls)-1].k)
	// key off: the rule before
	defer func(o bool) { lbMinPath = o }(lbMinPath)
	lbMinPath = false
	b.release(ls[len(ls)-1].k)
	now = now.Add(time.Minute)
	b.fillMin()
	if got[v] != 3 {
		t.Fatal("key off")
	}
}

// Past the spare cap, never past the ceiling.
func TestMinPathPoolCeiling(t *testing.T) {
	minPathOn(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newExitPool(ctx, 1, 23, func() (dialedLink, error) { return nopLink{}, nil }, nil)
	p.gate = newDialGate(8, func() time.Duration { return 0 })
	p.serve = func(ctx context.Context, car dialedLink) string { <-ctx.Done(); return "" }
	idle := func() bool {
		p.mu.Lock()
		defer p.mu.Unlock()
		for _, s := range p.slots {
			if s.spare {
				return false
			}
		}
		return p.live == len(p.slots)
	}
	p.setTarget(20)
	spareWait(t, idle)
	p.setTarget(16)
	old := lbFillPct
	defer func() { lbFillPct = old }()
	lbFillPct = 25 // cap 20: full
	if p.addSpares(2) != 0 {
		t.Fatal("not at the cap")
	}
	if n := p.addSpareMin(2); n != 2 {
		t.Fatal(n)
	}
	spareWait(t, idle)
	if n := p.addSpareMin(2); n != 1 {
		t.Fatalf("%d at 22 of 23", n)
	}
	spareWait(t, idle)
	if n := p.addSpareMin(2); n != 0 {
		t.Fatal("past the ceiling")
	}
}

// Iran serves the two although the path's old links are many, and keeps them
// when it shrinks.
func TestMinPathEdgeKeeps(t *testing.T) {
	minPathOn(t)
	old := LBUDPWant
	defer func() { LBUDPWant = old }()
	LBUDPWant = func(p string) (bool, bool) { return p == "b>x", true }
	mm, _ := pathLinks("a>x", "a>x", "b>x", "b>x", "b>x", "b>x", "b>x")
	s := mm.links
	s[5].mtr.udp, s[6].mtr.udp = true, true
	drop := []bool{false, false, true, false, false, true, true}
	keepPathMin(append([]*managedLink(nil), s...), drop)
	if drop[5] || drop[6] || !drop[2] {
		t.Fatal(drop)
	}
	defer func(o bool) { lbMinPath = o }(lbMinPath)
	defer func(o bool) { l83TurnFill = o }(l83TurnFill)
	lbMinPath, l83TurnFill = false, false
	drop = []bool{false, false, true, false, false, true, true}
	if keepPathMin(append([]*managedLink(nil), s...), drop); !drop[5] {
		t.Fatal("key off")
	}
}

func TestMinPathDefaultOff(t *testing.T) {
	if lbMinPath {
		t.Fatal("HS2_LB_MINPATH must be off by default")
	}
}
