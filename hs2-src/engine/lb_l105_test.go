package engine

import (
	"context"
	"testing"
	"time"
)

// Iran: a busy path set to split. Each split link that arrives takes the place
// of an old one at once, whatever its users; from l105All on all old ones get
// no new connection. None is closed, no slot is asked for twice, other paths
// are left alone, and when the path is set back they serve again.
func TestL105SplitPair(t *testing.T) {
	m, clk, _ := newV2Manager(nil, 1, 48, true)
	on := true
	m.splitTurn = func(p string, split bool) (bool, bool) {
		if p != "i1>k1" {
			return false, false
		}
		return on != split, on || split
	}
	var old, oth []*managedLink
	for range 8 {
		old = append(old, turnLink(m, "i1>k1", false, 20))
		oth = append(oth, turnLink(m, "i2>k1", false, 20))
	}
	add := func(n int) {
		for range n {
			turnLink(m, "i1>k1", false, 0).mtr.split = true
		}
	}
	gone := func(ls []*managedLink) (n int) {
		for _, ml := range ls {
			if !ml.link.Alive() {
				t.Fatal("a link was closed")
			}
			if isRetiring(m, ml) {
				n++
			}
		}
		return
	}
	pair := func() (n int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		var s []*managedLink
		for _, ml := range m.links {
			if ml.serving() {
				s = append(s, ml)
			}
		}
		_, n = m.splitPairLocked(s, clk.Now())
		return
	}
	if pair(); gone(old) != 0 {
		t.Fatal("retired with nothing in its place")
	}
	add(2)
	pair()
	if pair(); gone(old) != 2 {
		t.Fatalf("%d retired for 2 split links", gone(old))
	}
	add(2)
	if pair(); gone(old) != 8 || gone(oth) != 0 {
		t.Fatalf("%d retired, %d of the other path", gone(old), gone(oth))
	}
	m.mu.Lock()
	again := m.turningLocked()
	m.mu.Unlock()
	if again != 0 {
		t.Fatalf("%d slots asked for again", again)
	}
	on = false
	m.reconcile(context.Background(), 48)
	if gone(old) != 0 || old[0].mtr.dirLeft.Load() {
		t.Fatal("set back, and the old links do not serve")
	}
}

// ... and an arriving split link serves although the pool has its target.
func TestL105SplitArrival(t *testing.T) {
	m := &LinkManager{}
	m.splitTurn = func(_ string, split bool) (bool, bool) { return !split, true }
	old := &managedLink{id: 1, link: &fakeLink{alive: true}, mtr: &linkMeter{path: "i>k"}}
	m.links = []*managedLink{old}
	x := &managedLink{id: 2, link: &fakeLink{alive: true}, mtr: &linkMeter{path: "i>k", split: true}}
	if !m.fallArrivalLocked(x, "i>k") {
		t.Fatal("turned away beside an old link")
	}
	m.links = append(m.links, x)
	if m.fallArrivalLocked(&managedLink{id: 3, link: &fakeLink{alive: true}, mtr: &linkMeter{path: "i>k", split: true}}, "i>k") {
		t.Fatal("more than stand")
	}
	if m.fallArrivalLocked(&managedLink{id: 4, link: &fakeLink{alive: true}, mtr: &linkMeter{path: "i>k"}}, "i>k") {
		t.Fatal("a link of the old way")
	}
}

// Iran, dir=auto: the links of the new direction count as the path's way only
// when those of the old one are dead: a try beside links that work does not.
func TestL105AutoFell(t *testing.T) {
	const k = "192.0.2.9>198.51.100.1"
	now := time.Now()
	m := &LinkManager{steer: newSteerState()}
	old := &managedLink{id: 1, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k}}
	m.links = []*managedLink{old, {id: 2, link: &fakeLink{alive: true}, mtr: &linkMeter{path: k, direct: true}}}
	ago := func(rd, pend time.Duration) {
		old.mtr.lastRd.Store(ctrlNow() - int64(rd))
		old.mtr.pendSince.Store(0)
		if pend > 0 {
			old.mtr.pendSince.Store(ctrlNow() - int64(pend))
		}
	}
	ago(10*time.Second, 9*time.Second)
	if m.fallPathLocked(k, now) {
		t.Fatal("nothing is parked there")
	}
	turnParked.Store(k, now)
	defer turnParked.Delete(k)
	for _, c := range []struct {
		rd, pend time.Duration
		want     bool
	}{{time.Second, 0, false}, {10 * time.Second, 0, false}, {10 * time.Second, time.Second, false}, {10 * time.Second, 9 * time.Second, true}} {
		if ago(c.rd, c.pend); m.fallPathLocked(k, now) != c.want {
			t.Fatalf("heard %v ago, unanswered %v: want %v", c.rd, c.pend, c.want)
		}
	}
	if m.fellLocked(m.steer, now)[k] != true || !old.mtr.dirLeft.Load() {
		t.Fatal("the dead links still count")
	}
}

// Kharej: a path that is to be split gets its share beside the links that stand.
func TestL105TurnFill(t *testing.T) {
	ps := []LBPath{{Local: "k", Remote: "a", Addr: "a:1", Weight: 50, Primary: true}, {Local: "k", Remote: "b", Addr: "b:1", Weight: 50}}
	b := busyLB(t, ps, 0)
	up := func(split bool) {
		j, probe := b.acquire()
		k := new(int)
		b.result(j, probe, k, nil)
		b.attach(k, lbHooks{retire: func() bool { return false }, mtr: &linkMeter{path: b.paths[j].Name(), split: split && j == 1}})
	}
	for range 20 {
		up(false)
	}
	name := ps[1].Name()
	b.setSpareWant(func() int { return 20 })
	asked := 0
	b.setFallDial(func(n, stuck int) (int, int, int) { asked = n; return n, 20, 20 })
	n, _ := b.OtherWay(name, DirSplit)
	if b.FallFill(name); n == 0 || asked != 0 {
		t.Fatalf("%d links, %d dialed before the change", n, asked)
	}
	if b.PathTurned(name, DirSplit) != n || b.Turning(name) != DirSplit {
		t.Fatal("not turned")
	}
	for range 10 {
		asked = 0
		b.FallFill(name)
		for range asked {
			up(true)
		}
	}
	b.mu.Lock()
	own := b.ownLinksLocked(1)
	b.mu.Unlock()
	if own != n {
		t.Fatalf("%d split links beside %d that stand", own, n)
	}
	b.TurnOver(name, false)
	if b.DirTurned(name, true) != 2*n { // split is neither way
		t.Fatal("a split link counts as direct")
	}
}

func TestL105StepSplit(t *testing.T) {
	now := time.Unix(1000, 0)
	dead := func() *DirFall {
		f := &DirFall{}
		f.Closed(now, true)
		f.Set.bad, f.Oth.bad = 2, 2
		return f
	}
	at := func(s int) time.Time { return now.Add(time.Duration(s) * time.Second) }
	f := dead()
	if f.StepSplit(at(1), true, 0) || f.StepSplit(at(10), false, 0) {
		t.Fatal("too early, or Iran cannot")
	}
	f.Oth.bad, f.Oth.good = 0, 1
	if f.StepSplit(at(10), true, 0) {
		t.Fatal("the other direction works")
	}
	f.Oth.bad, f.Oth.good = 2, 0
	if !f.StepSplit(at(10), true, 0) || !f.Split || f.On || f.Step(at(11)) {
		t.Fatal("not split")
	}
	if _, oth := f.Due(at(12)); oth {
		t.Fatal("tests the other direction with nothing parked for it")
	}
	f.Set.bad, f.Set.good = 0, 3
	if f.StepSplit(at(30), true, 4) || !f.StepSplit(at(80), true, 4) || f.Split {
		t.Fatal("the set direction works again: back after the hold, not before")
	}
	f = dead() // split does not get through either
	f.StepSplit(at(10), true, 7)
	if f.StepSplit(at(39), true, 7) || !f.StepSplit(at(41), true, 7) || f.StepSplit(at(60), true, 7) || !f.StepSplit(at(400), true, 7) {
		t.Fatal("no pair made: over after 30 s, again after 5 min")
	}
}

// Both sides over the loopback: asked for on a connection Iran parked for an
// emergency, used, ended, and asked for again.
func TestL105AskSplit(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	set := func(x DirectTarget) { r.mu.Lock(); r.tg = []DirectTarget{x}; r.mu.Unlock() }
	x := DirectTarget{Local: lo4, Addr: r.addr, Host: "k.example.com", Fall: true, Probe: true}
	set(x) // as with a Kharej that did not say it may ask
	is := func(want string, fell bool) func() bool {
		return func() bool {
			r.hub.mu.Lock()
			defer r.hub.mu.Unlock()
			p := r.hub.m[lo4+">"+lo4]
			return p != nil && p.want == want && p.fell == fell && len(p.q) >= directPark
		}
	}
	dirWait(t, "parked for an emergency", 9*time.Second, is(dirFall, false))
	if can, _ := r.hub.CanSplit(lo4, lo4); can {
		t.Fatal("Iran did not say it takes the word")
	}
	x.AskSplit = true
	set(x)
	dirWait(t, "askable", 9*time.Second, func() bool { c, _ := r.hub.CanSplit(lo4, lo4); return c && is(dirFall, false)() })
	for range 2 {
		if err := r.hub.AskSplit(context.Background(), lo4, lo4); err != nil {
			t.Fatal(err)
		}
		dirWait(t, "parked for split", 5*time.Second, is(DirSplit, true))
		if !r.hub.Split(lo4, lo4) || !r.hub.SplitFallen(lo4, lo4) || r.hub.SetDir(lo4, lo4) {
			t.Fatal("not split for an emergency")
		}
		c, err := r.hub.DialSplit(context.Background(), lo4, lo4, 5*time.Second, r.half)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
		r.hub.EndSplit(lo4, lo4)
		if r.hub.Split(lo4, lo4) {
			t.Fatal("still split")
		}
		dirWait(t, "parked as before", 9*time.Second, is(dirFall, false))
	}
}

// Old links of a path on split that a filter kills: their users are taken off
// them although the path's split links answer.
func TestL105OldWaySilent(t *testing.T) {
	m, _, _ := newV2Manager(nil, 1, 48, true)
	m.splitTurn = func(p string, split bool) (bool, bool) { return p == "i1>k1" && !split, p == "i1>k1" }
	now := ctrlNow()
	set := func(ml *managedLink, silent bool) {
		ml.mtr.peerSeen.Store(true)
		ml.mtr.lastRd.Store(now - int64(100*time.Millisecond))
		ml.mtr.lastWr.Store(now - int64(50*time.Millisecond))
		if silent {
			ml.mtr.lastRd.Store(now - int64(6*time.Second))
			ml.mtr.pendSince.Store(now - int64(5*time.Second))
		}
	}
	var old []*managedLink
	for range 3 {
		ml := turnLink(m, "i1>k1", false, 5)
		set(ml, true)
		old = append(old, ml)
		ml = turnLink(m, "i1>k1", false, 5)
		ml.mtr.split = true
		set(ml, false)
		set(turnLink(m, "i2>k1", false, 5), false)
	}
	m.mu.Lock()
	got := m.rescueSilentSetLocked(now)
	m.mu.Unlock()
	if len(got) != len(old) || !got[old[0].link] {
		t.Fatalf("%d of %d dead old links are left", len(got), len(old))
	}
}
