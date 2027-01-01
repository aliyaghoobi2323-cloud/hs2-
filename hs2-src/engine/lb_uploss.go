package engine

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

// up148: HS2_LB_UPLOSS (edge; loadEnvKeys; off, =1 on: stage 56) — a path that
// loses packets only in the upload direction (Iran -> kharej) is lowered or
// cut for new connections like a path with download loss.
//
// In reverse the exit (kharej) dials and runs the judge (adapt2) on its own
// TCP_INFO: the loss of what it sends, the download. The edge steers new
// connections by the exit's report alone (steerTickLocked: the report
// replaces the edge's own readings), so an upload-only loss never reached a
// verdict: the path kept its full share and every user drawn onto it got a
// poor upload.
//
// The edge is the sender of the upload: its tunnel sockets' TCP_INFO
// (retransmits / segments out, already counted per path in note as upRt /
// upSegs) is the sender's truth for the upload, the same measure the exit
// uses for the download. With the key on the edge keeps a second judge, fed
// with those upload counts only, summed over lb2QualEvery (5 s, the exit's
// reading cadence) so its readings are as large as the exit's and the same
// rules apply unchanged: bad = over lb2CutLoss AND over 2x the best path's
// reading + 1 point (loss every path shares — Iran's own uplink — is no
// path's fault), cut after lb2CutRuns bad readings, the hold, okBar and the
// flap doubling for recovery, step-up lb2RiseStep a reading, "all paths
// lossy" keeps the shares. Its applied weight then multiplies the report's
// share and factor for the path, its cut joins the report's cut, and its
// smoothed loss raises the report's loss (mediocre), before anything reads
// them (the draw, light picks, cut-path keepers, rescue, HS2_LB_CUT_NONEW).
// No wire change: an exit of any version.
//
// p48 (stage 44), after stage 42's NO-GO (upload crowded onto one path when
// several lost together):
//   - common loss: while more than half of the paths read lossy together
//     (upCommon) nothing is lowered or cut and what was is given back at once
//     — exactly the steering without the key;
//   - concentration cap: the verdicts together never raise another path over
//     lbUpCapX times its configured share, download verdicts of the exit
//     included (lift); a lifted path is only thinned, not marked cut;
//   - quicker return: a cut path's few segments are summed until they make a
//     reading (upMinCut), the weight climbs lbUpRise a clean reading and
//     without the flap ramp;
//   - calm return after a repeated cut (stage 51): a loss that comes and goes
//     every 20-60 s moved a path's weight up to 11 times in 5 minutes. The
//     first cut returns as before; a path cut again within lb2FlapWin (10 min)
//     of its last return comes back only after 60 s of clean readings without
//     a break, 120 s from the third cut on (the judge's own doubling, capped
//     at lbUpHoldMax), and in that time its weight has three levels only and
//     rises only after such a clean run (upCalmTargets). A path that gives no
//     readings is still probed (lb2Quiet, upAccMax);
//   - the second light sub: CALLDIV (mconn_l517_calldiv.go) takes the path off
//     both IPs of the first sub even when it is cut, so the only path with its
//     own kharej IP (IPv6) kept ~48 % of the new subs; upDivPick thins it by
//     its weight and takes another Iran IP instead;
//   - downloads (stage 48): a path cut for its upload alone still takes
//     download stripes (only). HS2_LB_STRIPE_STEER refused every stripe open
//     while the free links were on it; when it came back the held stripes
//     asked for links at once, the pool grew by ~8 new (cold, cwnd 10-30)
//     links on every path, and the first upload on each took ~580 ms
//     instead of ~190.
//
// Client-side loss is never counted: the readings are the tunnel sockets'
// own retransmits between the two servers. A user's loss on its way to the
// edge is the user's TCP's business — the tunnel only carries what arrived.
var lbUpLoss bool

// lbUpState is the edge's upload judge (HS2_LB_UPLOSS).
type lbUpState struct {
	judge   *q2Judge
	rt      map[string]uint64 // upload retransmits / segments since the last reading
	segs    map[string]uint64
	readAt  time.Time
	applied map[string]float64 // last logged weight per path (for the log)

	lv      map[string]float64   // each path's latest upload reading (upCommon)
	lvAt    map[string]time.Time // ... and when it was taken
	common  bool                 // more than half of the paths lossy together: no verdicts
	calm    int                  // readings in a row without it
	accFrom map[string]time.Time // a cut path's counts are summed since
	eff     map[string]float64   // weights under 1 in force this tick (after lift); nil: none
	only    map[string]bool      // paths cut by this judge alone: their download is clean
	clean   map[string]time.Time // since when every reading of the path is under the recovery bar
	relapse map[string]bool      // lowered again, not cut, within lb2FlapWin of its return
	waited  bool                 // the one reading's wait before several paths go down is spent
	lifted  bool                 // the concentration cap held verdicts back (for the log)
}

const (
	lbUpCapX    = 1.5             // no path over this many times its configured share by the verdicts
	lbUpRise    = 0.5             // weight a clean reading gives back
	lbUpProbe   = 0.25            // ... without a clean reading behind it (a probe)
	lbUpHoldMax = 2 * time.Minute // clean time a path cut again and again needs
	lbUpRelapse = time.Minute     // ... and one lowered again, not cut, soon after its return
	lbUpMinStep = 0.15            // a smaller change of a thinned path's weight is not made
	upMinCut    = 60              // segments a cut path's reading needs
	upAccMax    = 30 * time.Second
	upLevelKeep = time.Minute // a path not cut and not read this long has no say in upCommon
	upCalmRuns  = 3
)

// lbUpDivKept counts second subs kept off a thinned path (upDivPick).
var lbUpDivKept atomic.Uint64

func newUpState(logf func(string, ...any)) *lbUpState {
	u := &lbUpState{
		judge: newQ2Judge(lb2SteerFloor, "Iran", "Kharej", func(f string, a ...any) {
			logf(strings.Replace(f, "lb auto2:", "lb auto2 upload:", 1), a...)
		}),
		rt: map[string]uint64{}, segs: map[string]uint64{}, applied: map[string]float64{},
		lv: map[string]float64{}, lvAt: map[string]time.Time{}, accFrom: map[string]time.Time{},
		clean: map[string]time.Time{}, relapse: map[string]bool{},
	}
	u.judge.rise = func(k string) float64 {
		if q := u.judge.p[k]; q != nil && q.okRuns == 0 {
			return lbUpProbe
		}
		return lbUpRise
	}
	return u
}

// upCommon updates the common-loss state from this reading and reports it. A
// path shares the loss when its latest reading is over lb2OKLoss and over a
// quarter of the worst path's: beside one path at 15 % others at 2 % do not.
func (u *lbUpState) upCommon(now time.Time, alive map[string]bool, rs map[string]q2Reading) bool {
	for p, r := range rs {
		u.lv[p], u.lvAt[p] = r.loss, now
	}
	worst := 0.0
	for p, l := range u.lv {
		q := u.judge.p[p]
		if !alive[p] || now.Sub(u.lvAt[p]) > upLevelKeep && !(q != nil && q.cut) {
			delete(u.lv, p)
			delete(u.lvAt, p)
			continue
		}
		worst = math.Max(worst, l)
	}
	n := 0
	for _, l := range u.lv {
		if l > math.Max(lb2OKLoss, worst/4) {
			n++
		}
	}
	switch on := len(u.lv) >= 2 && 2*n > len(u.lv); {
	case on:
		u.calm = 0
		if !u.common {
			u.common = true
			u.judge.log("lb auto2: common loss on %d of %d paths (worst %.1f%%): no path lowered or cut", n, len(u.lv), 100*worst)
			// what was lowered is given back; judged afresh afterwards
			old := u.judge.p
			u.judge.p, u.judge.verdicts, u.applied = map[string]*q2Path{}, map[string]string{}, map[string]float64{}
			u.relapse = map[string]bool{}
			for p := range alive {
				q := u.judge.path(p)
				if o := old[p]; o != nil { // earlier cuts are remembered (upRecent)
					if q.hold, q.uncutAt = o.hold, o.uncutAt; o.cut {
						q.uncutAt = now
					}
				}
			}
		}
	case u.common:
		if u.calm++; u.calm >= upCalmRuns {
			u.common, u.calm = false, 0
			u.judge.log("lb auto2: common loss over (%d of %d paths lossy): paths judged again", n, len(u.lv))
		}
	}
	return u.common
}

// upWait (p49) reports that this reading is not judged: two or more paths not
// yet lowered turned lossy in it. When a loss all paths share begins, the
// first reading may show it on a minority only (stage 48: 5 of 8), and their
// weights went down for the 6 s until upCommon saw the rest. One reading's
// wait, once until fewer than two such paths are left; a path alone is
// judged at once.
func (u *lbUpState) upWait(rs map[string]q2Reading) bool {
	worst := 0.0
	for _, l := range u.lv {
		worst = math.Max(worst, l)
	}
	n := 0
	for p, r := range rs {
		if q := u.judge.p[p]; (q == nil || !q.cut && q.factor >= 1) && r.loss > math.Max(lb2OKLoss, worst/4) {
			n++
		}
	}
	if n < 2 {
		u.waited = false
		return false
	}
	if u.waited {
		return false
	}
	u.waited = true
	u.judge.log("lb auto2: loss on %d paths at once (worst %.1f%%): one reading's wait before any is lowered", n, 100*worst)
	return true
}

// upRecent: q came back from a cut within the last lb2FlapWin.
func upRecent(q *q2Path, now time.Time) bool {
	return !q.uncutAt.IsZero() && now.Sub(q.uncutAt) < lb2FlapWin
}

// cleanRuns notes since when each path's readings are all under the recovery
// bar. A path cut again starts over at a reading that is not.
func (u *lbUpState) cleanRuns(now time.Time, rs map[string]q2Reading) {
	bar := u.judge.okBar()
	for k, r := range rs {
		if r.loss >= bar {
			delete(u.clean, k)
			if q := u.judge.p[k]; q != nil && q.cut && q.hold > lb2Hold {
				q.okSince = time.Time{}
			}
		} else if u.clean[k].IsZero() {
			u.clean[k] = now
		}
	}
	for k := range u.clean {
		if u.judge.p[k] == nil {
			delete(u.clean, k)
		}
	}
}

// upCalmTargets keeps a thinned path's weight from moving with every reading.
// Any path: no change under lbUpMinStep. A path back from a cut within
// lb2FlapWin: three levels (the floor, half, full), and up only after a clean
// run — the hold of its last cut, lbUpRelapse when it was lowered since. A
// path without a reading (have false) is not held.
func (u *lbUpState) upCalmTargets(now time.Time) {
	for k, q := range u.judge.p {
		if q.cut || !q.have || u.judge.allBad {
			if q.cut {
				delete(u.relapse, k)
			}
			continue
		}
		if upRecent(q, now) {
			switch {
			case q.target < 0.35:
				q.target = u.judge.floor
			case q.target < 0.75:
				q.target = 0.5
			default:
				q.target = 1
			}
			if q.target < q.factor {
				u.relapse[k] = true
			} else if q.target > q.factor {
				need := recoverHold(q)
				if u.relapse[k] {
					need = max(need, lbUpRelapse)
				}
				if c := u.clean[k]; c.IsZero() || now.Sub(c) < need {
					q.target = q.factor
				}
			}
		} else if q.target < 1 && q.target > u.judge.floor && math.Abs(q.target-q.factor) < lbUpMinStep {
			q.target = q.factor
		}
		if q.factor >= 1 && q.target >= 1 {
			delete(u.relapse, k)
		}
	}
	for k := range u.relapse {
		if u.judge.p[k] == nil {
			delete(u.relapse, k)
		}
	}
}

// add sums one tick's upload counts.
func (u *lbUpState) add(rt, segs map[string]uint64) {
	for p, n := range segs {
		u.segs[p] += n
		u.rt[p] += rt[p]
	}
}

// tick judges the summed counts once lb2QualEvery has passed since the last
// reading (paths with fewer than lb2MinSegs segments: no reading). alive is
// the set of live paths.
func (u *lbUpState) tick(now time.Time, alive map[string]bool) {
	u.judge.forget(alive)
	for p := range alive {
		u.judge.path(p)
	}
	if u.readAt.IsZero() {
		u.readAt = now
	}
	dt := now.Sub(u.readAt)
	if dt < lb2QualEvery {
		return
	}
	rs := map[string]q2Reading{}
	rt, segs := map[string]uint64{}, map[string]uint64{}
	for p, n := range u.segs {
		if !alive[p] {
			delete(u.accFrom, p)
			continue
		}
		cut := u.judge.p[p].cut || u.judge.p[p].factor < 1 // a thinned path has little traffic too
		if n >= lb2MinSegs || cut && n >= upMinCut {
			rs[p] = q2Reading{loss: float64(u.rt[p]) / float64(n), segs: n}
			delete(u.accFrom, p)
			continue
		}
		if !cut {
			delete(u.accFrom, p)
			continue
		}
		if u.accFrom[p].IsZero() {
			u.accFrom[p] = u.readAt
		}
		if now.Sub(u.accFrom[p]) < upAccMax {
			rt[p], segs[p] = u.rt[p], n // too few yet: summed on
		} else {
			delete(u.accFrom, p)
		}
	}
	u.rt, u.segs, u.readAt = rt, segs, now
	if u.upCommon(now, alive, rs) {
		return
	}
	if u.upWait(rs) {
		return
	}
	u.cleanRuns(now, rs)
	u.judge.update(now, dt, rs)
	for k, q := range u.judge.p {
		q.hold = min(q.hold, lbUpHoldMax)
		if q.cut && q.hold > lb2Hold { // cut again: clean since the first clean reading, not since the smoothed loss is
			q.okSince = u.clean[k]
		}
		q.ramp = 0 // lbUpRise paces the return
		if q.have && !q.cut && q.factor < 1 && now.Sub(q.lastRead) >= upAccMax {
			// Reopened to probe, but too thin to be read: its old smoothed loss
			// must not hold it down for ever. Unread, it climbs lb2RiseStep a
			// tick until it carries enough for a reading.
			q.have, q.bad = false, 0
		}
	}
	u.judge.targets()
	u.upCalmTargets(now)
	u.judge.stepEdge()
	for k, q := range u.judge.p {
		if old, ok := u.applied[k]; !ok || math.Abs(old-q.factor) >= 0.05 {
			if ok || q.factor < 1 {
				u.judge.log("lb auto2: path %s weight %.2f (%s)", k, q.factor, q.reason)
			}
			u.applied[k] = q.factor
		}
	}
	for k := range u.applied {
		if _, ok := u.judge.p[k]; !ok {
			delete(u.applied, k)
		}
	}
}

// fold applies the upload verdicts to the report's per-path maps (the
// steering's one source of truth). Only paths the report covers. set: the
// configured weights (any scale).
func (u *lbUpState) fold(set, share, factor, loss map[string]float64, cut map[string]bool) {
	u.eff, u.only = nil, nil
	if u.common {
		return
	}
	lift := u.lift(set, share)
	if l := lift > 0; l != u.lifted {
		u.lifted = l
		if l {
			u.judge.log("lb auto2: concentration cap: weights lifted by %.2f (no path over %.1fx its set share)", lift, lbUpCapX)
		} else {
			u.judge.log("lb auto2: concentration cap: off")
		}
	}
	for k, q := range u.judge.p {
		if _, ok := share[k]; !ok || q.factor >= 1 && !q.cut {
			continue
		}
		f := q.factor + lift*(1-q.factor)
		if f >= 1 {
			continue
		}
		if u.eff == nil {
			u.eff = map[string]float64{}
		}
		u.eff[k] = f
		share[k] *= f
		factor[k] *= f
		if lift == 0 { // a lifted path still has to carry its part: neither cut nor held as lossy
			loss[k] = math.Max(loss[k], q.ewma)
			if q.cut {
				if !cut[k] {
					if u.only == nil {
						u.only = map[string]bool{}
					}
					u.only[k] = true
				}
				cut[k] = true
			}
		}
	}
}

// p62 (HS2_P62_THINLAST, on with HS2_LB_UPLOSS; =0 off): a path the upload
// judge holds under half its weight, and this pick did not draw, ranks after
// every other path even when their links are pressed.
//
// Stage 56: with the key on, downloads started while IPv6 lost 20 % both ways
// stalled up to 40 s, none with it off. pickKey compares pressed before the
// drawn path. upDivPick moves the second light subs off the thinned path onto
// the others, so theirs were the links at the burst cap and the thinned
// path's the only unpressed ones: new connections went there against the
// draw, until the exit's own cut put it last (steerCutNewLocked). A download
// left on one lossy sub stays under the stripe's growth rate and never leaves.
//
// The path keeps its drawn share, so it is still read. While the
// concentration cap lifts the verdicts it is not held last (it has to carry
// its part). Caller holds m.mu.
var lbUpThinLast = envBoolDefault("HS2_P62_THINLAST", true)

// lbUpThinHeld counts links ranked last by it (upthin in the l517 log line).
var lbUpThinHeld atomic.Uint64

func (m *LinkManager) upThinLastLocked(ml *managedLink, rank uint8) bool {
	if rank != 2 || !lbUpThinLast || m.steer == nil || !m.steer.active || m.steer.up == nil || m.steer.up.lifted {
		return false
	}
	if _, thin := m.steer.up.eff[mlPath(ml)]; !thin {
		return false
	}
	lbUpThinHeld.Add(1)
	return true
}

// upDivLogPart is lbUpDivKept for the l517 log line ("" with the key off).
func upDivLogPart() string {
	if !lbUpLoss {
		return ""
	}
	return fmt.Sprintf(" updiv %d upthin %d", lbUpDivKept.Load(), lbUpThinHeld.Load())
}

// lift is how far (0..1) every verdict's weight is raised toward 1 so that no
// path gets over lbUpCapX times its configured share. The most a path can
// gain is Σset / Σ(share in force) on the scale where an untouched path's
// share is its set weight.
func (u *lbUpState) lift(set, share map[string]float64) float64 {
	tot, kept, off, top := 0.0, 0.0, 0.0, 0.0
	for k, s := range share {
		w := set[k]
		if w <= 0 {
			w = s
		}
		tot += w
		f := 1.0
		if q := u.judge.p[k]; q != nil {
			f = q.factor
		}
		kept += s * f
		off += s * (1 - f)
		if w > 0 {
			top = math.Max(top, s*f/w)
		}
	}
	if off <= 1e-9 || tot <= 0 {
		return 0
	}
	return math.Min(1, math.Max(0, (tot*top/lbUpCapX-kept)/off))
}

// upDivPick is l517Pick's choice while the upload judge holds a path down:
// each such path is left out with probability 1 - its weight, then off both
// IPs of the live subs, then off their Iran IPs. ok=false: nothing left out,
// or no such link — the usual choice.
func (m *LinkManager) upDivPick(avoid []any, mk *l517DivMark, pick func([]any) (Link, func(), bool)) (Link, func(), bool) {
	m.mu.RLock()
	var out map[string]bool
	if m.steer != nil && m.steer.active && m.steer.up != nil {
		for p, f := range m.steer.up.eff {
			if rand.Float64() >= f {
				if out == nil {
					out = map[string]bool{}
				}
				out[p] = true
			}
		}
	}
	if out == nil {
		m.mu.RUnlock()
		return nil, nil, false
	}
	var lists [2][]any
	for i, both := range [2]bool{true, false} {
		w := m.l517WidenLocked(avoid, mk, both)
		if w == nil {
			break
		}
		for _, ml := range m.links {
			if out[mlPath(ml)] {
				w = append(w, avoidKey(ml.link))
			}
		}
		ax := newAvoidIndex(w)
		if slices.ContainsFunc(m.links, func(ml *managedLink) bool { return !ax.has(ml.link) }) {
			lists[i] = w
		}
	}
	m.mu.RUnlock()
	for _, w := range lists {
		if w == nil || m.l579DarkStep(w, avoid) {
			continue
		}
		if l, rel, ok := pick(w); ok {
			lbUpDivKept.Add(1)
			return l, rel, true
		}
	}
	return nil, nil, false
}

// String is the upload judge's state per path (logs, tests).
func (u *lbUpState) String() string {
	s := ""
	for k, q := range u.judge.p {
		s += fmt.Sprintf("%s:%.2f/%v/%.1f%% ", k, q.factor, q.cut, 100*q.ewma)
	}
	return s
}
