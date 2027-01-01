package engine

import (
	"context"
	"testing"
	"time"
)

// Kharej: links that stand in the closed carrier get replacements at once, up
// to the path's share, and not without end when the new ones do not last.
func TestFallFill(t *testing.T) {
	ps := []LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}
	b := busyLB(t, ps, 0)
	up := func(direct bool) any {
		j, probe := b.acquire()
		k := new(int)
		b.result(j, probe, k, nil)
		b.attach(k, lbHooks{retire: func() bool { return false }, mtr: &linkMeter{path: b.paths[j].Name(), direct: direct && j == 1}})
		return k
	}
	for range 20 {
		up(false)
	}
	name := ps[1].Name()
	b.setSpareWant(func() int { return 20 })
	asked, stood := 0, 0
	b.setFallDial(func(n, stuck int) (int, int, int) { asked, stood = n, stuck; return n, 20, 20 })
	own := func() int { b.mu.Lock(); defer b.mu.Unlock(); return b.ownLinksLocked(1) }
	n := own()
	if b.FallFill(name); asked != 0 {
		t.Fatal("dials without an emergency")
	}
	b.DirTurned(name, true)
	for range 10 {
		asked = 0
		b.FallFill(name)
		if asked > fallBatch {
			t.Fatalf("%d at once", asked)
		}
		if asked > 0 && stood != n {
			t.Fatalf("%d links stand, %d told", n, stood)
		}
		for range asked {
			up(true)
		}
	}
	if own() != n {
		t.Fatalf("%d links in the other direction beside %d that stand", own(), n)
	}
	// links that end as soon as they are made
	b.DirTurned(name, true)
	b.mu.Lock()
	for k, i := range b.held {
		if i == 1 && b.hooks[k].mtr.direct {
			b.links[i]--
			delete(b.held, k)
			delete(b.hooks, k)
		}
	}
	b.minPins = nil
	b.mu.Unlock()
	sum := 0
	for range 50 {
		asked = 0
		b.FallFill(name)
		sum += asked
		b.mu.Lock()
		b.minPins = nil
		b.mu.Unlock()
	}
	if sum == 0 || sum > n+turnExtra {
		t.Fatalf("%d dials for %d links that stand", sum, n)
	}
	// the carrier is back
	b.DirTurned(name, true)
	b.SetCarrier(name, true, true)
	b.SetCarrier(name, false)
	if asked = 0; b.FallFill(name) != "" || asked != 0 {
		t.Fatal("dials after the carrier came back")
	}
}

// The pool: slots that stand do not count for its ceiling, and only those.
func TestAddSpareFall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := newExitPool(ctx, 4, 10, func() (dialedLink, error) { <-ctx.Done(); return nil, ctx.Err() }, nil)
	p.mu.Lock()
	p.want = 10
	for range 10 { // with a link: one that still waits for its dial retires, the pool being over its target
		p.slots = append(p.slots, &exitSlot{cancel: func() {}})
	}
	p.mu.Unlock()
	if n, _, _ := p.addSpareFall(3, 0); n != 0 {
		t.Fatalf("%d past the ceiling", n)
	}
	if n, _, _ := p.addSpareFall(6, 4); n != 4 {
		t.Fatalf("%d of 4", n)
	}
	if n, slots, _ := p.addSpareFall(6, 4); n != 0 || slots != 14 {
		t.Fatalf("%d more, %d slots", n, slots)
	}
}

// Iran: such a link serves at once although the pool has its target, and the
// links that stand are the first to take no new connections.
func TestFallArrival(t *testing.T) {
	const k = "127.9.8.1>127.9.8.2"
	now := time.Now()
	m := &LinkManager{steer: &lbSteerState{carrier: map[string]string{k: tcpFell}}}
	oldW := LBUDPWant
	LBUDPWant = func(string) (bool, bool) { return false, true }
	defer func() { LBUDPWant = oldW; fallParked.Delete(k) }()
	add := func(udp, direct bool) *managedLink {
		ml := &managedLink{id: len(m.links), link: &fakeLink{alive: true}, mtr: &linkMeter{path: k, udp: udp, gre: udp, direct: direct}}
		m.links = append(m.links, ml)
		return ml
	}
	for range 3 {
		add(true, false)
	}
	x := &managedLink{id: 99, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k, direct: true}}
	if m.fallArrivalLocked(x, k) {
		t.Fatal("without an emergency")
	}
	fallParked.Store(k, now)
	for i := range 3 {
		if !m.fallArrivalLocked(x, k) {
			t.Fatalf("link %d is turned away", i)
		}
		add(false, true)
	}
	if m.fallArrivalLocked(x, k) {
		t.Fatal("more than stand")
	}
	if !m.fallSpent(m.links[0]) || m.fallSpent(m.links[5]) {
		t.Fatal("the wrong links go first")
	}
}

// Iran: a clean path test ends the "cut" it held against the path at once, in
// an emergency only.
func TestFallProven(t *testing.T) {
	const k = "a>k"
	now := time.Now()
	for _, c := range []string{tcpFell, "gre"} {
		st := &lbSteerState{active: true, carrier: map[string]string{k: c}, turned: map[string]time.Time{k: now.Add(-time.Second)},
			repShare: map[string]float64{k: 3}, repSet: map[string]float64{k: 30}, repCut: map[string]bool{k: true}, repOK: map[string]bool{},
			repFactor: map[string]float64{k: lb2Floor}, repLoss: map[string]float64{}, p61Out: map[string]bool{k: true}}
		st.p61 = &p61Edge{p: map[string]*p61Path{k: {sus: true}}}
		m := &LinkManager{steer: st}
		if m.fallProvenLocked(k); !st.repCut[k] {
			t.Fatal("cleared without a proof")
		}
		st.p61.p[k] = &p61Path{clean: true, provenAt: now}
		if m.fallProvenLocked(k); st.repCut[k] != (c != tcpFell) || c == tcpFell && (st.repShare[k] != 30 || st.p61Out[k]) {
			t.Fatalf("%s: cut %v share %v", c, st.repCut[k], st.repShare[k])
		}
	}
}
