package engine

import (
	"math"
	"math/rand/v2"
	"testing"
	"time"
)

// upLossRun drives the edge's steering tick every 2 s for d with the given
// upload loss per path (1000 segments a tick each) and a fresh report that
// calls every path clean (the exit sees only the download).
func upLossRun(m *LinkManager, now *time.Time, d time.Duration, up map[string]float64) {
	rep := map[string]repPath{}
	for k := range up {
		rep[k] = repPath{100 / float64(len(up)), 1, 0.003, false}
	}
	for t := time.Duration(0); t < d; t += 2 * time.Second {
		*now = now.Add(2 * time.Second)
		edgeReport(m, rep)
		m.mu.Lock()
		m.steer.rep.At = *now
		st := m.steer
		st.upRt, st.upSegs = map[string]uint64{}, map[string]uint64{}
		for k, l := range up {
			st.upSegs[k] = 1000
			st.upRt[k] = uint64(l * 1000)
		}
		m.steerTickLocked(*now, 2*time.Second)
		m.mu.Unlock()
	}
}

func withUpLoss(t *testing.T, on bool) {
	t.Helper()
	o := lbUpLoss
	lbUpLoss = on
	t.Cleanup(func() { lbUpLoss = o })
}

func TestUpLossCutsUploadOnlyPath(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	m, ls := pathLinks("a>x", "a>x", "b>x", "b>x", "c>x", "c>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	clean := map[string]float64{"a>x": 0.003, "b>x": 0.003, "c>x": 0.004}
	upLossRun(m, &now, 20*time.Second, clean)
	m.mu.RLock()
	if m.steer.repCut["a>x"] || m.steer.repFactor["a>x"] != 1 {
		t.Fatalf("clean: a cut=%v factor %.2f", m.steer.repCut["a>x"], m.steer.repFactor["a>x"])
	}
	m.mu.RUnlock()
	// a loses 3 % of its uploads only: cut within lb2CutRuns readings (5 s each)
	lossy := map[string]float64{"a>x": 0.03 + 0.005, "b>x": 0.003, "c>x": 0.004}
	upLossRun(m, &now, 12*time.Second, lossy)
	m.mu.RLock()
	st := m.steer
	if !st.repCut["a>x"] || st.repFactor["a>x"] > lb2SteerFloor+1e-9 || st.repShare["a>x"] > 2 {
		t.Fatalf("upload-lossy a not cut: cut=%v factor %.2f share %.1f (%s)", st.repCut["a>x"], st.repFactor["a>x"], st.repShare["a>x"], st.up)
	}
	if st.repCut["b>x"] || st.repFactor["b>x"] != 1 {
		t.Fatalf("clean b touched: cut=%v factor %.2f", st.repCut["b>x"], st.repFactor["b>x"])
	}
	if st.repLoss["a>x"] < 0.02 {
		t.Fatalf("a's loss for the draw %.3f, want the upload loss", st.repLoss["a>x"])
	}
	m.mu.RUnlock()
	// new connections avoid it
	onA := 0
	for i := 0; i < 1000; i++ {
		l, rel, ok := m.Pick()
		if !ok {
			t.Fatal("no pick")
		}
		if linkIndex(ls, l) < 2 {
			onA++
		}
		rel()
		m.mu.Lock()
		for _, ml := range m.links {
			ml.picks, ml.pickHist = 0, [pickWindow - 1]int{}
			ml.fpPicks.Store(0) // HS2_LM_FASTPICK: placements on the fast path count here (curPicks)
		}
		m.mu.Unlock()
	}
	if onA > 1000/15 {
		t.Fatalf("cut path got %d of 1000 new connections", onA)
	}
	// recovery: clean again — not at once (the hold), then step by step
	upLossRun(m, &now, 20*time.Second, clean)
	if !m.steer.up.judge.p["a>x"].cut {
		t.Fatal("recovered within 20 s: no hold")
	}
	start := now
	for i := 0; i < 120 && m.steer.up.judge.p["a>x"].cut; i++ {
		upLossRun(m, &now, 2*time.Second, clean)
	}
	if q := m.steer.up.judge.p["a>x"]; q.cut || q.factor >= 1 {
		t.Fatalf("after %s: cut=%v factor %.2f (want recovering, not full)", now.Sub(start), q.cut, q.factor)
	}
	upLossRun(m, &now, 60*time.Second, clean)
	if f := m.steer.repFactor["a>x"]; f != 1 {
		t.Fatalf("not back to full after a minute clean: %.2f", f)
	}
}

// Off: the same upload loss changes nothing (the report alone steers).
func TestUpLossOffIgnoresUpload(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, false)
	m, _ := pathLinks("a>x", "a>x", "b>x", "b>x", "c>x", "c>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	upLossRun(m, &now, 40*time.Second, map[string]float64{"a>x": 0.05, "b>x": 0.003, "c>x": 0.003})
	if m.steer.up != nil || m.steer.repCut["a>x"] || m.steer.repFactor["a>x"] != 1 {
		t.Fatalf("off: a cut=%v factor %.2f", m.steer.repCut["a>x"], m.steer.repFactor["a>x"])
	}
}

// Loss every path shares (Iran's own uplink, a full queue at the edge) is no
// path's fault: nothing is lowered. Neither is a path whose loss is under the
// relative bar (2x the best + 1 point).
func TestUpLossSharedOrMildNotCut(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	for name, up := range map[string]map[string]float64{
		"shared": {"a>x": 0.05, "b>x": 0.045, "c>x": 0.055},
		"mild":   {"a>x": 0.025, "b>x": 0.003, "c>x": 0.004},
		"rel":    {"a>x": 0.035, "b>x": 0.02, "c>x": 0.018},
	} {
		m, _ := pathLinks("a>x", "a>x", "b>x", "b>x", "c>x", "c>x")
		m.steer = newSteerState()
		now := time.Unix(1000, 0)
		upLossRun(m, &now, 60*time.Second, up)
		for k := range up {
			if m.steer.repCut[k] {
				t.Fatalf("%s: %s cut (%s)", name, k, m.steer.up)
			}
		}
		if name == "shared" {
			for k := range up {
				if f := m.steer.repFactor[k]; f != 1 {
					t.Fatalf("shared: %s factor %.2f, want shares as set", k, f)
				}
			}
		}
	}
}

// Too few upload segments: no reading, no verdict (a quiet path is not judged
// on a handful of retransmits).
func TestUpLossNeedsSegments(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	m, _ := pathLinks("a>x", "b>x", "c>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	for i := 0; i < 30; i++ {
		now = now.Add(2 * time.Second)
		edgeReport(m, map[string]repPath{"a>x": {33, 1, 0.003, false}, "b>x": {33, 1, 0.003, false}, "c>x": {33, 1, 0.003, false}})
		m.mu.Lock()
		m.steer.rep.At = now
		m.steer.upRt = map[string]uint64{"a>x": 10, "b>x": 0, "c>x": 0}
		m.steer.upSegs = map[string]uint64{"a>x": 40, "b>x": 40, "c>x": 40} // 80-120 a 5 s reading
		m.steerTickLocked(now, 2*time.Second)
		m.mu.Unlock()
	}
	if m.steer.repCut["a>x"] || m.steer.repFactor["a>x"] != 1 {
		t.Fatalf("judged on %d segments: cut=%v factor %.2f", 80, m.steer.repCut["a>x"], m.steer.repFactor["a>x"])
	}
}

// More than half of the paths lossy together (one clean path beside them):
// no cut, every weight stays 1, also when they turn lossy one after another
// and some were cut already; the last lossy one alone is judged again.
func TestUpLossCommonNoCut(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	paths := []string{"a>x", "b>x", "c>x", "d>x", "e>y"}
	m, _ := pathLinks(paths...)
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	up := map[string]float64{"a>x": 0.003, "b>x": 0.003, "c>x": 0.003, "d>x": 0.003, "e>y": 0}
	same := func(when string) {
		t.Helper()
		for _, k := range paths {
			if m.steer.repCut[k] || m.steer.repFactor[k] != 1 || m.steer.repShare[k] != 20 || m.steer.repLoss[k] != 0.003 {
				t.Fatalf("%s: %s cut=%v factor %.2f share %.1f loss %.3f (%s)", when, k, m.steer.repCut[k], m.steer.repFactor[k], m.steer.repShare[k], m.steer.repLoss[k], m.steer.up)
			}
		}
	}
	upLossRun(m, &now, 20*time.Second, up)
	up["a>x"], up["b>x"] = 0.10, 0.10
	upLossRun(m, &now, 30*time.Second, up)
	if !m.steer.up.judge.p["a>x"].cut || m.steer.repFactor["a>x"] >= 0.5 {
		t.Fatalf("two of five lossy: not lowered (%s)", m.steer.up)
	}
	up["c>x"], up["d>x"] = 0.14, 0.06
	upLossRun(m, &now, 6*time.Second, up)
	for i := 0; i < 60; i++ {
		upLossRun(m, &now, 2*time.Second, up)
		same("common")
	}
	up["b>x"], up["c>x"], up["d>x"] = 0.003, 0.003, 0.003
	upLossRun(m, &now, 60*time.Second, up)
	if !m.steer.repCut["a>x"] || m.steer.repFactor["b>x"] != 1 {
		t.Fatalf("a alone after the common loss: not cut (%s)", m.steer.up)
	}
}

// The verdicts never raise a path over lbUpCapX times its configured share,
// download verdicts of the exit included.
func TestUpLossConcentrationCap(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	for name, c := range map[string]struct {
		n, up, dn int // paths, upload-lossy ones, ones the exit already cut
	}{"2/1": {2, 1, 0}, "5/2": {5, 2, 0}, "9/1": {9, 1, 0}, "9/4": {9, 4, 0}, "9/2+3": {9, 2, 3}, "9/2+6": {9, 2, 6}} {
		u := newUpState(func(string, ...any) {})
		set, share, factor, loss, cut := map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]float64{}, map[string]bool{}
		tot := 0.0
		for i := 0; i < c.n; i++ {
			k := string(rune('a'+i)) + ">x"
			q := u.judge.path(k)
			q.have = true
			set[k], share[k], factor[k] = 10, 10, 1
			if i < c.up {
				q.cut, q.factor = true, lb2SteerFloor
			} else if i < c.up+c.dn {
				share[k], factor[k], cut[k] = 1, 0.1, true
			}
			tot += share[k]
		}
		before := 10 / tot
		u.fold(set, share, factor, loss, cut)
		tot = 0
		for _, s := range share {
			tot += s
		}
		lim := max(lbUpCapX/float64(c.n), before) // the exit's own verdicts are its business
		if got := share[string(rune('a'+c.n-1))+">x"] / tot; got > lim+1e-9 {
			t.Errorf("%s: a clean path at %.3f of the share, cap %.3f", name, got, lim)
		}
		if name == "9/1" && (factor["a>x"] != lb2SteerFloor || !cut["a>x"]) {
			t.Errorf("9/1: factor %.2f cut %v: a lone bad path is cut in full", factor["a>x"], cut["a>x"])
		}
	}
}

// A cut path with little traffic left is read on summed segments, and once
// clean it is back at full weight within a minute, a second time too.
func TestUpLossQuickReturn(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	o := lbFastRecover
	lbFastRecover = true
	t.Cleanup(func() { lbFastRecover = o })
	m, _ := pathLinks("a>x", "b>x", "c>x", "d>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	run := func(d time.Duration, l float64) {
		for t0 := now; now.Sub(t0) < d; {
			now = now.Add(2 * time.Second)
			rep := map[string]repPath{}
			for _, k := range []string{"a>x", "b>x", "c>x", "d>x"} {
				rep[k] = repPath{25, 1, 0.003, false}
			}
			edgeReport(m, rep)
			m.mu.Lock()
			st := m.steer
			st.rep.At = now
			n := uint64(1000)
			if st.up != nil && st.up.judge.p["a>x"] != nil && st.up.judge.p["a>x"].cut {
				n = 25 // 75 segments a reading: under lb2MinSegs
			}
			st.upSegs = map[string]uint64{"a>x": n, "b>x": 1000, "c>x": 1000, "d>x": 1000}
			st.upRt = map[string]uint64{"a>x": uint64(l * float64(n)), "b>x": 3, "c>x": 3, "d>x": 3}
			m.steerTickLocked(now, 2*time.Second)
			m.mu.Unlock()
		}
	}
	run(20*time.Second, 0)
	for round := 0; round < 2; round++ {
		run(100*time.Second, 0.12)
		if q := m.steer.up.judge.p["a>x"]; !q.cut || !q.uncutAt.IsZero() && now.Sub(q.uncutAt) < 90*time.Second {
			t.Fatalf("round %d: still lossy, but reopened %s ago (%s)", round, now.Sub(q.uncutAt), m.steer.up)
		}
		run(60*time.Second, 0)
		if round == 1 { // cut again: a clean minute first
			if !m.steer.repCut["a>x"] {
				t.Fatalf("round 1: back within a minute (%s)", m.steer.up)
			}
			run(30*time.Second, 0)
		}
		if f := m.steer.repFactor["a>x"]; f != 1 || m.steer.repCut["a>x"] {
			t.Fatalf("round %d: %.2f after the clean time (%s)", round, f, m.steer.up)
		}
	}
}

// The second light sub: the only path off both IPs of the first sub is cut
// for its upload — the sub goes to another Iran IP instead; with the key off
// (or the path clean) CALLDIV is as before.
func TestUpLossSecondSubOffCutPath(t *testing.T) {
	withAuto2(t)
	withL517(t, true)
	for _, on := range []bool{false, true} {
		withUpLoss(t, on)
		m, ls := pathLinks("a>x", "a>x", "b>x", "b>x", "c>x", "c>x", "v>y", "v>y")
		m.steer = newSteerState()
		now := time.Unix(1000, 0)
		up := map[string]float64{"a>x": 0.003, "b>x": 0.003, "c>x": 0.003, "v>y": 0.003}
		share := func() (onV, onA int) {
			for i := 0; i < 1000; i++ {
				l, rel, ok := m.pickPlaneCall(planeLight, l517Avoid(Link(ls[0])))
				if !ok {
					t.Fatal("no pick")
				}
				switch k := linkIndex(ls, l); {
				case k >= 6:
					onV++
				case k < 2:
					onA++
				}
				rel()
				m.mu.Lock()
				for _, ml := range m.links {
					ml.picks, ml.pickHist = 0, [pickWindow - 1]int{}
					ml.fpPicks.Store(0)
				}
				m.mu.Unlock()
			}
			return
		}
		upLossRun(m, &now, 20*time.Second, up)
		if v, _ := share(); v != 1000 {
			t.Fatalf("on=%v clean: %d of 1000 second subs on the path apart, want all", on, v)
		}
		up["v>y"] = 0.12
		upLossRun(m, &now, 20*time.Second, up)
		v, a := share()
		if a != 0 {
			t.Fatalf("on=%v: %d second subs on the first sub's Iran IP", on, a)
		}
		if !on && v != 1000 || on && v > 120 {
			t.Fatalf("on=%v v lossy: %d of 1000 second subs on it", on, v)
		}
	}
}

// A thinned path so quiet that nothing can be read (tou31a48 "one": reopened
// by the probe, then stuck at 0.05 for good): while it still loses it is cut
// again by the probe's own readings, once clean it climbs back.
func TestUpLossQuietPathNotStuck(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	o := lbFastRecover
	lbFastRecover = true
	t.Cleanup(func() { lbFastRecover = o })
	m, _ := pathLinks("a>x", "b>x", "c>x", "d>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	run := func(d time.Duration, l float64) {
		for t0 := now; now.Sub(t0) < d; {
			now = now.Add(2 * time.Second)
			rep := map[string]repPath{}
			for _, k := range []string{"a>x", "b>x", "c>x", "d>x"} {
				rep[k] = repPath{25, 1, 0.003, false}
			}
			edgeReport(m, rep)
			m.mu.Lock()
			st := m.steer
			st.rep.At = now
			n := uint64(1000)
			if st.up != nil && st.up.judge.p["a>x"] != nil {
				if f := st.up.judge.p["a>x"].factor; f < 0.2 {
					n = 1
				} else {
					n = uint64(1000 * f)
				}
			}
			st.upSegs = map[string]uint64{"a>x": n, "b>x": 1000, "c>x": 1000, "d>x": 1000}
			st.upRt = map[string]uint64{"a>x": uint64(l * float64(n)), "b>x": 3, "c>x": 3, "d>x": 3}
			m.steerTickLocked(now, 2*time.Second)
			m.mu.Unlock()
		}
	}
	run(20*time.Second, 0)
	run(30*time.Second, 0.12)
	high := 0
	for i := 0; i < 150; i++ { // five more minutes of loss
		run(2*time.Second, 0.12)
		if m.steer.up.judge.p["a>x"].factor > 0.3 {
			high++
		}
	}
	if high > 15 {
		t.Fatalf("still lossy: over 0.3 of its weight for %d of 150 ticks", high)
	}
	run(200*time.Second, 0)
	if f := m.steer.repFactor["a>x"]; f != 1 {
		t.Fatalf("stuck at %.2f after 200 s clean (%s)", f, m.steer.up)
	}
}

// A path cut for its upload alone still takes download stripes, while the
// Iran sender keeps upload chunks off it; once the exit cuts it too it is cut
// for both.
func TestUpLossOnlyKeepsDownloadStripes(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	o := lbStripeSteer
	lbStripeSteer = true
	t.Cleanup(func() { lbStripeSteer = o })
	m, _ := pathLinks("a>x", "a>x", "a>x", "b>x", "c>x", "d>x")
	m.steer = newSteerState()
	now := time.Unix(1000, 0)
	up := map[string]float64{"a>x": 0.12, "b>x": 0.003, "c>x": 0.003, "d>x": 0.003}
	upLossRun(m, &now, 30*time.Second, up)
	if !m.steer.repCut["a>x"] {
		t.Fatalf("a not cut (%s)", m.steer.up)
	}
	for i, ml := range m.links {
		if m.stripeCutLocked(ml) {
			t.Fatalf("link %d refused to a download stripe", i)
		}
		if got := ml.mtr.steerCut.Load(); got != (i < 3) {
			t.Fatalf("link %d: upload chunks kept off = %v", i, got)
		}
	}
	rep := map[string]repPath{"a>x": {3, 0.1, 0.1, true}, "b>x": {32, 1, 0, false}, "c>x": {32, 1, 0, false}, "d>x": {33, 1, 0, false}}
	now = now.Add(2 * time.Second)
	edgeReport(m, rep)
	m.mu.Lock()
	m.steer.rep.At = now
	m.steerTickLocked(now, 2*time.Second)
	m.mu.Unlock()
	if !m.stripeCutLocked(m.links[0]) {
		t.Fatal("cut by the exit too: still taken by download stripes")
	}
}

// Several paths turning lossy in one reading wait one reading before any is
// lowered; a path alone does not.
func TestUpLossWaitsWhenSeveralTurn(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	const ok = 0.003
	set := func(bad ...string) map[string]float64 {
		up := map[string]float64{"a>x": ok, "b>x": ok, "c>x": ok, "d>x": ok, "e>x": ok, "f>x": ok}
		for _, k := range bad {
			up[k] = 0.12
		}
		return up
	}
	// first returns when a path was first lowered and first cut after the loss began
	first := func(m *LinkManager, now *time.Time, up map[string]float64) (low, cut time.Duration) {
		for d := 2 * time.Second; d <= 40*time.Second; d += 2 * time.Second {
			upLossRun(m, now, 2*time.Second, up)
			for _, q := range m.steer.up.judge.p {
				if low == 0 && q.factor < 1 {
					low = d
				}
				if cut == 0 && q.cut {
					cut = d
				}
			}
		}
		return
	}
	start := func() (*LinkManager, *time.Time) {
		m, _ := pathLinks("a>x", "b>x", "c>x", "d>x", "e>x", "f>x")
		m.steer = newSteerState()
		now := time.Unix(1000, 0)
		upLossRun(m, &now, 20*time.Second, set())
		return m, &now
	}
	m, now := start()
	low1, cut1 := first(m, now, set("a>x"))
	if low1 == 0 || cut1 == 0 || cut1 > 15*time.Second {
		t.Fatalf("one path: lowered after %v, cut after %v", low1, cut1)
	}
	m, now = start()
	low2, cut2 := first(m, now, set("a>x", "b>x"))
	if low2 <= low1 || low2 > low1+8*time.Second || cut2 == 0 {
		t.Fatalf("two paths: lowered after %v (one: %v), cut after %v", low2, low1, cut2)
	}
	// a minority in the first reading, all of them in the next: never lowered
	m, now = start()
	for !m.steer.up.waited {
		upLossRun(m, now, 2*time.Second, set("a>x", "b>x", "c>x"))
	}
	if low, cut := first(m, now, set("a>x", "b>x", "c>x", "d>x", "e>x", "f>x")); low != 0 || cut != 0 {
		t.Fatalf("common loss: lowered after %v, cut after %v", low, cut)
	}
}

// NewUserPct leaves the download stripes' subs out; NewPct counts every pick.
func TestViewNewUserPct(t *testing.T) {
	v := newPathView(false)
	now := time.Unix(1000, 0)
	v.now = func() time.Time { return now }
	k1, k2 := new(int), new(int)
	defs := []LBPathView(nil) // each link's path gets a row, in link order
	ls := func(p1, s1, p2, s2 uint64) []pathLink {
		return []pathLink{{key: k1, path: "a", local: "a", picks: p1, stripeDl: s1}, {key: k2, path: "b", local: "b", picks: p2, stripeDl: s2}}
	}
	v.build(defs, ls(0, 0, 0, 0))
	now = now.Add(10 * time.Second)
	rows, _ := v.build(defs, ls(30, 25, 50, 5))
	if len(rows) != 2 || rows[0].NewPct == nil || *rows[0].NewPct != 37.5 || rows[0].NewUserPct == nil || *rows[0].NewUserPct != 10 || *rows[1].NewUserPct != 90 {
		t.Fatalf("rows %+v", rows)
	}
}

// Upload loss that comes and goes every 20-60 s (stage 50: up to 11 weight
// changes in 5 minutes): at most 6 in any 5 minutes. The memory goes after 10
// clean minutes.
func TestUpLossFlapCalm(t *testing.T) {
	withAuto2(t)
	withUpLoss(t, true)
	o := lbFastRecover
	lbFastRecover = true
	t.Cleanup(func() { lbFastRecover = o })
	const ok = 0.0005
	hist := map[int]int{}
	defer func() { t.Logf("worst 5 minutes per seed: %v", hist) }()
	for seed := range uint64(60) {
		rd := rand.New(rand.NewPCG(seed, 51))
		m, _ := pathLinks("a>x", "b>x", "c>x", "d>x")
		m.steer = newSteerState()
		now := time.Unix(1000, 0)
		var ch []time.Time
		last := 1.0
		run := func(d time.Duration, l float64) {
			for t0 := now; now.Sub(t0) < d; {
				// the path carries what its weight gives it, a few segments when cut
				now = now.Add(2 * time.Second)
				rep, n := map[string]repPath{}, uint64(1000)
				for _, k := range []string{"a>x", "b>x", "c>x", "d>x"} {
					rep[k] = repPath{25, 1, 0.003, false}
				}
				edgeReport(m, rep)
				m.mu.Lock()
				st := m.steer
				st.rep.At = now
				if st.up != nil && st.up.judge.p["a>x"] != nil {
					n = uint64(max(20+float64(rd.IntN(20)), 1000*st.up.judge.p["a>x"].factor))
				}
				bad := uint64(0)
				for range n {
					if rd.Float64() < l {
						bad++
					}
				}
				st.upSegs = map[string]uint64{"a>x": n, "b>x": 1000, "c>x": 1000, "d>x": 1000}
				st.upRt = map[string]uint64{"a>x": bad, "b>x": 1, "c>x": 1, "d>x": 1}
				m.steerTickLocked(now, 2*time.Second)
				m.mu.Unlock()
				if f := m.steer.up.judge.p["a>x"].factor; math.Abs(f-last) >= 0.05 {
					ch, last = append(ch, now), f
				}
			}
		}
		run(20*time.Second, ok)
		lv := []float64{0, 0.04, 0.10, 0.17}
		for cur, end := 0, now.Add(15*time.Minute); now.Before(end); {
			cur = (cur + 1 + rd.IntN(3)) % 4
			run(time.Duration(20+rd.IntN(41))*time.Second, lv[cur])
		}
		worst := 0
		defer func() { hist[worst]++ }()
		for i := range ch {
			n := 0
			for _, x := range ch[i:] {
				if x.Sub(ch[i]) < 5*time.Minute {
					n++
				}
			}
			worst = max(worst, n)
			if n > 6 {
				t.Errorf("seed %d: %d weight changes in 5 minutes", seed, n)
				break
			}
		}
		run(3*time.Minute, ok)
		if f := m.steer.repFactor["a>x"]; f != 1 {
			t.Fatalf("seed %d: stuck at %.2f after 3 clean minutes (%s)", seed, f, m.steer.up)
		}
		run(11*time.Minute, ok)
		run(30*time.Second, 0.12)
		if q := m.steer.up.judge.p["a>x"]; !q.cut || q.hold > lb2Hold {
			t.Fatalf("seed %d: after 10 clean minutes: cut %v hold %s, want a first cut", seed, q.cut, q.hold)
		}
	}
}

// پیش‌فرض خاموش (مرحلهٔ ۵۶)، =1 روشن.
func TestUpLossDefaultOff(t *testing.T) {
	t.Cleanup(loadEnvKeys) // پس از برگشتن متغیر: ترتیب Cleanup وارونه است
	for _, c := range []struct {
		v    string
		want bool
	}{{"", false}, {"0", false}, {"1", true}} {
		t.Setenv("HS2_LB_UPLOSS", c.v)
		if loadEnvKeys(); lbUpLoss != c.want {
			t.Fatalf("HS2_LB_UPLOSS=%q: %v", c.v, lbUpLoss)
		}
	}
}

// p62: the thinned path's links are the only unpressed ones (upDivPick put
// the second subs on the others): a new connection the draw gave to another
// path must not land there; drawn, thinned but lifted, or not thinned, it may.
func TestUpLossThinPathNotTakenForPressure(t *testing.T) {
	withAuto2(t)
	o, ol := lbUpThinLast, b327PickList.Load()
	t.Cleanup(func() { lbUpThinLast = o; b327PickList.Store(ol) })
	const v = "v>y"
	for _, c := range []struct {
		name                    string
		fix, thin, lifted, drew bool
		pressed                 bool
		wantV                   bool
	}{
		{"off: the stage 56 fault", false, true, false, false, true, true},
		{"on", true, true, false, false, true, false},
		{"on, others free", true, true, false, false, false, false},
		{"on, drawn", true, true, false, true, true, true},
		{"on, lifted", true, true, true, false, true, true},
		{"on, not thinned by the upload judge", true, false, false, false, true, true},
	} {
		for _, how := range []string{"scan", "list", "plane"} {
			lbUpThinLast = c.fix
			b327PickList.Store(how == "list")
			m, _ := pathLinks("a>x", "a>x", "b>x", "b>x", v, v)
			for _, ml := range m.links[:4] {
				ml.pressed = c.pressed
			}
			st := newSteerState()
			st.active, st.up = true, newUpState(func(string, ...any) {})
			st.repShare = map[string]float64{"a>x": 50, "b>x": 50, v: 0}
			if c.drew {
				st.repShare = map[string]float64{"a>x": 0, "b>x": 0, v: 1e6}
			}
			st.repFactor = map[string]float64{"a>x": 1, "b>x": 1, v: 0.05}
			st.repCut, st.repLoss = map[string]bool{}, map[string]float64{v: 0.08}
			if c.thin {
				st.up.eff = map[string]float64{v: 0.05}
			}
			st.up.lifted = c.lifted
			m.steer = st
			m.mu.Lock()
			m.b327FacTickLocked()
			m.steerGen.Add(1)
			n := 0
			for range 200 {
				var ml *managedLink
				switch how {
				case "scan":
					ml, _ = m.pickLockedFP(0)
				case "list":
					ml, _, _ = m.pickListFP()
				case "plane":
					if c.drew {
						continue // a light sub is never drawn to a path this low
					}
					ml, _ = m.pickPlaneTiersFP(planeLight, nil, nil, nil)
				}
				if ml == nil {
					t.Fatalf("%s/%s: no pick", c.name, how)
				}
				if mlPath(ml) == v {
					n++
				}
			}
			m.mu.Unlock()
			if how == "plane" && c.drew {
				continue
			}
			if got := n > 50; got != c.wantV || !c.wantV && n > 5 {
				t.Errorf("%s/%s: %d of 200 on the thinned path, want it=%v", c.name, how, n, c.wantV)
			}
		}
	}
}
