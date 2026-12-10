package engine

import (
	"log"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// l508f HS2_L508_HEDGEFAST (rc15p8: default on, =0 off; the Iran edge; no wire change).
//
// l508e: a light connection's latency is set by the faster of its first sub
// and its hedge sub (HEDGE3/8: the request rides both, the exit answers on
// both while the conn is light, i.e. its first hedge3Bytes). The hedge sub
// went to "another link" by the plain plane pick, so with the first sub on a
// slow IPv4 path (120 ms) only 8-15 % of hedges landed on the fast IPv6 path
// (75 ms): probes 124 ms instead of 98 ms.
//
// With the key on, when the first sub sits on a path whose base RTT (median
// of its links' tcp min_rtt, read at each steer tick) is over the best
// path's by more than hfRel AND hfAbsMs, the hedge sub is placed on the best
// path — by the same plane pick (class order intact: cut, pressed / burst
// cap, light before heavy), only narrowed to that path's links. The best
// path is never a cut path nor one the dialing side lowered (reported factor
// under hfMinFactor). No link free there: the plain pick, as before. The
// hedge only carries the early window, so no download moves.
var lbHedgeFast = envBoolDefault("HS2_L508_HEDGEFAST", true) // rc15p8: on (l508g/l514 verdicts)

// Tunables (vars for tests).
var (
	hfRel       = 0.25
	hfAbsMs     = 20.0
	hfMinFactor = 0.9
)

// hfView is the last tick's per-path base RTTs and the best path.
type hfView struct {
	rtt     map[string]float64 // path -> median min_rtt, ms
	best    string
	bestRtt float64
	share   map[string]float64 // l526 LITEFAST: path -> share of the links noted this tick
}

var hfStat struct {
	moved, same, notSlower, noLink, noView atomic.Uint64
}

var hfLogOnce sync.Once

func hfLogStart() {
	hfLogOnce.Do(func() {
		go func() {
			var last [5]uint64
			for range time.Tick(30 * time.Second) {
				s := &hfStat
				c := [5]uint64{s.moved.Load(), s.same.Load(), s.notSlower.Load(), s.noLink.Load(), s.noView.Load()}
				if c != last {
					last = c
					log.Printf("l508f hedgefast: hedge on best path=%d (first already best %d, not slower %d, no link %d, no view %d)", c[0], c[1], c[2], c[3], c[4])
				}
			}
		}()
	})
}

// hfNote collects a link's min_rtt for its path (steer note). Caller holds m.mu.
func (st *lbSteerState) hfNote(path string, o *linkObs) {
	if !lbHedgeFast || !o.tsOK || o.ts.minRttUs == 0 {
		return
	}
	if st.hfBases == nil {
		st.hfBases = map[string][]float64{}
	}
	st.hfBases[path] = append(st.hfBases[path], float64(o.ts.minRttUs)/1000)
}

// hfTickLocked publishes the per-path medians and the best path (steer
// tick). Caller holds m.mu for writing.
func (m *LinkManager) hfTickLocked() {
	st := m.steer
	if !lbHedgeFast || st == nil || len(st.hfBases) == 0 {
		return
	}
	v := &hfView{rtt: make(map[string]float64, len(st.hfBases)), share: make(map[string]float64, len(st.hfBases))}
	tot := 0
	for _, b := range st.hfBases {
		tot += len(b)
	}
	for p, b := range st.hfBases {
		v.share[p] = float64(len(b)) / float64(tot)
		sort.Float64s(b)
		r := b[len(b)/2]
		v.rtt[p] = r
		if !hfPathOK(st, p) {
			continue
		}
		if v.best == "" || r < v.bestRtt {
			v.best, v.bestRtt = p, r
		}
	}
	st.hfBases = nil
	m.hf.Store(v)
	hfLogStart()
}

// hfPathOK: a path the hedge may be moved to (not cut, not lowered).
func hfPathOK(st *lbSteerState, p string) bool {
	if !st.active {
		return true
	}
	if st.repCut[p] {
		return false
	}
	if f, ok := st.repFactor[p]; ok && f < hfMinFactor {
		return false
	}
	return true
}

// hfTarget is the path the hedge of a conn whose first sub is on first
// should take ("" none: the plain pick).
func (m *LinkManager) hfTarget(first string) string {
	v := m.hf.Load()
	if v == nil || v.best == "" {
		hfStat.noView.Add(1)
		return ""
	}
	if first == "" || first == v.best {
		hfStat.same.Add(1)
		return ""
	}
	r, ok := v.rtt[first]
	if !ok || r <= v.bestRtt*(1+hfRel) || r <= v.bestRtt+hfAbsMs {
		hfStat.notSlower.Add(1)
		return ""
	}
	return v.best
}

// l508HFFirst records the first sub's path (open, under e.mu).
func (e *mconnEdge) l508HFFirst(l Link) {
	if lbHedgeFast {
		p := l508LinkPath(l)
		e.hfFirst.Store(&p)
	}
}

// l508HedgePick is the join pick of open / openNoLock: a hedge sub of a
// conn whose first sub is on a slow path goes to the best path.
func (e *mconnEdge) l508HedgePick(hedge bool, p mPlane, avoid []any) (Link, func(), bool) {
	if !lbHedgeFast || !hedge || p != planeLight {
		return e.lm.pickPlaneCall(p, avoid)
	}
	var first string
	if f := e.hfFirst.Load(); f != nil {
		first = *f
	}
	target := e.lm.hfTarget(first)
	if target == "" {
		return e.lm.pickPlaneCall(p, avoid)
	}
	m := e.lm
	pool := m.exitInfo.Load()
	m.mu.Lock()
	ml := m.pickPlaneTiers(planeLight, avoid, pool, func(ml *managedLink) bool {
		return mlPath(ml) == target && !m.steerCutNewLocked(ml)
	})
	if ml == nil {
		m.mu.Unlock()
		hfStat.noLink.Add(1)
		return e.lm.pickPlaneCall(p, avoid)
	}
	m.placeLocked(ml)
	m.mu.Unlock()
	l, rel := ml.link, m.releaseFor(ml)
	if !zduPickOK(l, rel, avoid) { // ZDU generation pin (zdu_pin.go)
		return e.lm.pickPlaneCall(p, avoid)
	}
	hfStat.moved.Add(1)
	return l, rel, true
}

// l508LinkPath is a link's path key (its meter's; "" unknown).
func l508LinkPath(l Link) string {
	if l == nil {
		return ""
	}
	if mtr := linkMeterOf(l); mtr != nil {
		return mtr.path
	}
	return ""
}
