package engine

import (
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// l526 HS2_L526_LITEFAST (default off; the Iran edge; no wire change).
//
// l525: on unequal paths (v4 60 ms one way, v6 37 ms) the light probe's p50
// was 121 ms against a best-path floor of 74 ms. HEDGEFAST (l508f) moves a
// light conn's hedge sub to the best path, but the first sub, placed by the
// plain pick (pickWait -> b327 pickListFP, then l480/l499), lands on the
// paths in proportion to their links, so most first subs ride the slow v4
// paths and the request waits for that path (the hedge only helps when it
// is set up in time and the exit answers on it).
//
// With the key on, a new conn's first sub (light plane) that the plain pick
// put on a path slower than the best path (the same HEDGEFAST view and test:
// base RTT over the best's by more than hfRel AND hfAbsMs; the best path is
// never cut or lowered) is moved to the best path by the plane pick narrowed
// to that path's links (class order intact: cut, pressed / burst cap,
// waiting, light before heavy) — unless the best path already holds its
// light-conn cap: the share of recent new conns whose first sub landed
// there (EWMA over the decisions, weight 1/lfWin) is at or over
// lfCapMul x its share of the links (at most lfCapMax). So the fast path
// takes at most ~2x its LB share of new conns and never all of them.
// Equal paths: nothing is slower than the best by the test, nothing moves.
// Heavy and bulk placement is untouched (joins, stripes, bulk plane).
var l526LiteFast = envBoolDefault("HS2_L526_LITEFAST", false)

// Tunables (vars for tests).
var (
	lfCapMul = 2.0
	lfCapMax = 0.75
	lfWin    = 64.0
)

var lfStat struct {
	moved, same, notSlower, capped, noLink, noView atomic.Uint64
}

// lfShare is the EWMA of "this new conn's first sub is on the best path".
var lfShare struct {
	mu   sync.Mutex
	best string
	v    float64
}

var lfLogOnce sync.Once

func lfLogStart() {
	lfLogOnce.Do(func() {
		go func() {
			var last [6]uint64
			for range time.Tick(30 * time.Second) {
				s := &lfStat
				c := [6]uint64{s.moved.Load(), s.same.Load(), s.notSlower.Load(), s.capped.Load(), s.noLink.Load(), s.noView.Load()}
				if c != last {
					last = c
					lfShare.mu.Lock()
					sh := lfShare.v
					lfShare.mu.Unlock()
					log.Printf("l526 litefast: first on best path=%d (already best %d, not slower %d, capped %d, no link %d, no view %d) best share %.2f", c[0], c[1], c[2], c[3], c[4], c[5], sh)
				}
			}
		}()
	})
}

// lfNote records where a new conn's first sub landed (best or not).
func lfNote(best string, onBest bool) {
	x := 0.0
	if onBest {
		x = 1
	}
	lfShare.mu.Lock()
	if lfShare.best != best { // the best path changed: start its share over
		lfShare.best, lfShare.v = best, 0
	}
	lfShare.v += (x - lfShare.v) / lfWin
	lfShare.mu.Unlock()
}

// lfCapOK: the best path is under its light-conn cap.
func lfCapOK(v *hfView) bool {
	c := lfCapMul * v.share[v.best]
	if c > lfCapMax {
		c = lfCapMax
	}
	lfShare.mu.Lock()
	sh := lfShare.v
	if lfShare.best != v.best {
		sh = 0
	}
	lfShare.mu.Unlock()
	return sh < c
}

// l526FirstPick: the first sub's link l (release rel) of a light conn moves
// to the best path when its own is slower and the best path is under cap.
func (e *mconnEdge) l526FirstPick(p mPlane, avoid []any, l Link, rel func()) (Link, func()) {
	if !l526LiteFast || p != planeLight {
		return l, rel
	}
	lfLogStart()
	m := e.lm
	v := m.hf.Load()
	if v == nil || v.best == "" {
		lfStat.noView.Add(1)
		return l, rel
	}
	first := l508LinkPath(l)
	if first == v.best {
		lfStat.same.Add(1)
		lfNote(v.best, true)
		return l, rel
	}
	if r, ok := v.rtt[first]; first == "" || !ok || r <= v.bestRtt*(1+hfRel) || r <= v.bestRtt+hfAbsMs {
		lfStat.notSlower.Add(1)
		lfNote(v.best, false)
		return l, rel
	}
	if !lfCapOK(v) {
		lfStat.capped.Add(1)
		lfNote(v.best, false)
		return l, rel
	}
	failed := e.failed
	pool := m.exitInfo.Load()
	m.mu.Lock()
	ml := m.pickPlaneTiers(planeLight, avoid, pool, func(ml *managedLink) bool {
		return mlPath(ml) == v.best && !m.steerCutNewLocked(ml) && !slices.Contains(failed, ml.link)
	})
	if ml == nil {
		m.mu.Unlock()
		lfStat.noLink.Add(1)
		lfNote(v.best, false)
		return l, rel
	}
	m.placeLocked(ml)
	m.mu.Unlock()
	nl, nrel := ml.link, m.releaseFor(ml)
	if !zduPickOK(nl, nrel, avoid) { // ZDU generation pin (zdu_pin.go); nrel already run
		lfStat.noLink.Add(1)
		lfNote(v.best, false)
		return l, rel
	}
	rel()
	lfStat.moved.Add(1)
	lfNote(v.best, true)
	return nl, nrel
}
