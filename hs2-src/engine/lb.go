package engine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/censor"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// Multipath load balancing, stage 1 (fixed weights). See lb-spec.md.
//
// The DIALING side of a tunnel (the kharej exit in reverse, the iran edge in
// direct) spreads its links over several (local IP, remote IP) paths by weight.
// Every new link — initial fill, autopilot growth, replacement after a death —
// is placed on the path furthest below its share (largest remainder on the
// current link counts, dials in flight included). A path whose dials fail
// lbFailMax times in a row (past the startup grace, lbStartGrace) is cooled
// down (weight 0) for lbCooldown, then gets one probe dial; the primary path
// (addr, bind_local_ip) is never cooled, so
// with every extra path dead all links go to the primary and the tunnel never
// depends on an extra.
//
// Every path is dialed from the start, by weight, whether or not the peer has
// advertised capLB yet. Waiting for it put every initial link on the primary
// (the first links are dialed before any kindInfo answer), and as the
// rebalance moves only idle links an extra path could stay empty for good
// (reverse lab: 8/0 instead of 4/4). Dialing an extra remote IP sends an
// older peer nothing new: nothing listens there, the dials fail, and after
// lbFailMax failures past the startup grace the path is cooled like any dead path, its share going
// to the others (one probe per cooldown after that). capLB stays in kindInfo
// for status ("no-peer": a cooled path to a peer known to lack it).

// capLB: this side runs multipath LB (it listens on, or dials, extra IPs).
// Advertised only when lb is enabled, so with lb absent the kindInfo bytes are
// exactly as before. Bit 6: bit 4 is capMConnRaw (both were written on
// separate branches as 1<<4; a peer with lb but no raw mconn would have been
// taken for a raw-mconn reader). TestCapsDistinct guards this.
const capLB = 1 << 6

// LBPath is one path of a multipath tunnel, as seen from the dialing side.
type LBPath struct {
	Local   string // source IP to bind ("" = the default route)
	Remote  string // the listening side's IP
	Addr    string // Remote joined with the tunnel port: the dial target
	Weight  int    // share weight (local% × remote%); 0 = fallback only
	Primary bool   // the addr path: never cooled, needs no peer capability
	// Source: where its remote address came from — "advert" (the listening
	// side announced it, lb_advert.go) or "local" (this side's config).
	Source string
	Gone   bool // removed by a reload: takes no new link, dropped once empty
	// Front: the front the remote address runs (tlscarrier/front.go), from
	// the listening side's announcement or this side's lb list; nil = tls.
	Front *tlscarrier.FrontProfile
}

// Name is the path's display name, "local>remote".
func (p LBPath) Name() string {
	l := p.Local
	if l == "" {
		l = "*"
	}
	return l + ">" + p.Remote
}

// LBPathStat is one path's state for the status file.
type LBPathStat struct {
	Path     string  `json:"path"`
	Weight   int     `json:"weight"`
	SharePct float64 `json:"share_pct"` // configured share among all paths
	Links    int     `json:"links"`     // links up (and dials in flight) on it
	Target   int     `json:"target"`    // its share of the current link count
	Fails    int     `json:"fails"`     // dials failed in a row
	FailsAll uint64  `json:"fails_total"`
	State    string  `json:"state"` // ok | cooling | probing | no-peer
	Primary  bool    `json:"primary,omitempty"`
	Source   string  `json:"source,omitempty"` // advert | local
	// Mode auto (lb_auto.go): the effective weight (configured × a quality
	// factor in [0.5, 1.5]) and the quality the factor came from.
	EffWeight float64 `json:"eff_weight,omitempty"`
	EffPct    float64 `json:"eff_pct,omitempty"`
	LossPct   float64 `json:"loss_pct,omitempty"` // retransmitted share of segments sent
	QueueMs   float64 `json:"queue_ms,omitempty"` // median srtt − minrtt of busy links
	Rebal     uint64  `json:"rebalanced,omitempty"`
	// HS2_LB_AUTO2: the quality factor now applied and why ("cut: loss 7.0%").
	AutoFactor float64 `json:"auto_factor,omitempty"`
	AutoReason string  `json:"auto_reason,omitempty"`
}

// Tunables (vars for tests).
var (
	lbFailMax  = 3
	lbCooldown = 60 * time.Second
	// lbStartGrace: failed dials cool a path only once the peer has been
	// reachable (a dial succeeded, on any path) for this long. At startup —
	// both sides starting, or this side dialing before the peer listens on
	// every address — an extra address may refuse for a moment while the
	// primary already works; cooling it then put the reverse lab's 50/50 at
	// 7/2 for a whole cooldown. Until then its failed dials only back off
	// (the slot's backoff) and are retried on it. A path that is really dead
	// (an older peer that never listens there) is cooled lbFailMax failures
	// after the grace, as before.
	lbStartGrace = 30 * time.Second
	// Within the start grace a path that keeps failing (e.g. a reality-only
	// IP whose target is down answers EOF at once) is not cooled, but past
	// lbGraceFreeFails failures in a row it is skipped for an exponential
	// backoff (lbGraceBackoff doubling, capped at lbGraceBackoffMax): without
	// it the lab saw ~600 dials in 30 s on such a path and the pool grew to
	// only 13 links (crowd p99 2.7 s). The free failures keep the startup race
	// (an extra address refusing a few dials) unaffected.
	lbGraceFreeFails  = 6
	lbGraceBackoff    = 250 * time.Millisecond
	lbGraceBackoffMax = 4 * time.Second
	// lbPrimBackoffMax (ou180): the longest a failing primary is skipped
	// while other paths hold links (resultLocked); one dial per this at most.
	lbPrimBackoffMax = 30 * time.Second
)

// startedLocked reports whether failed dials may cool a path: the peer has
// been reachable for lbStartGrace (see lbStartGrace).
func (b *LB) startedLocked() bool {
	return !b.upAt.IsZero() && b.now().Sub(b.upAt) >= lbStartGrace
}

// LB places links on paths. It is safe for concurrent use.
type LB struct {
	// censorSamp (censor351, HS2_CENSOR_DETECT): path readings copied in
	// measure under b.mu and sent after it is released; only the measure
	// goroutine touches it, and only when the detector is on.
	censorSamp []censor.PathSample

	p61      p61Exit // HS2_P61_PROVE (lb_p61_prove.go)
	mu       sync.Mutex
	paths    []LBPath
	links    []int // live links + dials in flight
	fails    []int
	total    []uint64
	until    []time.Time // cooling until (zero = not cooled)
	probing  []bool      // the one probe dial after a cooldown is in flight
	backoff  []time.Time // start grace: skipped until (not a cooldown, no probe)
	peerDown bool        // rel51: a dial failed with no live link on any path (resultLocked)
	held     map[any]int // live link -> path index
	hooks    map[any]lbHooks
	auto     bool      // mode auto: weights follow path quality (lb_auto.go)
	mult     []float64 // per path quality factor in [lbMultMin, lbMultMax] (1 in fixed)
	qual     []lbQual
	qprev    map[any]qPrev // a link's TCP_INFO counters at the last quality tick
	dials    []int         // dials started on each path since the last quality tick
	dfails   []int         // ... of which failed
	cfails   []int         // ... of which failed before TCP connected (lb_judgedata.go)
	rebal    []uint64      // idle links retired from each path to rebalance
	peerLB   bool          // the peer's latest kindInfo answer has capLB (status)
	peerKnw  bool          // a kindInfo answer has been seen (peerLB is real)
	upAt     time.Time     // the first dial that succeeded, on any path (startedLocked)
	// HS2_LB_AUTO2 (lb_auto2.go): the fast judge, the IP names for its
	// verdicts, and the drain guard (retires in the last minute, the link
	// count at the last retire and when).
	judge      *q2Judge
	judgeCool  map[string]*q2Path // b443 HS2_ZDU_LBSEED: the judge state of a path dropped while cooled (zdu_lbseed.go)
	localN     string
	remN       string
	drained    []time.Time
	drainFloor int
	drainAt    time.Time
	judgeAt    time.Time // the last fast-auto reading
	// b337 (lb_fl337.go): the dialing side's fast lower (HS2_B335_FASTLOWER /
	// HS2_B337_FL_LOGONLY): its detector, this window's per-path counts and
	// links in RTO backoff or resending.
	fl    *fastLowerDet
	flCnt map[string]flRead
	flRTO []flStallEv
	// l3Cut (nil: no TUN): the tunnel's cut path set the judge publishes
	// into (HS2_LB_RESCUE_CUT_L3, l3_cutavoid.go; setL3Cut).
	l3Cut *l3CutSet
	// pmtuT: HS2_LB_PMTU_HINT's per-path MTU history (lb_pmtu135.go); under mu.
	pmtuT *pmtuTrack
	// spare (lb_spare.go): the pool's spare-dial request (nil: none); spareLog
	// the last such line (unix ns).
	spare       func(n int) int // returns the spares the pool started (0: at its slot cap, in an outage, or enough pending)
	poolOver    func() bool     // exit: the pool holds more slots than the edge's target (rebal329; nil: unknown)
	spareLog    atomic.Int64
	spareGapLog atomic.Int64
	spareCapLog atomic.Int64 // rebal329: the last "pool started no spare" line (unix ns)
	// spareWant (lb_spare176.go; nil: unknown) is the edge's serving target
	// (the exit pool's want); gapBack the per-path backoff of spareForGap's
	// asks; gapSkipLog the last "edge would not take it" line (unix ns).
	spareWant func() int
	// HS2_LB_MINPATH (lb_minpath.go)
	minDial    func(n int) int
	minPins    []sparePin
	minAsk     map[string]*minAsk
	minStarted uint64
	turnAt     map[string]time.Time // lb_l83_turn.go: the path is new, or on another carrier, since
	turnUp     map[any]time.Time    // ... and its link seen first
	turnN      map[string]int       // ... and the slots given to it (turnKeep)
	// b331 HS2_B331_SPAREPATH (lb_sparepath331.go): the edge's per-path
	// serving counts, the per-path spares and the pool's past-the-cap dial.
	sp331      *sparePathState
	sparePast  func() int
	gapBack    map[string]*gapBackoff
	gapSkipLog atomic.Int64
	acc2       map[string]*lb2Acc // low-traffic paths' counts carried over (lb_spare.go)
	// peerState reports what the peer's live links say about capLB: known is
	// false while no live link carries a kindInfo answer (nil = always ok).
	peerState func() (known, has bool)
	now       func() time.Time
	log       func(string, ...any)

	// ou180: the outage rotation's cursor — with no link held and none in
	// flight, each dial takes the next path of outageOrderLocked (reset by
	// the first dial that works).
	outageN int

	// b333 (lb_localaddr.go): source-address failures, per path name: the
	// last log line and the failures since it.
	localLog   map[string]time.Time
	localFailN map[string]int
	turnedDir  map[string]string // paths whose TCP links run another way since: DirReverse, DirDirect, DirSplit (lb_dirfall.go, lb_l105_way.go)
	fallN      map[string]int    // ... and the links FallFill asked for since
	fallDial   func(n, stuck int) (started, slots, want int)
	touMarked  int64           // MarkCarriers only (lb_toulast.go)
	carrierGRE map[string]bool // ... and that carrier is GRE
	carrier    map[string]bool // per path name: its new links go over UDP (lb_tou.go)
	closeWhy   map[any]string  // links CloseLinksFrom closed -> why (until release)
}

// NewLB builds a balancer over paths; exactly one must be Primary.
func NewLB(paths []LBPath, logf func(string, ...any)) (*LB, error) {
	np := 0
	for _, p := range paths {
		if p.Primary {
			np++
		}
	}
	if np != 1 {
		return nil, fmt.Errorf("lb: %d primary paths (want 1)", np)
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	n := len(paths)
	return &LB{paths: append([]LBPath(nil), paths...), links: make([]int, n), fails: make([]int, n),
		total: make([]uint64, n), until: make([]time.Time, n), probing: make([]bool, n), backoff: make([]time.Time, n),
		held: map[any]int{}, hooks: map[any]lbHooks{}, mult: ones(n), qual: make([]lbQual, n),
		qprev: map[any]qPrev{}, dials: make([]int, n), dfails: make([]int, n), cfails: make([]int, n), rebal: make([]uint64, n),
		now: time.Now, log: logf}, nil
}

// Paths returns the configured paths.
func (b *LB) Paths() []LBPath {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]LBPath(nil), b.paths...)
}

func (b *LB) primary() int {
	for i, p := range b.paths {
		if p.Primary {
			return i
		}
	}
	return 0
}

// refreshPeerLocked reads the peer's capLB from live links (status only).
func (b *LB) refreshPeerLocked() {
	if b.peerState == nil {
		return
	}
	if known, has := b.peerState(); known {
		b.peerKnw, b.peerLB = true, has
	}
}

// eligibleLocked reports whether path i may take a normal (non-probe) link.
func (b *LB) eligibleLocked(i int, now time.Time) bool {
	if b.paths[i].Primary {
		return i >= len(b.backoff) || !now.Before(b.backoff[i]) // ou180: only a failing primary backs off
	}
	return !b.paths[i].Gone && b.until[i].IsZero() && (i >= len(b.backoff) || !now.Before(b.backoff[i]))
}

// acquire picks the path for the next dial and reserves a link on it.
// probe is true when the dial is a cooled path's one probe.
func (b *LB) acquire() (i int, probe bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.acquireLocked()
}

func (b *LB) acquireLocked() (i int, probe bool) {
	now := b.now()
	b.refreshPeerLocked()
	prim := b.primary()
	// A cooled path whose cooldown is over gets one probe dial first.
	for j := range b.paths {
		if !b.until[j].IsZero() && !now.Before(b.until[j]) && !b.probing[j] {
			b.probing[j] = true
			b.links[j]++
			b.dials[j]++
			return j, true
		}
	}
	if j := b.outageRotateLocked(); j >= 0 {
		b.links[j]++
		b.dials[j]++
		return j, false
	}
	if j := b.minPinLocked(now); j >= 0 { // a link its path lacks (lb_minpath.go)
		b.links[j]++
		b.dials[j]++
		return j, false
	}
	if j := b.pinLocked(now); j >= 0 { // b331: a spare dialed for this path (lb_sparepath331.go)
		b.links[j]++
		b.dials[j]++
		return j, false
	}
	ok := func(j int) bool { return b.eligibleLocked(j, now) }
	i = -1
	if b.auto {
		i = b.minTwoLocked(ok)
	}
	if i < 0 {
		i = pickLargestRemainder(b.effWeightsLocked(), b.curLinksLocked(), ok, prim) // HS2_LB_ZDUGEN (lb_zdugen.go)
	}
	b.links[i]++
	b.dials[i]++
	return i, false
}

// outageRotateLocked (ou180) picks the path for a dial made while no link is
// held and none is in flight — a full outage, where only the exit pool's one
// scout dials (or the very first dial): the next path of outageOrderLocked, so
// successive scout dials walk every path instead of always landing on the
// heaviest (the primary: 855 of 859 failed dials in a 23-min production
// outage went to one Iran IP — had that IP been filtered after the edge's
// restart, the tunnel would have stayed down with 12 other paths working).
// The dial rate stays the scout's (one at a time, ≤2 s apart). It returns -1
// when links are held or in flight, or there is only one path.
func (b *LB) outageRotateLocked() int {
	if len(b.held) > 0 || len(b.paths) < 2 {
		return -1
	}
	for _, n := range b.links {
		if n > 0 {
			return -1
		}
	}
	order := b.outageOrderLocked()
	if len(order) == 0 {
		return -1
	}
	j := order[b.outageN%len(order)]
	b.outageN++
	return j
}

// outageOrderLocked is the outage rotation's path order: the primary first,
// then round by round one path per remote address (in first-seen order), so
// consecutive dials try a different Iran IP before a different local IP of
// the same one. Removed paths are left out; cooled ones are not (in a full
// outage an old verdict must not hide a path that may be the one that works).
func (b *LB) outageOrderLocked() []int {
	prim := b.primary()
	var remotes []string
	groups := map[string][]int{}
	n := 0
	add := func(j int) {
		if b.paths[j].Gone {
			return
		}
		r := b.paths[j].Remote
		if _, seen := groups[r]; !seen {
			remotes = append(remotes, r)
		}
		groups[r] = append(groups[r], j)
		n++
	}
	add(prim)
	for j := range b.paths {
		if j != prim {
			add(j)
		}
	}
	out := make([]int, 0, n)
	for k := 0; len(out) < n; k++ {
		for _, r := range remotes {
			if g := groups[r]; k < len(g) {
				out = append(out, g[k])
			}
		}
	}
	return out
}

// effWeightsLocked is each path's effective weight: configured × quality
// factor, scaled ×100 so a factor of 1 keeps the configured proportions.
func (b *LB) effWeightsLocked() []int {
	w := make([]int, len(b.paths))
	for j, p := range b.paths {
		w[j] = int(float64(p.Weight)*100*b.mult[j] + 0.5)
	}
	return w
}

func ones(n int) []float64 {
	m := make([]float64, n)
	for i := range m {
		m[i] = 1
	}
	return m
}

// pickLargestRemainder returns the eligible path furthest below its share of
// (current eligible links + 1); ties go to the larger weight, then the lower
// index. With no eligible weight it returns fallback.
func pickLargestRemainder(weights []int, links []int, ok func(int) bool, fallback int) int {
	n, w := 1, 0
	for j := range weights {
		if ok(j) {
			n += links[j]
			w += weights[j]
		}
	}
	if w == 0 {
		return fallback
	}
	best, bestDef := -1, 0
	for j, pw := range weights {
		if !ok(j) || pw == 0 {
			continue
		}
		def := pw*n - links[j]*w // (share − links) × w, exact in integers
		if best < 0 || def > bestDef || (def == bestDef && pw > weights[best]) {
			best, bestDef = j, def
		}
	}
	return best
}

// shareShrinkPick chooses k links to retire for a shrink, the mirror of
// pickLargestRemainder: keys holds each candidate's path key in retire
// preference order (best first), w each path's share weight (absent: 0). Each
// pick takes the first remaining candidate on the path furthest over its
// share of the links left after it (ties: the earlier candidate). With no
// weight, or one path only, it is the first k — the order alone, as without
// lb. It returns, per candidate, whether it goes.
func shareShrinkPick(keys []string, w map[string]int, k int) []bool {
	out := make([]bool, len(keys))
	W := 0
	for _, x := range w {
		if x > 0 {
			W += x
		}
	}
	if W == 0 {
		for i := 0; i < k && i < len(keys); i++ {
			out[i] = true
		}
		return out
	}
	cnt := map[string]int{}
	for _, key := range keys {
		cnt[key]++
	}
	n := len(keys)
	for ; k > 0 && n > 0; k-- {
		best, bestOver := -1, 0
		for i, key := range keys {
			if out[i] {
				continue
			}
			pw := max(w[key], 0)
			over := cnt[key]*W - pw*(n-1) // (links − share after the pick) × W
			if best < 0 || over > bestOver {
				best, bestOver = i, over
			}
		}
		out[best] = true
		cnt[keys[best]]--
		n--
	}
	return out
}

// shrinkKeys is the direct edge's LinkManager.shrinkShares: each link's path
// ("" if the balancer does not hold it) and the effective weight of every path
// that may take links (a cooled or removed path has no share).
func (b *LB) shrinkKeys(ls []Link) ([]string, map[string]int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	eff := b.effWeightsLocked()
	w := map[string]int{}
	for j, p := range b.paths {
		if b.eligibleLocked(j, now) && eff[j] > 0 {
			w[p.Name()] = eff[j]
		}
	}
	keys := make([]string, len(ls))
	for i, l := range ls {
		if j, ok := b.held[l]; ok {
			keys[i] = b.paths[j].Name()
		}
	}
	return keys, w
}

// result records the outcome of a dial on path i; on success link (comparable)
// is held on the path until release(link).
func (b *LB) result(i int, probe bool, link any, err error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.resultLocked(i, probe, link, err)
}

func (b *LB) resultLocked(i int, probe bool, link any, err error) {
	p := b.paths[i]
	defer b.dropDrainedLocked()
	if probe {
		b.probing[i] = false
	}
	if err != nil {
		b.links[i]--
		b.fails[i]++
		b.total[i]++
		b.dfails[i]++
		if dialConnectStage(err) {
			b.cfails[i]++
		}
		if b.localAddrFailLocked(i, err) { // b333: the source address is not on this host
			return
		}
		// rel51: with no live link on any path (held empty) past the start,
		// the peer itself is down (a restart, a whole-peer outage): every
		// path refuses alike, so a refusal says nothing about this path. Not
		// cooled and not backed off then (the primary never is, so the
		// rebuilt pool would land on it for a whole cooldown); the first
		// dial that works again starts the other paths clean (peerBack).
		if len(b.held) == 0 && !b.upAt.IsZero() && !probe {
			b.peerDown = true
			return
		}
		if !p.Primary && (probe || b.fails[i] >= lbFailMax && b.startedLocked()) {
			wasCool := !b.until[i].IsZero()
			cd := b.p61Cooldown(silentCooldown(b.cooldownLocked(), err), err) // HS2_LB_SILENT: a dark path is probed every lbSilentProbe (lb_silent.go)
			b.until[i] = b.now().Add(cd)
			if !wasCool {
				b.log("lb: path %s cooled for %s after %d failed dial(s): %v — its share goes to the other paths", p.Name(), fmtDur(cd), b.fails[i], err)
			}
		} else if p.Primary && len(b.held) > 0 && b.fails[i] >= lbFailMax && i < len(b.backoff) {
			// ou180: the primary is never cooled, but while other paths hold
			// links it must not take every dial: with nothing in flight it is
			// always furthest below its share, so after a full outage with
			// its IP filtered every slot's redial landed on it and failed
			// (the pool stayed at the one link the outage scout found). Back
			// it off like a grace path; it stays the fallback when nothing
			// else is eligible (pickLargestRemainder) or held (rotation).
			// From 1 s, doubling to lbPrimBackoffMax: past the exit slots'
			// own 8 s retry, or a backed-off slot would find the primary
			// eligible again on every retry and never reach a working path.
			d := time.Second << min(b.fails[i]-lbFailMax, 16)
			if d > lbPrimBackoffMax || d <= 0 {
				d = lbPrimBackoffMax
			}
			b.backoff[i] = b.now().Add(d)
		} else if !p.Primary && b.fails[i] > lbGraceFreeFails && i < len(b.backoff) && !b.upAt.IsZero() {
			// rel47: only once the peer has been reachable (a dial worked on
			// some path). Before that every path refuses alike (the peer is
			// not listening yet): see the reset at upAt below.
			d := lbGraceBackoff << min(b.fails[i]-lbGraceFreeFails-1, 16)
			if d > lbGraceBackoffMax || d <= 0 {
				d = lbGraceBackoffMax
			}
			b.backoff[i] = b.now().Add(d)
		}
		return
	}
	if !b.until[i].IsZero() {
		b.p61.mark(p.Name(), b.now()) // HS2_P61_PROVE: a handshake proves no data
		b.log("lb: path %s is back (probe link up after %d failed dial(s))", p.Name(), b.fails[i])
	}
	b.fails[i] = 0
	b.outageN = 0 // the next outage's rotation starts at the primary again
	b.until[i] = time.Time{}
	if i < len(b.backoff) {
		b.backoff[i] = time.Time{}
	}
	if b.peerDown {
		b.peerDown = false
		for j := range b.paths {
			if j != i && b.until[j].IsZero() {
				b.fails[j] = 0
				if j < len(b.backoff) {
					b.backoff[j] = time.Time{}
				}
			}
		}
	}
	if b.upAt.IsZero() {
		b.upAt = b.now()
		// rel47: failures from before the peer was reachable at all say
		// nothing about a path (both sides starting: every address refused
		// alike). Lab (reverse, 3 paths, the kharej up ~1 s before Iran):
		// ~50 refused dials in that second spread over the paths put the two
		// non-primary ones past lbGraceFreeFails into a 4 s back-off; the
		// redial burst then took all 100 start links to the primary
		// ([100,0,2] at 6 s, [100,25,34] at the end of a 65 s run; the
		// primary overloaded and was cut, call p99 6 s). Start them clean.
		for j := range b.paths {
			if j != i && b.until[j].IsZero() {
				b.fails[j] = 0
				if j < len(b.backoff) {
					b.backoff[j] = time.Time{}
				}
			}
		}
	}
	if link != nil {
		if b.auto2On() && b.links[i] == 1 { // the path's first link (a new path, or one that emptied)
			b.log("lb: path %s — its first link is up", p.Name())
		}
		b.held[link] = i
	}
}

// release frees the path slot of a link that ended. Safe to call twice.
func (b *LB) release(link any) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if i, ok := b.held[link]; ok {
		delete(b.held, link)
		delete(b.hooks, link)
		delete(b.closeWhy, link)
		delete(b.qprev, link)
		b.links[i]--
		b.dropDrainedLocked()
	}
}

// Stats is each path's state, in configured order.
func (b *LB) Stats() []LBPathStat {
	b.mu.Lock()
	defer b.mu.Unlock()
	now := b.now()
	noPeer := b.peerKnw && !b.peerLB
	prim := b.primary()
	eff := b.effWeightsLocked()
	total, wAll, wOK, effAll := 0, 0, 0, 0
	for j, p := range b.paths {
		total += b.links[j]
		wAll += p.Weight
		effAll += eff[j]
		if b.eligibleLocked(j, now) {
			wOK += eff[j]
		}
	}
	out := make([]LBPathStat, len(b.paths))
	for j, p := range b.paths {
		s := LBPathStat{Path: p.Name(), Weight: p.Weight, Links: b.links[j], Fails: b.fails[j], FailsAll: b.total[j], Primary: p.Primary, State: "ok", Source: p.Source}
		if wAll > 0 {
			s.SharePct = round1pct(100 * float64(p.Weight) / float64(wAll))
		}
		switch {
		case p.Gone:
			s.State = "draining" // removed by a reload; its links end naturally
		case noPeer && !b.until[j].IsZero() && p.Remote != b.paths[prim].Remote:
			s.State = "no-peer" // cooled, and the peer does not run lb
		case b.probing[j]:
			s.State = "probing"
		case !b.until[j].IsZero():
			s.State = "cooling"
		}
		if b.eligibleLocked(j, now) && wOK > 0 {
			s.Target = (eff[j]*total + wOK/2) / wOK
		}
		s.Rebal = b.rebal[j]
		if b.auto {
			s.EffWeight = round1pct(float64(p.Weight) * b.mult[j])
			if effAll > 0 {
				s.EffPct = round1pct(100 * float64(eff[j]) / float64(effAll))
			}
			s.LossPct = round1pct(100 * b.qual[j].loss)
			s.QueueMs = round1pct(b.qual[j].queueMs)
			if b.auto2On() {
				b.auto2StatLocked(j, &s)
			}
		}
		out[j] = s
	}
	return out
}

func round1pct(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

// LBLine is a one-line text summary of path stats ("a>b 7/7 ok, ...").
func LBLine(st []LBPathStat) string {
	s := ""
	for i, p := range st {
		if i > 0 {
			s += ", "
		}
		s += fmt.Sprintf("%s %d/%d", p.Path, p.Links, p.Target)
		if p.EffPct > 0 {
			s += fmt.Sprintf(" w%.0f%% loss %.1f%% q %.0fms", p.EffPct, p.LossPct, p.QueueMs)
		}
		if p.State != "ok" {
			s += " " + p.State
		}
		if p.Fails > 0 {
			s += fmt.Sprintf(" (%d fail)", p.Fails)
		}
	}
	return s
}

// dialVia dials one link through the balancer: dial gets the chosen path.
// The paths may change (SetPaths) while the dial runs: the result is matched
// to the path by name (a path with a dial in flight is never dropped).
func (b *LB) dialVia(dial func(LBPath) (any, error)) (any, error) {
	return b.dialViaPick(dial, false)
}

// dialViaPick is dialVia; boot: the path is a proven one (b443 ZDU boot spare,
// zdu_gate.go), not the cooled path's probe or the one furthest under share.
func (b *LB) dialViaPick(dial func(LBPath) (any, error), boot bool) (any, error) {
	b.mu.Lock()
	i, probe := -1, false
	if boot {
		i = b.zduBootPathLocked()
		if i >= 0 {
			b.links[i]++
			b.dials[i]++
		}
	}
	if i < 0 {
		i, probe = b.acquireLocked()
	}
	p := b.paths[i]
	b.mu.Unlock()
	link, err := dial(p)
	if err == nil && link == nil {
		err = errors.New("lb: dial returned no link")
	}
	b.mu.Lock()
	if j := b.indexLocked(p.Name()); j >= 0 {
		b.resultLocked(j, probe, link, err)
	}
	b.mu.Unlock()
	if err != nil {
		return nil, fmt.Errorf("path %s: %w", p.Name(), err)
	}
	return link, nil
}

// setPeerState lets the balancer read the peer's capLB from live links.
func (b *LB) setPeerState(f func() (known, has bool)) {
	b.mu.Lock()
	b.peerState = f
	b.mu.Unlock()
}

// capState reports, over an exit's live links, whether any carries the edge's
// kindInfo answer (known) and whether the latest such answer has cap c.
func (p *linkPeers) capState(c uint8) (known, has bool) {
	if p == nil {
		return false, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	for m := range p.m {
		if pi := m.peerInfo.Load(); pi != nil && pi.V2 {
			known = true
			if pi.Caps&c != 0 {
				return true, true
			}
		}
	}
	return known, false
}

// lbLinkDialer is the direct-mode edge's LinkDialer over an LB: one inner
// dialer per path; a link is released from its path when it closes.
type lbLinkDialer struct {
	lb    *LB
	mk    func(LBPath) LinkDialer
	mu    sync.Mutex
	inner map[string]LinkDialer               // by LBPath.Name(); built on first use
	front map[string]*tlscarrier.FrontProfile // the front each inner was built with
}

// NewLBLinkDialer builds a LinkDialer that places each link on a path of lb;
// mk builds the inner dialer for one path.
func NewLBLinkDialer(lb *LB, mk func(LBPath) LinkDialer) LinkDialer {
	d := &lbLinkDialer{lb: lb, mk: mk, inner: map[string]LinkDialer{}, front: map[string]*tlscarrier.FrontProfile{}}
	for _, p := range lb.Paths() {
		d.inner[p.Name()] = mk(p)
		d.front[p.Name()] = p.Front
	}
	return d
}

func (d *lbLinkDialer) DialLink(ctx context.Context) (Link, error) {
	v, err := d.lb.dialVia(func(p LBPath) (any, error) {
		d.mu.Lock()
		in, ok := d.inner[p.Name()]
		// a path added by a reload, or its front changed (new links use the
		// new front; links already up keep theirs and age out)
		if !ok || !frontEqual(d.front[p.Name()], p.Front) {
			in = d.mk(p)
			d.inner[p.Name()] = in
			d.front[p.Name()] = p.Front
		}
		d.mu.Unlock()
		l, err := in.DialLink(ctx)
		if err != nil {
			return nil, err
		}
		return l, nil
	})
	if err != nil {
		return nil, err
	}
	l := v.(Link)
	d.lb.attach(l, lbHooks{
		stats: func() (tcpStat, bool) { return linkTCPStatsOf(l) },
		retire: func() bool {
			if l.Active() != 0 {
				return false
			}
			l.Close()
			return true
		},
	})
	if c, ok := l.(interface{ closed() <-chan struct{} }); ok {
		go func() { <-c.closed(); d.lb.release(l) }()
	}
	return l, nil
}

// lbOf returns the LB behind a LinkDialer built by NewLBLinkDialer (else nil).
func lbOf(d LinkDialer) *LB {
	if x, ok := d.(*lbLinkDialer); ok {
		return x.lb
	}
	return nil
}

// MergeListeners accepts from every listener as one. Close closes them all.
// Used to listen on extra LB IPs without touching the accept loops. The result
// is a ListenerSet: a reload adds or removes members (lb_advert.go).
func MergeListeners(lns ...net.Listener) net.Listener {
	m := &mergedListener{ch: make(chan acceptRes), done: make(chan struct{}), stop: map[net.Listener]chan struct{}{}}
	for _, ln := range lns {
		m.AddListener(ln)
	}
	return m
}

type acceptRes struct {
	c   net.Conn
	err error
}

type mergedListener struct {
	mu   sync.Mutex
	lns  []net.Listener
	stop map[net.Listener]chan struct{} // closed when the member is removed
	ch   chan acceptRes
	once sync.Once
	done chan struct{}
}

func (m *mergedListener) AddListener(ln net.Listener) {
	stop := make(chan struct{})
	m.mu.Lock()
	m.lns = append(m.lns, ln)
	m.stop[ln] = stop
	m.mu.Unlock()
	select {
	case <-m.done:
		ln.Close()
		return
	default:
	}
	go func() {
		for {
			c, err := ln.Accept()
			select {
			case <-stop: // removed: its own close, not an error to report
				if c != nil {
					c.Close()
				}
				return
			default:
			}
			select {
			case m.ch <- acceptRes{c, err}:
			case <-stop:
				if c != nil {
					c.Close()
				}
				return
			case <-m.done:
				if c != nil {
					c.Close()
				}
				return
			}
			if err != nil && errors.Is(err, net.ErrClosed) {
				return
			}
		}
	}()
}

func (m *mergedListener) RemoveListener(ip string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i, ln := range m.lns {
		if lnIP(ln) == ip {
			close(m.stop[ln])
			delete(m.stop, ln)
			m.lns = append(m.lns[:i:i], m.lns[i+1:]...)
			ln.Close()
			return true
		}
	}
	return false
}

func (m *mergedListener) ListenIPs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []string
	for _, ln := range m.lns {
		out = append(out, lnIP(ln))
	}
	return out
}

func lnIP(ln net.Listener) string {
	if a, ok := ln.Addr().(*net.TCPAddr); ok {
		return a.IP.String()
	}
	h, _, _ := net.SplitHostPort(ln.Addr().String())
	return h
}

func (m *mergedListener) Accept() (net.Conn, error) {
	select {
	case r := <-m.ch:
		if r.err != nil && errors.Is(r.err, net.ErrClosed) {
			select {
			case <-m.done:
				return nil, net.ErrClosed
			default:
				// one listener died alone: keep serving the others
				return nil, fmt.Errorf("lb listener: %v", r.err)
			}
		}
		return r.c, r.err
	case <-m.done:
		return nil, net.ErrClosed
	}
}

func (m *mergedListener) Close() error {
	m.once.Do(func() {
		close(m.done)
		m.mu.Lock()
		for _, ln := range m.lns {
			ln.Close()
		}
		m.mu.Unlock()
	})
	return nil
}

func (m *mergedListener) Addr() net.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.lns[0].Addr()
}

// revShrinkKeys is the reverse edge's LinkManager.shrinkShares: a link's key
// is the local (listening) IP of its path, the weights this side's announced
// list. An empty list (a wildcard listen) gives no weight: the usual order.
func revShrinkKeys(ms []*managedLink, mine []LBAdvertIP) ([]string, map[string]int) {
	w := map[string]int{}
	for _, e := range mine {
		w[e.IP] = e.Weight
	}
	keys := make([]string, len(ms))
	for i, ml := range ms {
		k := mlPath(ml)
		if j := strings.IndexByte(k, '>'); j >= 0 {
			k = k[:j]
		}
		keys[i] = k
	}
	return keys, w
}
