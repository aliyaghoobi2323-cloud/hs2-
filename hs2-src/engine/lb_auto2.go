package engine

import (
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Multipath LB, fast auto (HS2_LB_AUTO2=1, off by default).
//
// The auto of lb_auto.go reads quality every 30 s, smooths it by halves, moves
// ≤5 share points a step and never below half a path's share, and rebalances
// by one idle link a minute: on the main tunnel users stayed for many minutes
// on paths resending 7% while others resent 0.3%. With the key on, both
// servers judge the paths the same way (q2Judge) and act on it, each with
// what it controls:
//
//   - The DIALING side (the kharej exit in reverse) places the links: a
//     reading every lb2QualEvery (5 s), loss smoothed fast toward worse and
//     slowly toward better; a path over lb2CutLoss in lb2CutRuns readings
//     running is cut to lb2Floor of its share at once (no step limit down;
//     up stays limited), others follow their goodness ratio to the best path
//     (no 0.5 floor), no path over lb2CapX × its configured share, and up to
//     lb2DrainBatch idle links a round leave the paths over their share while
//     the pool is whole (lb2DrainPerMin a minute at most).
//   - The EDGE (Iran) places the users: new user connections and mconn subs
//     go to a path in proportion to its weight (a cut path lb2SteerFloor), so
//     they avoid a bad path the moment it is judged, while the connections
//     already on it finish naturally. On a cut path only lb2Keep links take
//     new connections at all; the others empty and the exit retires them.
//     Light subs go to the best paths only.
//
// IP verdicts. A path is a (local IP, remote IP) pair. When every path of one
// IP (a row or column of the Iran × kharej matrix, two paths or more) resends
// over lb2CutLoss in the same reading while some other path does not, it is
// that IP: all its paths are cut at the first reading, not the second.
//
// Recovery. A cut path keeps its links (≥2 on the dialing side) and is read
// all the time; once its smoothed loss has stayed under lb2OKLoss for the
// hold (lb2Hold, doubled for each cut within lb2FlapWin of the last recovery,
// up to lb2HoldMax), the cut is lifted and it climbs back step by step. A cut
// path that gives no reading for lb2Quiet is lifted after its hold all the
// same (a probe): bad, it is cut again within two readings.
//
// If every path with a reading is lossy, nothing is cut: the shares are the
// configured ones (no path is better to move to).

var (
	lbAuto2 bool // loadEnvKeys
	// lbSteer: the edge's steering; follows HS2_LB_AUTO2 unless
	// HS2_LB_STEER says otherwise (lab ablation).
	lbSteer bool // loadEnvKeys
)

func envBoolDefault(k string, def bool) bool {
	switch os.Getenv(k) {
	case "1":
		return true
	case "0":
		return false
	}
	return def
}

// Tunables (vars for tests).
var (
	lb2QualEvery   = 5 * time.Second
	lb2RebalEvery  = 10 * time.Second
	lb2Floor       = 0.1  // dialing side: a cut path's factor (of its share)
	lb2SteerFloor  = 0.05 // edge: a cut path's weight for new connections
	lb2CutLoss     = 0.03
	lb2CutRuns     = 2
	lb2OKLoss      = 0.015
	lb2Hold        = 30 * time.Second
	lb2HoldMax     = 5 * time.Minute
	lb2FlapWin     = 10 * time.Minute
	lb2Quiet       = 30 * time.Second
	lb2Dead        = 0.75 // goodness ratio at or above which a path is as good as the best (0.9% vs 0.4% loss: 0.83 — the load moved onto a path raises its loss a little; that must not push it back)
	lb2CapX        = 3.0
	lb2RiseStep    = 0.1 // edge: weight a reading may rise
	lb2DrainBatch  = 2
	lb2DrainPerMin = 12
	lb2Keep        = 2
	lb2MinSegs     = uint64(200) // segments a reading needs (per path, per direction)
	// Smoothing, per second: toward worse fast, toward better slowly.
	lb2AlphaUp   = 0.3
	lb2AlphaDown = 0.03
)

func init() {
	if v, err := strconv.ParseFloat(os.Getenv("HS2_LB_CAPX"), 64); err == nil && v >= 1 {
		lb2CapX = v
	}
	if lbSteer {
		lbAdvertEvery = lb2QualEvery // the edge reads the dialing side's report this often
	}
}

// q2Reading is one path's reading for a tick.
type q2Reading struct {
	loss    float64 // resent share
	queueMs float64
	fail    float64
	segs    uint64 // segments the reading counted (0: unknown; HS2_LB_REC_DEBUG)
	selfQ   bool   // HS2_LB_SELFQ: our own bytes crowd this path; its queue may not rise (lb_selfq81.go)
	silent  bool   // HS2_LB_SILENT: nothing acked over the window while data waited (lb_silent.go)
	noAck   bool   // HS2_LB_SILENT: its links were measured and none of their bytes was acked (lb_silent.go)
	ackOnly bool   // HS2_LB_SILENT: too few segments for a reading, but bytes acked (counts only after a silence)
}

// q2Path is one path's judged state.
type q2Path struct {
	ewma       float64
	queueMs    float64
	fail       float64
	have       bool
	raw        float64 // the latest reading
	segs       uint64  // its sample (0: unknown)
	bad        int     // readings running over lb2CutLoss
	cut        bool
	cutWhy     string
	cutAt      time.Time
	okSince    time.Time
	lastRead   time.Time
	hold       time.Duration
	uncutAt    time.Time
	okRuns     int         // HS2_LB_FAST_RECOVER: raw readings in a row under the bar
	fastResets int         // HS2_LB_FAST_RECOVER: smoothed-loss resets
	flap       q2Flap      // HS2_LB_FLAP_PEN
	overRuns   int         // HS2_LB_REC_CONFIRM: raw readings in a row at/over the bar while cut
	ramp       float64     // HS2_LB_REC_RAMP: cap on the target while climbing back (0: none; lb_ramp178.go)
	rampCuts   []time.Time // HS2_LB_REC_RAMP: cuts within lbFlapWin
	lowRuns    int         // HS2_LB_LOWER_EVID: readings in a row under the bar (lb_deadband178.go)
	lowAt      time.Time   // HS2_LB_LOWER_EVID: the reading lowRuns last counted
	fast       bool        // HS2_LB_FAST_VERDICT: the last reading was a clear degradation (lb_fastverdict.go)
	remCut     bool        // edge: the dialing side's latest report (≤ 20 s old) cuts this path (HS2_LB_EDGE_SYNC)
	factor     float64     // the edge's applied weight (the dialing side keeps its own)
	target     float64
	reason     string
	silentRuns int       // HS2_LB_SILENT: silent readings in a row (lb_silent.go)
	silentHeld bool      // HS2_LB_SILENT: a noAck reading was held silent in this silence (logged once)
	seeded     bool      // b438 HS2_ZDU_LBSEED: inherited from the old process, not read here yet (zdu_lbseed.go)
	seedUntil  time.Time // b438: when an unread inherited state falls back to "no reading yet"
}

// q2Judge judges a set of paths named "local>remote".
type q2Judge struct {
	p      map[string]*q2Path
	floor  float64
	localN string // what the local / remote IPs are, for the verdicts ("Iran", "kharej")
	remN   string
	allBad bool
	start  time.Time // first update (HS2_LB_START_GRACE_S)
	// verdicts: the IP-level verdicts of the last reading that had one, kept
	// while their paths stay cut.
	verdicts map[string]string // IP -> sentence
	log      func(string, ...any)
	// cutOut (nil: no TUN) is the tunnel's cut path set the judge publishes
	// into (HS2_LB_RESCUE_CUT_L3, l3_cutavoid.go); set by its owner.
	cutOut *l3CutSet
	// commonRuns: readings in a row HS2_LB_COMMON_GUARD held as a common cause (lb_common.go)
	commonRuns int
	// uncutAt: the last HS2_B337_UNCUT_DEBUG line (lb_fl337.go)
	uncutAt time.Time
	// rise: stepEdge's step up per path (nil: lb2RiseStep; lb_uploss.go)
	rise func(k string) float64
	// p61: path k waits for a data proof (HS2_P61_PROVE, lb_p61_prove.go)
	p61 func(k string) bool
}

func newQ2Judge(floor float64, localN, remN string, logf func(string, ...any)) *q2Judge {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &q2Judge{p: map[string]*q2Path{}, floor: floor, localN: localN, remN: remN, verdicts: map[string]string{}, log: logf}
}

func (j *q2Judge) path(k string) *q2Path {
	q := j.p[k]
	if q == nil {
		q = &q2Path{factor: 1, target: 1}
		j.p[k] = q
	}
	return q
}

// forget drops the paths not in keep.
func (j *q2Judge) forget(keep map[string]bool) {
	for k := range j.p {
		if !keep[k] {
			delete(j.p, k)
		}
	}
}

func q2Alpha(perSec float64, dt time.Duration) float64 {
	return 1 - math.Pow(1-perSec, math.Max(dt.Seconds(), 0.1))
}

// update folds one tick's readings (paths absent: no reading) and sets every
// known path's target factor and reason.
func (j *q2Judge) update(now time.Time, dt time.Duration, rs map[string]q2Reading) {
	rs = j.silentAckOnly(rs) // HS2_LB_SILENT (lb_silent.go): an acked-only reading counts only after a silence
	rs = j.silentHold(rs)    // HS2_LB_SILENT (lb_silent.go): a silent path recovers only on bytes acked
	rs = silentFilter(rs)    // HS2_LB_SILENT (lb_silent.go): silence counts only beside a normal reading
	if j.commonHold(rs) {
		// HS2_B337_UNCUT_DEBUG (lb_fl337.go)
		j.uncutDbg(now, rs, true)
		return // HS2_LB_COMMON_GUARD (lb_common.go): most paths jumped at once — not their fault
	}
	// A reading is "bad" over lb2CutLoss AND well above the best path read
	// this tick (2× + 1 point): loss every path shares (a full queue, the
	// whole border) is not one path's fault, and moving users would not help.
	best := math.Inf(1)
	for _, r := range rs {
		best = math.Min(best, r.loss)
	}
	isBad := func(l float64) bool {
		return l > lb2CutLoss && (len(rs) < 2 || l > 2*best+0.01)
	}
	okBar0 := j.okBar()
	for k, r := range rs {
		q := j.path(k)
		q.raw = r.loss
		dt := dt
		if j.silentFold(k, q, r, len(rs)-1) {
			q.have = false // the first normal reading after a silence: smoothing restarts from it
		}
		if q.have { // readings may come less often than the ticks (a quiet path, the report)
			dt = min(max(now.Sub(q.lastRead), dt), 10*time.Second)
		}
		if !q.have {
			q.ewma, q.queueMs = r.loss, r.queueMs
		} else {
			a := q2Alpha(lb2AlphaDown, dt)
			if r.loss > q.ewma {
				a = q2Alpha(lb2AlphaUp, dt)
			}
			q.ewma += a * (r.loss - q.ewma)
			a = q2Alpha(lb2AlphaDown, dt)
			if r.queueMs > q.queueMs {
				a = q2Alpha(lb2AlphaUp, dt)
			}
			if !r.selfQ || r.queueMs < q.queueMs {
				q.queueMs += a * (r.queueMs - q.queueMs)
			}
		}
		if fastRecoverFold(q, r.loss, okBar0, now) && q.fastResets == 1 {
			j.log("lb auto2: path %s fast recovery: raw loss %.1f%% under %.1f%% %d readings in a row — smoothed loss reset", k, 100*r.loss, 100*okBar0, q.okRuns)
		}
		q.fail, q.segs = r.fail, r.segs
		q.have, q.lastRead = true, now
		if isBad(r.loss) {
			q.bad++
		} else {
			q.bad = 0
		}
	}
	j.fastVerdicts(now, rs, isBad) // HS2_LB_FAST_VERDICT (lb_fastverdict.go)
	// IP verdicts (j.ipVerdicts): every path of one IP bad in this reading,
	// relative to the best IP, and not confounded by its partners.
	ipBad := map[string]string{}
	if j.start.IsZero() {
		j.start = now
	}
	graceOK := lbIPCutGrace <= 0 || now.Sub(j.start) >= lbIPCutGrace // HS2_LB_START_GRACE_S
	if graceOK && anyNotBad(rs, isBad) {
		ipBad = j.ipVerdicts(rs, isBad)
	}
	for ip, s := range ipBad {
		if j.verdicts[ip] == "" {
			j.log("lb auto2: %s — its paths are cut together", s)
		}
		j.verdicts[ip] = s
	}
	// Cuts and recoveries.
	okBar := j.okBar()
	for k, q := range j.p {
		if !q.have {
			continue
		}
		l, re := pathIPs(k)
		why := ""
		if s := ipBad[l]; s != "" {
			why = s
		} else if s := ipBad[re]; s != "" {
			why = s
		}
		relCut := why == "" && !j.allBad // the relative path rule alone (HS2_LB_FLAP_PEN)
		if !q.cut && (q.bad >= lb2CutRuns || why != "") {
			q.cut, q.cutAt, q.okSince, q.overRuns = true, now, time.Time{}, 0
			if why == "" && q.silentRuns > 0 {
				why = fmt.Sprintf("silent: nothing acked for %d readings", q.silentRuns)
			} else if why == "" {
				why = fmt.Sprintf("loss %.1f%%", 100*q.raw)
			}
			q.cutWhy = why
			rampNoteCut(q, now) // HS2_LB_REC_RAMP (lb_ramp178.go)
			if !q.uncutAt.IsZero() && now.Sub(q.uncutAt) < lb2FlapWin && q.hold > 0 {
				q.hold = min(2*q.hold, lb2HoldMax)
			} else {
				q.hold = lb2Hold
			}
			j.log("lb auto2: path %s cut (%s); recovery after %s under %.1f%%", k, why, fmtDur(recoverHold(q)), 100*okBar)
			if relCut {
				j.flapNoteCut(k, q, now) // HS2_LB_FLAP_PEN
			}
			continue
		}
		if !q.cut {
			rampAdvance(q, now, okBar) // HS2_LB_REC_RAMP (lb_ramp178.go)
			continue
		}
		hold := recoverHold(q)
		if q.flap.pen {
			hold = flapHold(q, now)
		}
		confirmOK := false
		hadOK := q.okSince
		if lbRecConfirm {
			if q.lastRead.Equal(now) {
				confirmOK = recConfirmStep(q, okBar, now, hold)
			}
		} else if q.ewma < okBar && q.lastRead.Equal(now) {
			if q.okSince.IsZero() {
				q.okSince = now
			}
		} else if q.lastRead.Equal(now) {
			q.okSince = time.Time{}
		}
		if lbRecDebug && q.lastRead.Equal(now) {
			ev := ""
			if !hadOK.IsZero() && q.okSince.IsZero() {
				ev = " OKSINCE-RESET"
			}
			ok := "-"
			if !q.okSince.IsZero() {
				ok = fmtDur(now.Sub(q.okSince))
			}
			j.log("lb recdbg: path %s cut %s raw %.2f%% segs %d ewma %.2f%% bar %.2f%% okFor %s hold %s okRuns %d overRuns %d%s", k, fmtDur(now.Sub(q.cutAt)), 100*q.raw, q.segs, 100*q.ewma, 100*okBar, ok, fmtDur(hold), q.okRuns, q.overRuns, ev)
		}
		quiet := now.Sub(q.lastRead) >= lb2Quiet && now.Sub(q.cutAt) >= hold
		if lbRecConfirm && confirmOK && q.ewma > q.raw {
			q.ewma = q.raw // a lone spike does not hold the recovered path's weight down
		}
		if j.p61Hold(k, q) {
			continue // HS2_P61_PROVE: silent until data passes both ways (lb_p61_prove.go)
		}
		if edgeSyncHolds(q) {
			continue // HS2_LB_EDGE_SYNC: the dialing side still cuts it (lb_edgesync.go)
		}
		if (!lbRecConfirm && !q.okSince.IsZero() && now.Sub(q.okSince) >= hold) || confirmOK || quiet {
			q.cut, q.uncutAt, q.bad, q.overRuns = false, now, 0, 0
			rampStart(q, j.floor) // HS2_LB_REC_RAMP (lb_ramp178.go)
			j.flapRecovered(k, q, now)
			what := "loss back under " + ftoa1(100*okBar) + "%"
			if quiet {
				what = "no reading for " + fmtDur(now.Sub(q.lastRead)) + ": probing"
			}
			j.log("lb auto2: path %s recovering (%s) — its share comes back step by step", k, what)
		}
	}
	j.flapRelease(now)
	for ip := range j.verdicts {
		still := false
		for k, q := range j.p {
			l, re := pathIPs(k)
			if (l == ip || re == ip) && q.cut {
				still = true
			}
		}
		if !still {
			delete(j.verdicts, ip)
		}
	}
	j.targets()
	j.uncutDbg(now, rs, false) // HS2_B337_UNCUT_DEBUG (lb_fl337.go)
}

func ftoa1(f float64) string { return strconv.FormatFloat(f, 'f', 1, 64) }

func q2Goodness(q *q2Path) float64 {
	if lbLowerEvid {
		return q2GoodnessEvid(q) // HS2_LB_LOWER_EVID (lb_deadband178.go)
	}
	return 1 / (1 + 100*q.ewma/2 + q.queueMs/50 + 4*q.fail)
}

// targets sets every path's target factor and reason from the judged state.
func (j *q2Judge) targets() {
	defer j.publishCutPaths() // HS2_LB_RESCUE_CUT_L3 (l3_cutavoid.go)
	// "All paths lossy" is relative like the cut: every path over lb2CutLoss
	// AND over the bar the best path sets (2× its loss + 1 point), or cut
	// while no path is better. One path clearly better than the rest (IPv6 at
	// 2.3% beside IPv4 at 4.5–14%) is not "all lossy": it is preferred.
	bestE := math.Inf(1)
	for _, q := range j.p {
		if q.have {
			bestE = math.Min(bestE, q.ewma)
		}
	}
	bar := math.Max(lb2CutLoss, 2*bestE+0.01)
	gmax, nHave, nBad := 0.0, 0, 0
	for _, q := range j.p {
		if !q.have {
			continue
		}
		nHave++
		if q.ewma > lb2CutLoss && (q.cut || q.ewma > bar) {
			nBad++
			continue
		}
		if !q.cut {
			gmax = math.Max(gmax, q2Goodness(q))
		}
	}
	j.allBad = nHave >= 1 && nBad == nHave
	for _, q := range j.p {
		switch {
		case !q.have:
			q.target, q.reason = 1, "no reading yet"
		case j.allBad:
			q.target, q.reason = 1, "all paths lossy: shares as set"
		case q.cut:
			q.target, q.reason = j.floor, "cut: "+q.cutWhy
		default:
			r := 1.0
			if gmax > 0 {
				r = q2Goodness(q) / gmax
			}
			if r >= deadBar(q) && !q.fast {
				q.target, q.reason = 1, "ok"
				lowerReset(q) // HS2_LB_LOWER_EVID (lb_deadband178.go)
			} else if lowerHold(q) {
				// HS2_LB_LOWER_EVID: one low reading on a path at "ok" — wait for a second
			} else {
				q.target = math.Max(j.floor, r*r)
				q.reason = fmt.Sprintf("lower: loss %.1f%%", 100*q.ewma)
				if q.fast {
					q.target = j.floor
					q.reason = fmt.Sprintf("lower at once: loss %.1f%% and delay +%.0fms", 100*q.raw, q.queueMs)
				}
				if q.queueMs > 25 {
					q.reason += fmt.Sprintf(", queue %.0fms", q.queueMs)
				}
				if q.fail > 0 {
					q.reason += fmt.Sprintf(", dial fail %.0f%%", 100*q.fail)
				}
			}
			rampCap(q) // HS2_LB_REC_RAMP (lb_ramp178.go)
		}
	}
}

// stepEdge moves the edge's applied weights toward the targets: down at once,
// up by lb2RiseStep a reading.
func (j *q2Judge) stepEdge() {
	for k, q := range j.p {
		if q.target < q.factor {
			q.factor = q.target
		} else {
			step := lb2RiseStep
			if j.rise != nil {
				step = j.rise(k)
			}
			q.factor = math.Min(q.target, q.factor+step)
		}
		if q.factor < q.target && !q.cut && q.have && !j.allBad {
			q.reason = "recovering"
		}
	}
}

// verdictList is the IP verdicts, sorted.
func (j *q2Judge) verdictList() []string {
	var out []string
	for _, s := range j.verdicts {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// ---- dialing side (LB) -------------------------------------------------------

// SetSides names this side's and the other side's IPs for the verdicts
// ("Iran", "kharej").
func (b *LB) SetSides(local, remote string) {
	b.mu.Lock()
	b.localN, b.remN = local, remote
	b.mu.Unlock()
}

func (b *LB) auto2On() bool { return lbAuto2 && b.auto }

// adapt2 is adapt with the fast judge. raw: this tick's per-path readings.
func (b *LB) adapt2(rs map[int]q2Reading) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	if b.judge == nil {
		ln, rn := b.localN, b.remN
		if ln == "" {
			ln, rn = "local", "remote"
		}
		b.judge = newQ2Judge(lb2Floor, ln, rn, b.log)
		b.judge.p61 = b.p61.held
	}
	keep := map[string]bool{}
	in := map[string]q2Reading{}
	for j, p := range b.paths {
		if p.Weight <= 0 || !b.eligibleLocked(j, now) {
			continue
		}
		keep[p.Name()] = true
		if r, ok := rs[j]; ok {
			in[p.Name()] = r
		}
	}
	b.coolStashLocked(keep, now) // b443 HS2_ZDU_LBSEED: a cooled path's verdict rides a hand-off (zdu_lbseed.go)
	b.judge.forget(keep)
	b.judge.cutOut = b.l3Cut // HS2_LB_RESCUE_CUT_L3: this tunnel's set (l3_cutavoid.go)
	b.judge.update(now, lb2QualEvery, in)
	b.judgeAt = now
	b.seedAgeLocked(now) // b438 HS2_ZDU_LBSEED (zdu_lbseed.go)
	// b337 (lb_fl337.go): HS2_B335_FASTLOWER / HS2_B337_FL_LOGONLY
	b.fastLower2Locked(now, keep)
	b.stripeSteerMarkLocked() // HS2_LB_STRIPE_STEER on the exit (mconn_stripe_steer.go)
	target := append([]float64(nil), b.mult...)
	for j, p := range b.paths {
		if q := b.judge.p[p.Name()]; q != nil {
			target[j] = q.target
			b.qual[j].loss, b.qual[j].queueMs, b.qual[j].have = q.ewma, q.queueMs, q.have
		} else if silentBackTarget(keep[p.Name()]) {
			target[j] = 1 // HS2_LB_SILENT: back from a cooldown, judged afresh (lb_silent.go)
		}
	}
	b.p61AdaptLocked(now, target) // HS2_P61_PROVE (lb_p61_prove.go)
	target = lb2Cap(b.paths, target, keep)
	b.p61AdaptLocked(now, target)
	byCap := map[int]string{}
	// No path over lb2ShareMax of the links while another is mediocre at
	// worst (lb2Mediocre): the cap on the effective weights.
	{
		var names []string
		var idx []int
		for jj, p := range b.paths {
			if keep[p.Name()] {
				names = append(names, p.Name())
				idx = append(idx, jj)
			}
		}
		// (a path still climbing back after a cut does not count yet: the
		// cap would hand it its share at once, not step by step)
		settled := map[string]bool{}
		for _, jj := range idx {
			settled[b.paths[jj].Name()] = b.mult[jj] >= 0.9*target[jj] && !b.judge.ramping(b.paths[jj].Name())
		}
		alt := b.judge.mediocreAlt(names, func(n string) bool { return settled[n] })
		ws, caps := make([]float64, len(idx)), make([]float64, len(idx))
		set := make([]float64, len(idx))
		for k, jj := range idx {
			set[k] = float64(b.paths[jj].Weight)
		}
		for k, jj := range idx {
			ws[k] = float64(b.paths[jj].Weight) * target[jj]
			caps[k] = 1
			if alt[k] {
				caps[k] = shareCap(set, k)
			}
		}
		capped := capWeights(ws, caps)
		for k, jj := range idx {
			if ws[k] > 0 && capped[k] < ws[k] {
				target[jj] *= capped[k] / ws[k]
				byCap[jj] = fmt.Sprintf("at most %.0f%% of the links on one path", 100*caps[k])
			}
		}
	}
	// Down at once, up by lbMaxStepPct share points a reading.
	down := append([]float64(nil), b.mult...)
	for j := range down {
		if target[j] < down[j]-1e-9 {
			down[j] = target[j]
		}
	}
	up := append([]float64(nil), target...)
	for j := range up {
		if up[j] < down[j] {
			up[j] = down[j]
		}
		if math.Abs(up[j]-down[j]) < 0.05 && up[j] != 1 {
			up[j] = down[j] // hysteresis on the way up
		}
	}
	next := lbLimitStep(b.paths, down, up, lbMaxStepPct)
	old := b.mult
	b.mult = next
	var s string
	for j, p := range b.paths {
		if math.Abs(next[j]-old[j]) > 0.02 {
			why := ""
			if q := b.judge.p[p.Name()]; q != nil {
				why = " (" + q.reason + ")"
			}
			if c := byCap[j]; c != "" && next[j] < old[j] {
				why = " (" + c + ")"
			}
			s += " " + p.Name() + " " + ftoa2(old[j]) + "→" + ftoa2(next[j]) + why
		}
	}
	if s != "" {
		b.log("lb auto2: weight factor%s", s)
	}
}

// lb2Cap lowers the factors so no path's share exceeds lb2CapX × its
// configured share (among the paths in live).
func lb2Cap(paths []LBPath, m []float64, live map[string]bool) []float64 {
	out := append([]float64(nil), m...)
	wAll := 0
	for _, p := range paths {
		if live[p.Name()] {
			wAll += p.Weight
		}
	}
	if wAll == 0 {
		return out
	}
	for it := 0; it < 8; it++ {
		tot := 0.0
		for j, p := range paths {
			if live[p.Name()] {
				tot += float64(p.Weight) * out[j]
			}
		}
		if tot == 0 {
			return out
		}
		moved := false
		for j, p := range paths {
			if !live[p.Name()] || p.Weight == 0 {
				continue
			}
			cfg := float64(p.Weight) / float64(wAll)
			capS := math.Min(1, lb2CapX*cfg)
			sh := float64(p.Weight) * out[j] / tot
			if sh > capS+1e-6 && capS < 1 {
				// share s = w m / (w m + rest): solve for the m giving capS
				rest := tot - float64(p.Weight)*out[j]
				out[j] = capS * rest / ((1 - capS) * float64(p.Weight))
				moved = true
			}
		}
		if !moved {
			break
		}
	}
	return out
}

// rebalance2 retires up to lb2DrainBatch idle links from the paths furthest
// over their share, while the pool is whole: the links (dials in flight
// included) are back to what they were at the last retire, or 30 s passed.
func (b *LB) rebalance2() int {
	b.mu.Lock()
	now := b.now()
	total := 0
	for j := range b.paths {
		total += b.links[j]
	}
	cut := now.Add(-time.Minute)
	kept := b.drained[:0]
	for _, t := range b.drained {
		if t.After(cut) {
			kept = append(kept, t)
		}
	}
	b.drained = kept
	batch, perMin := b.drainLimitsLocked(now, total) // HS2_LB_SILENT_REGROW (lb_silent.go)
	if total < 2 || (total < b.drainFloor && now.Sub(b.drainAt) < 30*time.Second) || len(b.drained) >= perMin {
		b.mu.Unlock()
		return 0
	}
	eff := b.effWeightsLocked()
	w := 0
	for j := range b.paths {
		if b.eligibleLocked(j, now) {
			w += eff[j]
		}
	}
	if w == 0 {
		b.mu.Unlock()
		return 0
	}
	links := append([]int(nil), b.curLinksLocked()...)
	cur, curTotal := b.curInstLocked(), 0 // HS2_LB_ZDUGEN: an older process's links are neither counted nor retired here
	for _, n := range links {
		curTotal += n
	}
	type cand struct {
		path   int
		retire func() bool
	}
	byPath := map[int][]func() bool{}
	for k, i := range b.held {
		if h, ok := b.hooks[k]; ok && h.retire != nil && !zduOlder(h.mtr, cur) {
			byPath[i] = append(byPath[i], h.retire)
		}
	}
	if lbCutDrain && b.judge != nil { // lb_cutdrain.go: a cut path keeps its idle probe links
		for j, rs := range byPath {
			if q := b.judge.p[b.paths[j].Name()]; q != nil && q.cut && len(rs) <= lb2Keep {
				delete(byPath, j)
			}
		}
	}
	room := min(batch, perMin-len(b.drained))
	if lbTestNoIdle { // lab only (lb_fill17.go): a busy tunnel has no idle link to retire
		room = 0
	}
	var picks []cand
	for len(picks) < room {
		over, under := -1, -1
		var overBy, underBy float64
		for j := range b.paths {
			share := 0.0
			if b.eligibleLocked(j, now) {
				share = float64(curTotal) * float64(eff[j]) / float64(w)
			}
			d := float64(links[j]) - share
			if len(byPath[j]) > 0 && (over < 0 || d > overBy) {
				over, overBy = j, d
			}
			if b.eligibleLocked(j, now) && eff[j] > 0 && (under < 0 || -d > underBy) {
				under, underBy = j, -d
			}
		}
		if over < 0 || under < 0 || over == under || overBy < 1 || underBy < 1 {
			break
		}
		if links[over] <= lb2Keep && b.eligibleLocked(over, now) {
			break // keep two links on every live path
		}
		rs := byPath[over]
		picks = append(picks, cand{over, func() bool {
			for _, r := range rs {
				if r() {
					return true
				}
			}
			return false
		}})
		links[over]--
		byPath[over] = nil // one per path a round: its retire funcs are tried in turn
	}
	b.mu.Unlock()
	n := 0
	var names []string
	for _, c := range picks {
		if c.retire() {
			n++
			b.mu.Lock()
			b.rebal[c.path]++
			names = append(names, b.paths[c.path].Name())
			b.mu.Unlock()
		}
	}
	if n > 0 {
		b.mu.Lock()
		b.drainFloor, b.drainAt = total, now
		for i := 0; i < n; i++ {
			b.drained = append(b.drained, now)
		}
		b.mu.Unlock()
		if b.poolOverWant() { // rebal329: the pool does not redial a slot over the edge's target
			b.log("lb auto2: rebalance — retired %d idle link(s) on %s (the pool is over the edge's target: not replaced)", n, strings.Join(names, ", "))
		} else {
			b.log("lb auto2: rebalance — retired %d idle link(s) on %s so their replacements go to the paths under their share", n, strings.Join(names, ", "))
		}
	}
	if n == 0 {
		b.spareForGap(now)
	}
	return n
}

// auto2Stat fills a path's auto columns (factor, reason). Caller holds b.mu.
func (b *LB) auto2StatLocked(j int, s *LBPathStat) {
	s.AutoFactor = round2(b.mult[j])
	if b.judge != nil {
		if q := b.judge.p[b.paths[j].Name()]; q != nil {
			s.AutoReason = q.reason
			if !q.cut && b.mult[j] < q.target-0.02 && !b.judge.allBad {
				s.AutoReason = "recovering"
			}
		}
	}
}

// Verdicts is the IP-level verdicts of the fast auto (nil: none / off).
func (b *LB) Verdicts() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.judge == nil {
		return nil
	}
	return b.judge.verdictList()
}

// ---- edge: steering new connections -------------------------------------------

// lbSteerState is the edge's judge and per-tick counters (HS2_LB_STEER).
type lbSteerState struct {
	judge *q2Judge
	// this tick's counts per path: download resent / segments, upload too
	dnRt, dnSegs, upRt, upSegs map[string]uint64
	active                     bool      // ≥2 paths known and some weight under 1
	rep                        *LBReport // the dialing side's latest report
	repUsed                    time.Time
	// the fresh report by edge path key (steerTickLocked): effective share %,
	// factor, cut, sender loss (fraction). Empty: no fresh report.
	repShare        map[string]float64
	repSet          map[string]float64 // the configured weights behind it, any scale (shareCap)
	repFactor       map[string]float64
	repCut          map[string]bool
	repOK           map[string]bool // b340: cut paths whose readings are clean again (LBPeerPath.OK)
	repLoss         map[string]float64
	logs            []string
	rescued         map[any]bool // HS2_LB_RESCUE: links marked lowered (lb_rescue.go)
	rescueLogged    int64
	rescuedCut      map[any]bool // HS2_LB_RESCUE_CUT (lb_rescue_cut.go)
	rescueCutLogged int64
	callPaths       map[any]bool // HS2_LB_CALL_STUCK: links whose path is recorded (lb_call_stuck.go)
	stuckLogged     int64
	lateLogged      int64                 // HS2_LB_CALL_LATE: callLateOpened at the last log line
	stuckLogAt      time.Time             // b437 F2: last "lb call stuck" line (at most one a minute)
	lateLogAt       time.Time             // b437 F2: last "lb call late" line
	cmLogged        int64                 // HS2_B336_CALLMOVE: moves + refused at the last log line
	sil             map[string]*silentAcc // HS2_LB_SILENT: this tick's counts per path (lb_silent.go)
	up              *lbUpState            // HS2_LB_UPLOSS: the upload judge (lb_uploss.go)
	fl              *fastLowerDet         // HS2_B335_FASTLOWER (lb_fastlower335.go)
	flRTO           []flStallEv           // b336: this tick's links in RTO backoff (lb_flstall336.go)
	p61             *p61Edge              // HS2_P61_PROVE (lb_p61_prove.go)
	carrier         map[string]string     // lb_l83_turn.go: what carries the path's new links
	turned          map[string]time.Time  // ... and when that changed
	p61Out          map[string]bool       // ... the unproven paths left out of new connections now
	hfBases         map[string][]float64  // l508f HS2_L508_HEDGEFAST: this tick's min_rtt per path
}

func newSteerState() *lbSteerState {
	st := &lbSteerState{}
	st.judge = newQ2Judge(lb2SteerFloor, "Iran", "Kharej", func(f string, a ...any) {
		st.logs = append(st.logs, fmt.Sprintf(f, a...))
	})
	st.judge.p61 = func(k string) bool { return st.p61 != nil && st.p61.p[k] != nil && st.p61.p[k].sus }
	return st
}

// takeLogs returns the judge's lines since the last call (logged by the
// caller once the pool lock is released).
func (st *lbSteerState) takeLogs() []string {
	l := st.logs
	st.logs = nil
	return l
}

// steerLink is a link's steering counters (the previous readings).
type steerLink struct {
	primed   bool
	peer     peerLossRec
	retrans  uint64
	segsOut  uint32
	off      bool // a cut path's link beyond the lb2Keep that take new connections
	picksAll uint64
	stripeDl uint64 // of picksAll: download stripe subs (pickStripe), for the view's NewUserPct
	acked    uint64 // HS2_LB_SILENT: bytes acked at the last tick
}

// steerNote adds one link's counters since its last tick. Caller holds m.mu.
func (st *lbSteerState) note(ml *managedLink, o *linkObs) {
	path := mlPath(ml)
	if path == "" || ml.mtr == nil {
		return
	}
	if wrongCarrier(ml.mtr) || asideLink(ml.mtr) {
		if warmLossOn { // it starts afresh if it ever counts again
			ml.steer.primed, ml.steer.peer = false, peerLossRec{}
		}
		return
	}
	st.hfNote(path, o) // HS2_L508_HEDGEFAST
	s := &ml.steer
	if st.dnRt == nil {
		st.dnRt, st.dnSegs, st.upRt, st.upSegs = map[string]uint64{}, map[string]uint64{}, map[string]uint64{}, map[string]uint64{}
	}
	if !s.primed {
		s.primed = true
		if o.peerLoss != nil {
			s.peer = *o.peerLoss
		}
		s.retrans, s.segsOut, s.acked = o.ts.retrans, o.ts.segsOut, o.ts.bytesAcked
		return
	}
	if r := o.peerLoss; r != nil && r.n != s.peer.n {
		p := s.peer
		if p.n != 0 && r.n > p.n && r.rt >= p.rt && r.rd >= p.rd {
			// Segments: what came in, or bytes / mss when more (GRO merges
			// segments before TCP counts them, which read 2× the sender's loss).
			dR := r.rt - p.rt
			segs := uint64(float64(r.rd-p.rd) / mss)
			if r.segsIn != 0 && p.segsIn != 0 {
				segs = max(segs, uint64(r.segsIn-p.segsIn))
			}
			st.dnRt[path] += dR
			st.dnSegs[path] += segs + dR
		}
		s.peer = *r
	}
	if o.tsOK {
		if lbSilent && o.ts.retrans >= s.retrans && o.ts.bytesAcked >= s.acked {
			if st.sil == nil {
				st.sil = map[string]*silentAcc{}
			}
			a := st.sil[path]
			if a == nil {
				a = &silentAcc{}
				st.sil[path] = a
			}
			a.add(o.ts.bytesAcked-s.acked, o.ts.retrans-s.retrans, o.ts.backoff)
		}
		// b336 (lb_flstall336.go): a link in RTO backoff or resending; b337: its
		// resent share must also be over flStallLinkShare (lb_fl337.go)
		if flOn() && flStallOn && (o.ts.backoff > 0 || o.ts.retrans >= s.retrans+flStallRtLink && flLinkLossy(uint64(o.ts.retrans-s.retrans), uint64(o.ts.segsOut-s.segsOut))) {
			st.flRTO = append(st.flRTO, flStallEv{link: ml, path: path})
		}
		s.acked = o.ts.bytesAcked
		if o.ts.retrans >= s.retrans && o.ts.segsOut != 0 && s.segsOut != 0 {
			st.upRt[path] += o.ts.retrans - s.retrans
			st.upSegs[path] += uint64(o.ts.segsOut - s.segsOut)
			if !ml.mtr.udp {
				dirUp.add(ml.mtr.path, ml.mtr.direct, uint64(o.ts.segsOut-s.segsOut), o.ts.retrans-s.retrans) // lb_dirauto.go
			}
		}
		s.retrans, s.segsOut = o.ts.retrans, o.ts.segsOut
	}
}

// tick judges the paths from this tick's counts and marks the links of cut
// paths beyond the lb2Keep that keep taking new connections. Caller holds m.mu.
func (m *LinkManager) steerTickLocked(now time.Time, dt time.Duration) {
	defer m.b327FacTickLocked() // HS2_B327_PICKLIST (a): per-link factor cache, list invalidated
	m.steerGen.Add(1)           // lk165: the draw cache (lm_steercache.go) is rebuilt after a tick
	m.hfTickLocked()            // HS2_L508_HEDGEFAST
	st := m.steer
	m.turnTickLocked(now) // lb_l83_turn.go
	rs := map[string]q2Reading{}
	frac := func(rt, segs uint64) (float64, bool) {
		if segs < lb2MinSegs {
			return 0, false
		}
		return float64(rt) / float64(segs), true
	}
	for p := range st.dnSegs {
		d, okD := frac(st.dnRt[p], st.dnSegs[p])
		u, okU := frac(st.upRt[p], st.upSegs[p])
		switch {
		case okD && okU:
			rs[p] = q2Reading{loss: math.Max(d, u)}
		case okD:
			rs[p] = q2Reading{loss: d}
		case okU:
			rs[p] = q2Reading{loss: u}
		}
	}
	for p := range st.upSegs {
		if _, ok := rs[p]; !ok {
			if u, ok := frac(st.upRt[p], st.upSegs[p]); ok {
				rs[p] = q2Reading{loss: u}
			}
		}
	}
	// HS2_LB_SILENT: a path whose links waited for ACKs and got none (the
	// paths a fresh report covers take the dialing side's word below).
	for p, a := range st.sil {
		if r, ok := rs[p]; !ok && a.silent() {
			rs[p] = q2Reading{loss: silentLoss, silent: true}
		} else if ok && a.noAck() {
			r.noAck = true // no evidence of two-way delivery (silentHold)
			rs[p] = r
		}
	}
	if lbUpLoss { // HS2_LB_UPLOSS (lb_uploss.go): the upload counts, summed to the exit's cadence
		if st.up == nil {
			st.up = newUpState(func(f string, a ...any) { st.logs = append(st.logs, fmt.Sprintf(f, a...)) })
		}
		st.up.add(st.upRt, st.upSegs)
	}
	if flOn() { // HS2_B335_FASTLOWER or HS2_B337_FL_LOGONLY (lb_fastlower335.go): this tick's counts, per IP
		live := map[string]bool{}
		for _, ml := range m.links {
			if p := mlPath(ml); p != "" && ml.link.Alive() {
				live[p] = true
			}
		}
		st.fastLowerTickLocked(now, live)
	}
	st.dnRt, st.dnSegs, st.upRt, st.upSegs, st.sil, st.flRTO = nil, nil, nil, nil, nil, nil
	// The dialing side's report (lb_report.go), when fresh, replaces this
	// side's own estimate for the paths it covers: its loss is the sender's
	// own count, and its cuts are taken at once (both sides then agree).
	forced := map[string]string{}
	for _, q := range st.judge.p {
		q.remCut = false
	}
	if r := st.rep; r != nil && now.Sub(r.At) <= 20*time.Second {
		fresh := r.At.After(st.repUsed)
		st.repUsed = r.At
		for _, p := range r.Paths {
			if p.Local == "" {
				continue
			}
			k := p.Remote + ">" + p.Local
			delete(rs, k)
			if st.turnStale(k, r) {
				continue
			}
			if p.Cut {
				st.judge.path(k).remCut = true
			}
			if !fresh {
				continue
			}
			if p.raw {
				rs[k] = q2Reading{loss: p.RawPct / 100}
			}
			if p.Cut {
				forced[k] = p.Reason
			}
		}
	}
	alive := map[string]bool{}
	byPath := map[string][]*managedLink{}
	for _, ml := range m.links {
		if p := mlPath(ml); p != "" && ml.link.Alive() {
			alive[p] = true
			byPath[p] = append(byPath[p], ml)
		}
	}
	st.judge.forget(alive)
	for p := range alive {
		st.judge.path(p)
	}
	st.judge.cutOut = m.l3Cut // HS2_LB_RESCUE_CUT_L3: this tunnel's set (l3_cutavoid.go)
	st.judge.update(now, dt, rs)
	for k, why := range forced {
		if alive[k] {
			st.judge.forceCut(k, why, now)
		}
	}
	if c, ls := m.l500PingSilLocked(alive); len(c) > 0 { // HS2_L500_PINGSIL (lb_l500_pingsil.go)
		st.judge.l500Cut(c, ls, now)
	}
	st.judge.stepEdge()
	// One source of truth: new connections follow the shares the dialing side
	// reports (lbReportFresh); without a fresh report the usual spread.
	st.active = false
	st.repShare, st.repFactor, st.repCut, st.repLoss = map[string]float64{}, map[string]float64{}, map[string]bool{}, map[string]float64{}
	st.repOK, st.repSet = map[string]bool{}, map[string]float64{}
	if r := st.rep; r != nil && r.Auto && now.Sub(r.At) <= lbReportFresh && len(alive) >= 2 {
		for _, p := range r.Paths {
			if p.Local == "" {
				continue
			}
			k := p.Remote + ">" + p.Local
			if p.Factor > 0 {
				st.repSet[k] = p.EffPct / p.Factor
			}
			st.repShare[k], st.repFactor[k], st.repCut[k], st.repLoss[k] = p.EffPct, p.Factor, p.Cut, p.LossPct/100
			if p.Cut && p.OK {
				st.repOK[k] = true
			}
			if st.turnStale(k, r) && st.turnProven(k) { // about the carrier it left
				st.repCut[k], st.repOK[k], st.repFactor[k], st.repLoss[k] = false, false, 1, 0
				st.repShare[k] = max(st.repShare[k], st.repSet[k])
			}
		}
		st.active = len(st.repShare) >= 2
	}
	if st.up != nil { // HS2_LB_UPLOSS (lb_uploss.go)
		st.up.tick(now, alive)
		st.up.eff, st.up.only = nil, nil
		if st.active {
			st.up.fold(st.repSet, st.repShare, st.repFactor, st.repLoss, st.repCut)
		}
	}
	m.p61TickLocked(now, byPath) // HS2_P61_PROVE (lb_p61_prove.go)
	m.steerRescueLocked(byPath)  // HS2_LB_RESCUE (lb_rescue.go)
	for p, ls := range byPath {
		cut := st.active && st.repCut[p]
		// The keepers: the lb2Keep serving links that take new connections on
		// a cut path — those kept before first (stable), then the ones with
		// the most users (they take longest to empty), then the oldest.
		sort.Slice(ls, func(a, b int) bool {
			if ls[a].steer.off != ls[b].steer.off {
				return !ls[a].steer.off
			}
			ua, ub := ls[a].users.Load(), ls[b].users.Load()
			if ua != ub {
				return ua > ub
			}
			return ls[a].id < ls[b].id
		})
		kept := 0
		for _, ml := range ls {
			if cut && ml.serving() && kept < lb2Keep {
				kept++
				ml.steer.off = false
				continue
			}
			ml.steer.off = cut
		}
	}
	m.splitOffLocked(byPath)  // lb_l105_way.go
	m.p61MarkLocked(byPath)   // HS2_P61_PROVE
	m.stripeSteerMarkLocked() // HS2_LB_STRIPE_STEER (mconn_stripe_steer.go)
}

// steerWeightLocked is a link's path weight for new connections (1 = full).
func (m *LinkManager) steerWeightLocked(ml *managedLink) float64 {
	if m.steer == nil || !m.steer.active {
		return 1
	}
	if q := m.steer.judge.p[mlPath(ml)]; q != nil {
		return q.factor
	}
	return 1
}

// steerDrawLocked draws the path a new connection should go to — in
// proportion to the effective share the dialing side reports for it (one
// source of truth: the edge does not judge the paths by itself), no path over
// lb2ShareMax while another is mediocre at worst; light ones to the best
// paths (report factor ≥ 0.9 of the best) unless that would put them all on
// one path while a mediocre one exists. "" when steering is off (no fresh
// report: the usual spread, by the links the configured shares made). cand
// says which links may take it.
func (m *LinkManager) steerDrawLocked(light bool, cand func(*managedLink) bool) string {
	st := m.steer
	if st == nil || !st.active {
		return ""
	}
	if lmFastPick.Load() {
		if p, ok := m.steerDrawCached(light, cand); ok {
			return p // lk165 (lm_steercache.go): the same draw, weights cached per steer tick
		}
	}
	cnt := map[string]int{}
	for _, ml := range m.links {
		if p := mlPath(ml); p != "" && !ml.steer.off && cand(ml) {
			cnt[p]++
		}
	}
	if len(cnt) < 2 {
		return ""
	}
	keys := make([]string, 0, len(cnt))
	for p := range cnt {
		keys = append(keys, p)
	}
	sort.Strings(keys)
	ws, tot := m.steerWeightsLocked(light, keys)
	if tot <= 0 {
		return ""
	}
	return steerPick(keys, ws, tot)
}

// steerPick draws one of keys in proportion to ws (tot: their sum, > 0).
func steerPick(keys []string, ws []float64, tot float64) string {
	if h := pickRandHook.Load(); h != nil { // rel69h tests: any key with weight
		var pos []string
		for i, p := range keys {
			if ws[i] > 0 {
				pos = append(pos, p)
			}
		}
		if len(pos) == 0 {
			return keys[len(keys)-1]
		}
		return pos[h.choose(len(pos))]
	}
	x := rand.Float64() * tot
	for i, p := range keys {
		if x < ws[i] {
			return p
		}
		x -= ws[i]
	}
	return keys[len(keys)-1]
}

// steerWeightsLocked is steerDrawLocked's weight for each of keys (sorted,
// at least two, steering active) and their sum: a function of the steer
// state (changed only by steerTickLocked) and keys alone.
func (m *LinkManager) steerWeightsLocked(light bool, keys []string) ([]float64, float64) {
	st := m.steer
	best := 0.0
	for _, p := range keys {
		best = math.Max(best, m.steerFactor(p))
	}
	mean := 0.0
	for _, v := range st.repShare {
		mean += v
	}
	if len(st.repShare) > 0 {
		mean /= float64(len(st.repShare))
	}
	ws := make([]float64, len(keys))
	caps := make([]float64, len(keys))
	mediocre := make([]bool, len(keys))
	set := make([]float64, len(keys))
	for i, p := range keys {
		set[i] = st.repSet[p]
		w, ok := st.repShare[p]
		if !ok {
			w = mean // not in the report yet (a path just added): an average path
		}
		ws[i] = math.Max(w, 0.01)
		if st.fastLowered(p) && st.fastSomeOK() {
			ws[i] *= lb2SteerFloor // HS2_B335_FASTLOWER: a lowered IP takes few new connections
		}
		if lbCutNoNew && st.repCut[p] {
			ws[i] = 0 // HS2_LB_CUT_NONEW: no new connection drawn onto a cut path (lb_flap24.go)
		}
		mediocre[i] = ok && !st.repCut[p] && st.repLoss[p] <= lb2Mediocre
	}
	for i := range keys {
		caps[i] = 1
		for k := range keys {
			if k != i && mediocre[k] {
				caps[i] = shareCap(set, i)
				break
			}
		}
	}
	if light {
		var lw []float64
		n := 0
		for i, p := range keys {
			if m.steerFactor(p) >= 0.9*best {
				lw = append(lw, ws[i])
				n++
			} else if mediocre[i] {
				lw = append(lw, -ws[i]) // kept aside: used only if the best are one path
			} else {
				lw = append(lw, 0)
			}
		}
		for i := range lw {
			if lw[i] < 0 {
				if n == 1 {
					lw[i] = -lw[i]
				} else {
					lw[i] = 0
				}
			}
		}
		ws = lw
	}
	ws = capWeights(ws, caps)
	tot := 0.0
	for _, w := range ws {
		tot += w
	}
	return ws, tot
}

// steerFactor is path p's quality factor as the dialing side reports it (1:
// not reported, or no fresh report).
func (m *LinkManager) steerFactor(p string) float64 {
	f := 1.0
	if r, ok := m.steer.repFactor[p]; ok && m.steer.active {
		f = r
	}
	if m.steer.fastLowered(p) && m.steer.fastSomeOK() {
		f = math.Min(f, lb2Floor) // HS2_B335_FASTLOWER (lb_fastlower335.go)
	}
	return f
}

// steerRankLocked is a candidate's place in the order for a new connection
// (pickKey.path): 0 on the drawn path, 1 on another path not cut, 2 on a cut
// path, 3 turned off (a cut path's link beyond the keepers).
func (m *LinkManager) steerRankLocked(ml *managedLink, drawn string) uint8 {
	if m.steer == nil || !m.steer.active || drawn == "" {
		if ml.steer.off && m.steer != nil && m.steer.active {
			return 3
		}
		return 0
	}
	switch p := mlPath(ml); {
	case ml.steer.off:
		return 3
	case p == drawn:
		return 0
	case m.steerFactorOf(ml, p) >= 0.5:
		return 1
	}
	return 2
}

// SteerRows is the edge's per-path auto columns: weight and reason by the
// full "local>remote" path, and the IP verdicts.
func (m *LinkManager) steerRows() (map[string]float64, map[string]string, []string) {
	if m.steer == nil {
		return nil, nil, nil
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	f, r := map[string]float64{}, map[string]string{}
	for p := range m.steer.judge.p {
		// called when there is no fresh report: no steering, shares as set
		f[p] = 1
		r[p] = "report stale"
	}
	return f, r, nil
}

// SteerReport hands the edge the dialing side's latest report.
func (m *LinkManager) SteerReport(r LBReport) {
	if m.steer == nil {
		return
	}
	m.mu.Lock()
	m.steer.rep = &r
	m.mu.Unlock()
}

// forceCut cuts path k now (the dialing side cut it: why is its reason).
func (j *q2Judge) forceCut(k, why string, now time.Time) {
	q := j.path(k)
	if q.cut {
		return
	}
	q.cut, q.cutAt, q.okSince, q.have = true, now, time.Time{}, true
	if q.lastRead.IsZero() {
		q.lastRead = now
	}
	why = strings.TrimPrefix(why, "cut: ")
	if why == "" {
		why = "the dialing side cut it"
	}
	q.cutWhy = why
	rampNoteCut(q, now) // HS2_LB_REC_RAMP (lb_ramp178.go)
	if lbFastRecover && q.okRuns >= lbFastOKRuns && q.hold > 0 {
		// HS2_LB_FAST_RECOVER: our own raw readings are still good — the
		// dialing side's verdict lags ours; not a new cut, the hold stays.
	} else if !q.uncutAt.IsZero() && now.Sub(q.uncutAt) < lb2FlapWin && q.hold > 0 {
		q.hold = min(2*q.hold, lb2HoldMax)
	} else {
		q.hold = lb2Hold
	}
	j.log("lb auto2: path %s cut (%s, as the dialing side judged)", k, why)
	j.targets()
}
func LBAuto2On() bool { return lbAuto2 } // HS2_LB_AUTO2 is set

func anyNotBad(rs map[string]q2Reading, isBad func(float64) bool) bool {
	for _, r := range rs {
		if !isBad(r.loss) {
			return true
		}
	}
	return false
}

// ipVerdicts finds the IPs (local or remote) whose every path is bad in this
// reading (rs, isBad: the path rule), with three guards against a false
// verdict:
//
//   - the IP's mean loss over its paths is over the IP bar: lb2CutLoss and
//     twice the best IP's mean + 1 point, the best taken over the IPs of the
//     same side (with a 2% IPv6 address beside them, 3.5% IPv4 addresses are
//     mediocre, not lossy);
//   - it has two paths or more, all read this tick (a path not read could be
//     the good one);
//   - not confounded: at least two of its paths go to a partner IP that is
//     good elsewhere — some other path of that partner, read this tick, is
//     not bad. A kharej IP whose every Iran IP is lossy everywhere says
//     nothing about the kharej IP (the main tunnel: both kharej IPs "lossy on
//     every Iran IP" because every IPv4 Iran IP was).
func (j *q2Judge) ipVerdicts(rs map[string]q2Reading, isBad func(float64) bool) map[string]string {
	type agg struct {
		sum      float64
		n, bad   int
		partners []string
	}
	sides := [2]map[string]*agg{{}, {}} // 0: local IPs, 1: remote IPs
	for k, r := range rs {
		l, re := pathIPs(k)
		for s, ip := range [2]string{l, re} {
			a := sides[s][ip]
			if a == nil {
				a = &agg{}
				sides[s][ip] = a
			}
			a.sum += r.loss
			a.n++
			if isBad(r.loss) {
				a.bad++
			}
			if s == 0 {
				a.partners = append(a.partners, re)
			} else {
				a.partners = append(a.partners, l)
			}
		}
	}
	known := func(ip string, s int) int {
		n := 0
		for k := range j.p {
			l, re := pathIPs(k)
			if s == 0 && l == ip || s == 1 && re == ip {
				n++
			}
		}
		return n
	}
	// goodElsewhere: partner p (on side ps) has a path read this tick, not
	// to ip, that is not bad.
	goodElsewhere := func(p string, ps int, ip string) bool {
		for k, r := range rs {
			l, re := pathIPs(k)
			mine, other := l, re
			if ps == 1 {
				mine, other = re, l
			}
			if mine == p && other != ip && !isBad(r.loss) {
				return true
			}
		}
		return false
	}
	out := map[string]string{}
	names := [2]string{j.localN, j.remN}
	for s := 0; s < 2; s++ {
		best := math.Inf(1)
		for _, a := range sides[s] {
			best = math.Min(best, a.sum/float64(a.n))
		}
		bar := math.Max(lb2CutLoss, 2*best+0.01)
		for ip, a := range sides[s] {
			if a.n < 2 || a.bad != a.n || known(ip, s) != a.n || a.sum/float64(a.n) <= bar {
				continue
			}
			good := 0
			for _, p := range a.partners {
				if goodElsewhere(p, 1-s, ip) {
					good++
				}
			}
			if good < 2 {
				continue // confounded: its partners are lossy everywhere too
			}
			out[ip] = fmt.Sprintf("%s IP %s lossy on every %s IP", names[s], ip, names[1-s])
		}
	}
	return out
}

// okBar is the smoothed loss a cut path must stay under to recover:
// lb2OKLoss, or ¾ of the cut bar the best path sets (2× its loss + 1
// point) — relative like the cut, so a path cut at 13% recovers at 3.5% when
// the best path itself runs at 2%, instead of never.
func (j *q2Judge) okBar() float64 {
	best := math.Inf(1)
	for _, q := range j.p {
		if q.have && !q.cut {
			best = math.Min(best, q.ewma)
		}
	}
	if math.IsInf(best, 1) {
		return lb2OKLoss
	}
	bar := math.Max(lb2OKLoss, 0.75*math.Max(lb2CutLoss, 2*best+0.01))
	if lbP61 {
		bar = math.Min(bar, p61OKBarMax) // with every path dead "under 150 %" lifted cuts (lb_p61_prove.go)
	}
	return bar
}

// lb2Mediocre: a path at or under this smoothed loss (and not cut) is
// mediocre at worst — it keeps a fair share, and while one exists no other
// path takes more than lb2ShareMax of the links or of the new connections.
// One path carrying most users means one hiccup hits most users at once (the
// main tunnel: a 2% IPv6 path with 70% of them, the 3.5% IPv4 paths cut).
var (
	lb2Mediocre = 0.05
	lb2ShareMax = 0.5
)

// lbCapSet: HS2_LB_CAP_SET (default on; "0": lb2ShareMax whatever is set).
var lbCapSet = os.Getenv("HS2_LB_CAP_SET") != "0"

// shareCap is path i's cap beside a mediocre one: lb2ShareMax, or the share
// its owner gave it (set: the configured weights) if that is more. Tunnel 2
// had 95 and 5 set, both paths without loss; as soon as the second one was
// judged the first went 1.00→0.05 "(ok)", both held half of the links, and 86 %
// of the new connections went to the path set to 5 %.
func shareCap(set []float64, i int) float64 {
	tot := 0.0
	for _, w := range set {
		tot += w
	}
	if !lbCapSet || tot <= 0 {
		return lb2ShareMax
	}
	return max(lb2ShareMax, set[i]/tot)
}

// capWeights lowers the weights over their cap (a share of the sum, caps[i]
// in (0, 1]) and leaves the others: water-filling, so the result's shares
// respect every cap the others can absorb.
func capWeights(ws, caps []float64) []float64 {
	out := append([]float64(nil), ws...)
	for it := 0; it < len(out)+1; it++ {
		tot := 0.0
		for _, w := range out {
			tot += w
		}
		if tot <= 0 {
			return out
		}
		moved := false
		for i, w := range out {
			c := caps[i]
			if c >= 1 || w <= 0 || w/tot <= c+1e-9 {
				continue
			}
			rest := tot - w
			if rest <= 0 {
				continue // nothing else to give it to
			}
			out[i] = c * rest / (1 - c)
			moved = true
		}
		if !moved {
			break
		}
	}
	return out
}

// mediocreAltLocked reports, per path, whether another path in names is
// live, not cut and at or under lb2Mediocre (judge j).
func (j *q2Judge) mediocreAlt(names []string, settled func(string) bool) []bool {
	ok := map[string]bool{}
	for _, n := range names {
		if q := j.p[n]; q != nil && q.have && !q.cut && q.ewma <= lb2Mediocre && (settled == nil || settled(n)) {
			ok[n] = true
		}
	}
	out := make([]bool, len(names))
	for i, n := range names {
		for m := range ok {
			if m != n {
				out[i] = true
				break
			}
		}
	}
	return out
}
