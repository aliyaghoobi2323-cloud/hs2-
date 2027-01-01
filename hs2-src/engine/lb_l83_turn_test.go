package engine

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// An "unproven" mark of the carrier left does not hold the new one at 0.10.
func TestL83TurnClearsUnproven(t *testing.T) {
	ps := []LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}
	b := busyLB(t, ps, 0)
	now := time.Unix(1e9, 0)
	b.now = func() time.Time { return now }
	v := ps[1].Name()
	b.p61.seen()
	b.p61.mark(v, now)
	for range 3 {
		b.adapt2(map[int]q2Reading{0: {loss: 0}, 1: {loss: 0.55}})
		now = now.Add(5 * time.Second)
	}
	if b.mult[1] > 0.2 {
		t.Fatal(b.mult)
	}
	b.SetCarrier(v, true, true)
	for range 3 {
		b.adapt2(map[int]q2Reading{0: {loss: 0}, 1: {loss: 0}})
		now = now.Add(5 * time.Second)
	}
	if b.mult[1] < 0.99 {
		t.Fatalf("weight %v 15 s after the change", b.mult)
	}
}

// Iran: cuts and losses of TCP do not judge the GRE after it, nor does a
// report from before the change; old links are no test links.
func TestL83EdgeJudgesAfresh(t *testing.T) {
	defer func(f func(string) (bool, bool)) { LBUDPWant = f }(LBUDPWant)
	gre := false
	LBUDPWant = func(string) (bool, bool) { return gre, true }
	m := &LinkManager{steer: newSteerState(), links: nil}
	k := "b>k"
	old := &managedLink{id: 1, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k}}
	m.links = []*managedLink{old, {id: 2, link: &fakeLink{alive: true}, mtr: &linkMeter{path: "a>k"}}}
	now := time.Now()
	st := m.steer
	m.turnTickLocked(now)
	q := st.judge.path(k)
	q.cut, q.have, q.ewma, q.flap.pen, q.flap.penHold, q.cutWhy = true, true, 0.55, true, 30*time.Minute, "loss 55.0%"
	m.turnTickLocked(now)
	if !st.judge.p[k].cut {
		t.Fatal("forgotten without a change")
	}
	gre = true
	m.turnTickLocked(now)
	if x := st.judge.p[k]; x != nil {
		t.Fatalf("the former carrier still judges: %+v", x)
	}
	if !st.turnStale(k, &LBReport{At: now.Add(-time.Second)}) || st.turnStale(k, &LBReport{At: now.Add(time.Second)}) || st.turnStale("x", &LBReport{}) {
		t.Fatal("which report is old")
	}
	if len(ownLinksOf([]*managedLink{old})) != 0 {
		t.Fatal("a link on TCP is a test link of GRE")
	}
}

// A pool over its target, the path with its old links on TCP: one link on the
// new carrier at once, the second once that one has stood; no others.
func TestL83TurnFillOneByOne(t *testing.T) {
	ps := []LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}
	b := busyLB(t, ps, 0)
	now := time.Unix(1e9, 0)
	b.now = func() time.Time { return now }
	got := map[string]int{}
	dial := func() string {
		j, probe := b.acquire()
		k, name := new(int), b.paths[j].Name()
		b.result(j, probe, k, nil)
		b.attach(k, lbHooks{retire: func() bool { return false }, mtr: &linkMeter{path: name, udp: b.carrier[name]}})
		return name
	}
	for range 20 {
		dial()
	}
	b.setSpare(func(int) int { return 0 }) // over the target: no spare
	b.setMinDial(func(n int) int {
		for range n {
			got[dial()]++
		}
		return n
	})
	b.fillMin()
	v := ps[1].Name()
	b.SetCarrier(v, true)
	b.fillMin()
	if got[v] != 1 {
		t.Fatalf("at once: %v", got)
	}
	now = now.Add(time.Second)
	b.fillMin()
	if got[v] != 1 {
		t.Fatal("the second before the first has stood")
	}
	for i := range 6 {
		now = now.Add(5 * time.Second)
		b.fillMin()
		if i == 2 && got[v] != 2 {
			t.Fatalf("after 16 s: %v", got)
		}
	}
	if got[v] != 2 || len(got) != 1 {
		t.Fatalf("a storm: %v", got)
	}
	// links that end while the pool is over its target: their slots go to the
	// path until it has its share, and not one more
	kept := 0
	for range 30 {
		now = now.Add(5 * time.Second)
		b.fillMin()
		for k, i := range b.held {
			if i == 0 || !b.hooks[k].mtr.udp {
				b.release(k)
				break
			}
		}
		if b.turnKeep(12) {
			kept++
			if p := dial(); p != v {
				t.Fatalf("a slot kept for %s dials %s", v, p)
			}
		}
	}
	if own := b.ownLinksLocked(1); own != 6 || kept != 4 {
		t.Fatalf("%d links of a share of 6, %d slots kept", own, kept)
	}
	// long after the change the rule is the one before
	now = now.Add(time.Hour)
	for k, i := range b.held {
		if h := b.hooks[k]; i == 1 && h.mtr.udp {
			b.release(k)
		}
	}
	b.fillMin()
	if got[v] != 2 || b.turnKeep(12) {
		t.Fatal("still privileged after an hour")
	}
}

// A slot given to a turned path dials, though the pool is over its target.
func TestL83KeptSlotDials(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var dials atomic.Int32
	end := make(chan struct{})
	p := newExitPool(ctx, 1, 8, func() (dialedLink, error) { dials.Add(1); return nopLink{}, nil }, nil)
	p.gate = newDialGate(8, func() time.Duration { return 0 })
	p.serve = func(ctx context.Context, car dialedLink) string {
		select {
		case <-end:
		case <-ctx.Done():
		}
		return ""
	}
	var keep atomic.Int32
	p.turnKeep = func(int) bool { return keep.Add(-1) >= 0 }
	p.setTarget(4)
	wait := func(n int32) {
		t.Helper()
		for i := 0; dials.Load() != n; i++ {
			if i > 300 {
				t.Fatalf("%d dials, want %d", dials.Load(), n)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	wait(4)
	p.setTarget(2)
	keep.Store(1)
	end <- struct{}{}
	wait(5)
	end <- struct{}{}
	time.Sleep(200 * time.Millisecond)
	if n := dials.Load(); n != 5 {
		t.Fatalf("%d dials: one slot was kept", n)
	}
}
