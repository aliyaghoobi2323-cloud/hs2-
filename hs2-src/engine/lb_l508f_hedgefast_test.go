package engine

import "testing"

func withHedgeFast(t *testing.T, hf, _ bool) {
	t.Helper()
	o := lbHedgeFast
	lbHedgeFast = hf
	t.Cleanup(func() { lbHedgeFast = o })
}

// hfPool: 12 links on 3 IPv4 paths and 4 on the IPv6 one, perLink 8, the
// dialing side reporting v6Share % for the IPv6 path (l508's spPool).
func hfPool(v6Share float64) (*LinkManager, []*mcLink) {
	var paths []string
	for _, p := range []string{"a>x", "b>x", "c>x", "d6>x6"} {
		for i := 0; i < 4; i++ {
			paths = append(paths, p)
		}
	}
	m, ls := pathLinks(paths...)
	m.perLink = 8
	st := newSteerState()
	st.active = true
	r := (100 - v6Share) / 3
	st.repShare = map[string]float64{"a>x": r, "b>x": r, "c>x": r, "d6>x6": v6Share}
	st.repFactor = map[string]float64{"a>x": 1, "b>x": 1, "c>x": 1, "d6>x6": 1}
	st.repLoss = map[string]float64{"a>x": 0.001, "b>x": 0.001, "c>x": 0.001, "d6>x6": 0.001}
	m.steer = st
	m.steerGen.Add(1)
	return m, ls
}

func hfPoolView(m *LinkManager) {
	m.hf.Store(&hfView{rtt: map[string]float64{"a>x": 120, "b>x": 121, "c>x": 119, "d6>x6": 75}, best: "d6>x6", bestRtt: 75})
}

// The target: the best path only for a first sub on a clearly slower one.
func TestL508HedgeFastTarget(t *testing.T) {
	withHedgeFast(t, true, false)
	m, _ := hfPool(35)
	hfPoolView(m)
	if g := m.hfTarget("a>x"); g != "d6>x6" {
		t.Fatalf("slow first: %q", g)
	}
	if g := m.hfTarget("d6>x6"); g != "" {
		t.Fatalf("first on best: %q", g)
	}
	if g := m.hfTarget(""); g != "" {
		t.Fatalf("unknown first: %q", g)
	}
	m.hf.Store(&hfView{rtt: map[string]float64{"a>x": 85, "d6>x6": 75}, best: "d6>x6", bestRtt: 75})
	if g := m.hfTarget("a>x"); g != "" {
		t.Fatalf("10 ms slower is not slower: %q", g)
	}
}

// The tick: medians per path; a cut or lowered path is never the best.
func TestL508HedgeFastTick(t *testing.T) {
	withHedgeFast(t, true, false)
	m, _ := hfPool(35)
	m.steer.repCut = map[string]bool{}
	fill := func() {
		m.steer.hfBases = map[string][]float64{"a>x": {120, 118, 300}, "b>x": {121}, "c>x": {119}, "d6>x6": {75, 76, 74}}
	}
	fill()
	m.hfTickLocked()
	if v := m.hf.Load(); v.best != "d6>x6" || v.rtt["a>x"] != 120 || v.bestRtt != 75 {
		t.Fatalf("view %+v", v)
	}
	m.steer.repCut["d6>x6"] = true
	fill()
	m.hfTickLocked()
	if v := m.hf.Load(); v.best == "d6>x6" {
		t.Fatal("cut path chosen as best")
	}
	m.steer.repCut["d6>x6"] = false
	m.steer.repFactor["d6>x6"] = 0.5
	fill()
	m.hfTickLocked()
	if v := m.hf.Load(); v.best == "d6>x6" {
		t.Fatal("lowered path chosen as best")
	}
}

// The hedge of a conn whose first sub is on IPv4 lands on the IPv6 path;
// key off (or no hedge): the plain pick.
func TestL508HedgeFastPick(t *testing.T) {
	run := func(on, hedge bool) (v6, all int) {
		withHedgeFast(t, on, false)
		m, ls := hfPool(35)
		hfPoolView(m)
		for i := 0; i < 40; i++ {
			e := &mconnEdge{lm: m}
			p := "a>x"
			e.hfFirst.Store(&p)
			l, _, ok := e.l508HedgePick(hedge, planeLight, nil)
			if !ok {
				t.Fatal("no link")
			}
			if linkIndex(ls, l) >= 12 {
				v6++
			}
			all++
		}
		return
	}
	v, n := run(true, true)
	off, _ := run(false, true)
	nh, _ := run(true, false)
	t.Logf("hedge on IPv6: on %d/%d, key off %d/%d, not a hedge %d/%d", v, n, off, n, nh, n)
	if v != n || off >= n/2 || nh >= n/2 {
		t.Fatalf("on %d off %d nohedge %d of %d", v, off, nh, n)
	}
}
