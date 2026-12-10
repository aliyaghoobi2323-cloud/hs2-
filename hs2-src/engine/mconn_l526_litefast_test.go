package engine

import "testing"

func withLiteFast(t *testing.T, on bool) {
	t.Helper()
	o := l526LiteFast
	l526LiteFast = on
	lfShare.mu.Lock()
	lfShare.best, lfShare.v = "", 0
	lfShare.mu.Unlock()
	t.Cleanup(func() { l526LiteFast = o })
}

// A new light conn's first sub on a slow IPv4 path moves to the IPv6 path
// until the IPv6 path holds lfCapMul x its link share of the new conns;
// key off, a bulk open, equal paths or a first already on the best: kept.
func TestL526LiteFastFirst(t *testing.T) {
	withHedgeFast(t, true, false)
	run := func(on bool, p mPlane, view *hfView, from int) (moved, rels, n int) {
		withLiteFast(t, on)
		m, ls := hfPool(25)
		m.hf.Store(view)
		for i := 0; i < 400; i++ {
			e := &mconnEdge{lm: m}
			l, rel := e.l526FirstPick(p, nil, ls[from], func() { rels++ })
			if l != ls[from] {
				moved++
				if linkIndex(ls, l) < 12 {
					t.Fatalf("moved to a non-best link %d", linkIndex(ls, l))
				}
				rel()
			}
			n++
		}
		return
	}
	slow := &hfView{rtt: map[string]float64{"a>x": 120, "b>x": 121, "c>x": 119, "d6>x6": 75}, best: "d6>x6", bestRtt: 75,
		share: map[string]float64{"a>x": 0.25, "b>x": 0.25, "c>x": 0.25, "d6>x6": 0.25}}
	mv, rels, n := run(true, planeLight, slow, 0)
	t.Logf("slow first: moved %d/%d (cap %.2f)", mv, n, lfCapMul*0.25)
	// every decision here is from a slow path: the EWMA settles at the cap (0.5)
	if mv < n*35/100 || mv > n*60/100 {
		t.Fatalf("moved %d of %d, want ~50%%", mv, n)
	}
	if rels != mv { // the old link's release ran once per move (the new one by the caller)
		t.Fatalf("rels %d moved %d", rels, mv)
	}
	if mv, _, _ := run(false, planeLight, slow, 0); mv != 0 {
		t.Fatalf("key off moved %d", mv)
	}
	if mv, _, _ := run(true, planeBulk, slow, 0); mv != 0 {
		t.Fatalf("bulk moved %d", mv)
	}
	if mv, _, _ := run(true, planeLight, slow, 12); mv != 0 {
		t.Fatalf("first on best moved %d", mv)
	}
	eq := &hfView{rtt: map[string]float64{"a>x": 76, "b>x": 75, "c>x": 77, "d6>x6": 74}, best: "d6>x6", bestRtt: 74,
		share: map[string]float64{"a>x": 0.25, "b>x": 0.25, "c>x": 0.25, "d6>x6": 0.25}}
	if mv, _, _ := run(true, planeLight, eq, 0); mv != 0 {
		t.Fatalf("equal paths moved %d", mv)
	}
	// a tiny best path (5 % of links) takes at most ~10 % of the new conns
	tiny := &hfView{rtt: slow.rtt, best: "d6>x6", bestRtt: 75, share: map[string]float64{"a>x": 0.95, "d6>x6": 0.05}}
	if mv, _, n := run(true, planeLight, tiny, 0); mv > n*15/100 {
		t.Fatalf("tiny best path took %d of %d", mv, n)
	}
}

// The tick publishes each path's share of the links noted.
func TestL526LiteFastShare(t *testing.T) {
	withHedgeFast(t, true, false)
	m, _ := hfPool(25)
	m.steer.hfBases = map[string][]float64{"a>x": {120, 118, 119}, "d6>x6": {75}}
	m.hfTickLocked()
	if v := m.hf.Load(); v.share["a>x"] != 0.75 || v.share["d6>x6"] != 0.25 {
		t.Fatalf("share %+v", v.share)
	}
}
