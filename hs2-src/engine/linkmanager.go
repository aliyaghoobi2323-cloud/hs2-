package engine

import (
	"context"
	"fmt"
	"math"
	"math/bits"
	"math/rand/v2"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/censor"

	"github.com/xtaci/smux"
)

// LinkManager maintains a pool of parallel TLS links to the same kharej
// endpoint (mtcp). Each link is an independent real TLS session with its own
// Chrome fingerprint and its own traffic shaping — so on the wire the pool looks
// like a browser with several tabs open to one site, not one fat tunnel.
//
// User connections are load-balanced across links and PINNED: a user stays on
// its chosen link for the whole connection, so there is no cross-link packet
// reordering (the head-of-line-blocking trap of real aggregation). Throughput
// gain comes from defeating per-connection throttling: N links carry up to N×
// the per-connection cap.
//
// The pool is sized by the autopilot (autopilot.go) between Min and Max. Its
// target counts SERVING links — the ones that take new connections. Shrinking
// marks surplus links RETIRING: they take no new connections and are closed
// once the connections on them have ended, so shrinking never cuts a connection
// that is still in use. Growing brings a retiring link back into service before
// it dials (or, in reverse, before the exit dials) a new one. Links that die are
// rebuilt in the background.

// linkDialer opens one authenticated link to the endpoint. It returns something
// that can carry user connections (a stream-muxed session) — abstracted so the
// TLS carrier provides it.
type LinkDialer interface {
	DialLink(ctx context.Context) (Link, error)
}

// Link is one live parallel connection. It can open a new multiplexed stream
// per user connection, and reports liveness and load.
type Link interface {
	// OpenStream starts a new logical stream for one user connection. The
	// returned ReadWriteCloser carries that user's bytes to the kharej panel.
	OpenStream() (stream, error)
	// Active returns the number of streams currently open (its load).
	Active() int32
	// Alive reports whether the link is usable.
	Alive() bool
	Close() error
}

type stream interface {
	Read([]byte) (int, error)
	Write([]byte) (int, error)
	Close() error
}

// Sizing signal and actuator constants (the controller's own clocks are in
// apTunables).
const (
	// A link is "pressed" in a direction when its sender spent at least
	// pressBlocked of the time waiting for the network while moving at least
	// pressMinBytes per tick, and less than rwndShareMax of that wait was the
	// receiver's window (a slow receiver is not something more links fix).
	pressBlocked  = 0.5
	pressMinBytes = 16 << 10
	rwndShareMax  = 0.5
	// statsStale: an exit record older than this no longer counts as pressure.
	// statsGap: records further apart than this are not compared (re-baseline).
	statsStale = 6 * time.Second
	statsGap   = 7 * time.Second

	// drainIdleDefault: a connection on a RETIRING link that has not moved a
	// byte for this long is closed (FIN), so a retiring link held only by
	// forgotten idle connections can finish. It is above xray's default
	// connIdle (300 s), so normally the panel has already closed them.
	drainIdleDefault = 310 * time.Second
	idleReclaimMax   = 16 // idle connections closed per retiring link per tick
	maxClosesPerTick = 2  // empty retiring links closed per tick (at most 64 retiring; see closesPerTick)
	// retireForce: a link still retiring after this long is held only by
	// connections that move a trickle (app keepalives every few minutes, under
	// drainIdle): those that are not flowing are closed (FIN; the app
	// reconnects onto a serving link), so a pool that grew to hundreds of
	// links for a peak really comes back down in quiet hours. Flowing
	// connections are never closed.
	retireForce = 20 * time.Minute

	heldLogFirst = 15 * time.Minute // "retiring link held by N" first log
	heldLogEvery = time.Hour        // ... and then

	// Reverse churn guard: an exit whose own min_links is above the edge's
	// target redials every link the edge retires. churnTrips links arriving
	// surplus within churnReArrive of a retire-close, inside churnWindow, stop
	// retire-closes for churnHold. (A surplus link lives bornSpareGrace before
	// it can be closed, so one close/redial cycle takes ~30 s.)
	churnReArrive = 10 * time.Second
	churnWindow   = 3 * time.Minute // > churnTrips cycles of bornSpareGrace
	churnTrips    = 3
	churnHold     = 10 * time.Minute

	dialFailLogEvery = 30 * time.Second
	rwndHintEvery    = 10 * time.Minute
)

type LinkManager struct {
	touMarked    int64                // touLoop only (lb_toulast.go)
	touMoveReady atomic.Bool          // lb_toumove.go
	touDied      map[string]time.Time // touLoop only: paths whose UDP carrier died lately (lb_touwarm.go)
	// HS2_L655_TXSTUCK: replacements asked in this window (l655Loop only)
	l655WinAt int64
	l655WinN  int
	// l497Want: l497ApartLocked runs (m.mu write lock): cs286PickLocked takes fresh links only (mconn_l497.go).
	l497Want bool
	cen      *censorEdge            // censor351: the reverse edge's read-only path view (nil unless the detector is on)
	b327     b327State              // HS2_B327_PICKLIST candidate list (lm_b327_picklist.go)
	hf       atomic.Pointer[hfView] // l508f HS2_L508_HEDGEFAST (lb_l508f_hedgefast.go)
	// l560Going: links that take no new users (HS2_L560_IDLEKEEP, mconn_l560_idlekeep.go)
	l560Going atomic.Pointer[map[Link]bool]
	// l568View: the good and the going links while some are cut (lb_l568_cutloop.go)
	l568View atomic.Pointer[l568Pool]
	// rjEp: b313's rescue-join memo epoch (under mu's write lock).
	rjEp uint64

	ul268 map[Link]*ul268Link // ul268 trigger state (rescueWatch, under mu; mconn_ul268.go)
	// steerGen / steerC (lk165, HS2_LM_FASTPICK): steerDrawLocked's cache,
	// one per steer tick (lm_steercache.go).
	steerGen atomic.Uint64
	steerC   atomic.Pointer[steerCache]
	// peak: the reverse pool's recent peak (HS2_MCONN_STRIPE_REBUILD).
	peak poolPeak
	// pathCooled (nil: never) reports whether the balancer cooled a link's
	// path (direct edge with lb); HS2_DUP_PATHS keeps second subs off it.
	pathCooled func(Link) bool
	// shrinkShares (nil: lb off) groups links by path for a shrink: each
	// link's path key ("" unknown) and each path's share weight (absent or 0:
	// no share). reconcile then retires from the path most over its share.
	shrinkShares func(ls []*managedLink) (keys []string, w map[string]int)
	// cutPaths (nil: off) is the dialing side's cut paths and the links each
	// keeps (HS2_LB_CUT_DRAIN, lb_cutdrain.go).
	cutPaths func() map[string]int
	// wantTurn (nil: off): a link of this path and direction is to be replaced
	// by one the other way (l689, lb_turn.go).
	wantTurn func(path string, direct bool) bool
	// splitTurn (nil: off): the same for split links (lb_split.go); known
	// false: wantTurn decides.
	splitTurn func(path string, split bool) (turn, known bool)

	dialer  LinkDialer
	accept  bool // reverse edge: links are injected via AddLink, never dialed
	min     int
	max     int
	perLink int // concurrently active flows per link the floor sizes for
	log     func(string, ...any)
	clock   func() time.Time // nil: time.Now (tests inject a fake clock)

	mu       sync.RWMutex
	links    []*managedLink
	linkSeq  int          // monotonic id source, so ids never collide after reaps
	users    atomic.Int32 // total open user connections across the pool
	closing  atomic.Bool
	scaleCtx context.Context

	// OnLink, if set, is called (in its own goroutine) for every new link.
	OnLink func(Link)
	// gateInfo (the stream edge): a link takes user connections only once its
	// kindInfo exchange is over (linkMeter.infoDone), so the first connection
	// on it already knows whether the exit routes port tags (routes.go). Links
	// without a meter are never held back.
	gateInfo bool
	// exitInfo is the exit's latest kindInfo answer on any link; a link whose
	// own answer is late goes by it (userStreamHeader).
	exitInfo atomic.Pointer[peerInfo]
	// zdu: the peer instances seen on the links (ZDU generation pin, zdu_pin.go)
	zdu  zduLM
	b459 b459LM // HS2_B459_DEADGEN: live peer generations (mconn_b459_deadgen.go)
	b460 b460LM // HS2_B460_DGBATCH: live generations, batched dead-gen waiters (mconn_b460_dgbatch.go)

	// The sizing brain and what feeds it. ap, sample, dec, lastSampleAt,
	// targetDropAt and the log-throttle times are touched only by the pool's
	// own goroutine (Run/runAccept); target and stats are atomic so the
	// pool-control sender and the status reporter can read them.
	ap           *autopilot
	sample       apSample   // the last sampleHealth measurement
	dec          apDecision // the last decision
	lastSampleAt time.Time
	target       atomic.Int32 // SERVING links wanted (published to the reverse exit)
	pin          atomic.Int32 // > 0: overrides the autopilot (tests only)
	// targetDropAt is when the target last went down; the reverse edge closes a
	// retiring link only once the exit has had time to learn the lower target,
	// so it retires that slot instead of redialing it.
	targetDropAt    time.Time
	overCapLog      atomic.Int64 // unix ns of the last "refused reverse links" line
	overCapN        atomic.Int32 // refusals since that line
	targetMu        sync.Mutex
	targetCh        chan struct{} // closed on the next target change (pool-control)
	stats           atomic.Pointer[PoolStats]
	exitStats       string
	dialFailAt      time.Time
	rwndHintAt      time.Time
	reclaimLogAt    time.Time
	reclaimed       atomic.Int64 // idle connections closed on retiring links, not yet logged
	retireKeepLogAt time.Time    // HS2_RETIRE_KEEP_IDLE log (retire_keep.go), under mu
	stalledLogAt    time.Time
	stuckMassLogAt  time.Time
	b337LogAt       time.Time     // HS2_B337_PATHSTALL held-verdict line (stuck_b337.go), under mu
	lossPathLogAt   time.Time     // the last "most busy links resend" line (loss.go)
	promptFloor     rttFloor      // the usual time links that answer promptly take (stuck.go)
	stuckSlowAt     time.Time     // the last tick the path was slow for most links (stuck.go)
	stuckSlowFor    time.Duration // ... how long that slow spell has been slow, all told
	stalled         atomic.Int64  // stalled connections closed on degraded links, not yet logged
	ctlDrain        int           // reverse: draining links whose slot the exit is asked to replace
	forced          atomic.Int64  // ... of which trickling ones on links retiring retireForce+
	forcedCut       atomic.Int64  // ... of which on cut-drained links (cutDrainForce+, lb_cutdrain.go)
	evacuated       atomic.Int64  // light connections moved off cut paths, not yet logged (lb_evac.go)
	evacTotal       atomic.Int64  // ... since start (status)
	evacLogAt       time.Time

	b339Hold map[string]*pathHold   // HS2_B339_PATHHYST per-path stall hysteresis (b339.go), under mu
	b339Cuts map[string]*cutEpisode // HS2_B339_CUTGRACE cut episodes per path (b339.go), under mu

	// drainIdle: idle-connection reclaim on retiring links, ns (0 = never).
	drainIdle atomic.Int64

	// Reverse close guards, under mu.
	retireCloses []time.Time // edge retire-closes in the churn window
	reArrivals   []time.Time // surplus arrivals shortly after a retire-close
	noCloseUntil time.Time   // churn guard: no retire-closes before this
	growable     bool        // last sample: the peer can add links
	shortLived   shortLivedLinks
	noPoolLogged bool

	// Direct dialing runs off the pool's tick (queueDial): every dial takes a
	// turn from gate and runs in its own goroutine. dialing counts the dials
	// queued or in progress (they count toward the target, so a tick never
	// queues a link twice); a failed dial bumps dialEpoch, and every dial
	// queued before it is dropped unattempted (a dead peer costs one attempt
	// per tick, not a queue of them). dialedN / dialFails / dialErr feed the
	// tick's log lines. dialWG lets tests wait for queued dials.
	gate      *dialGate
	dialing   atomic.Int32
	dialEpoch atomic.Uint64
	dialedN   atomic.Int32
	dialFails atomic.Int32
	dialErr   atomic.Pointer[string]
	dialWG    sync.WaitGroup
	// failStreak counts dials failed in a row: a single reset handshake (a
	// few % are normal on Iranian paths) must not throw away the queue —
	// only a run of them, or a failure with no link up, means the peer or
	// the path is down.
	failStreak atomic.Int32
	// warm, when > 0, replaces warmStartLinks as the size the pool comes up
	// at (the last target before a restart; see SetWarm).
	warm int

	// hold: placement of new connections while the pool refills after a start
	// or a total loss (refill.go). Under mu.
	hold refillHold

	upLog, downLog, closeLog, replLog *burstLog
	retireLog                         *retireSum // b271 Q6

	// steer (nil: off): HS2_LB_STEER — new connections follow path quality
	// (lb_auto2.go). Under mu.
	steer *lbSteerState
	// stSteerNoCut: pickStripe holds a cut path's link only, so the shared and
	// cross-direction picks take paths not cut only (HS2_LB_STRIPE_STEER,
	// mconn_stripe_steer.go). Under mu.
	stSteerNoCut bool
	// stSteerAskAt (sd151): the last steering ask to the pool (deduped)
	stSteerAskAt time.Time
	// stSteerWantUntil (ou180): the last steering ask is out until then —
	// the steering's own dedupe, apart from stripeWant (which every stripe
	// pick renews, so it never lapsed and the steering never asked).
	stSteerWantUntil time.Time
	// stSteerOut (ou180): the steering's link still counted in stripeWant
	// (0 or 1): a renewed ask does not add another; a set-aside link or the
	// want's lapse ends it.
	stSteerOut int
	// pathSilentNow: paths marked by HS2_LB_PATH_SILENT last tick (lb_pathsilent84.go). Under mu.
	pathSilentNow map[string]bool
	// l3Cut (nil: no TUN): this tunnel's cut path set, which the steer judge
	// publishes into (HS2_LB_RESCUE_CUT_L3, l3_cutavoid.go; setL3Cut). Under mu.
	l3Cut *l3CutSet

	// stripe: links the stripe asked for (HS2_MCONN_STRIPE,
	// mconn_stripe_pool.go). Under mu.
	stripeWant      int
	stripeWantUntil time.Time
	// stripeOver: links over max_links the stripe may hold now
	// (HS2_MCONN_STRIPE_HEADROOM, mconn_stripe_headroom.go; set by decideTarget).
	stripeOver atomic.Int32
}

// EnableSteer turns on the edge's path steering (HS2_LB_STEER; multipath LB
// only). Call before Run.
func (m *LinkManager) EnableSteer() {
	if lbSteer {
		m.steer = newSteerState()
	}
}

// rawStreamOpener is implemented by links that can open a stream which does
// not count as user load (e.g. the TUN side channel).
type rawStreamOpener interface {
	OpenRawStream() (*smux.Stream, error)
}

// slowReclaimer is implemented by links that can name their user streams
// that are not flowing (retireForce).
type slowReclaimer interface {
	slowStreams(max int) []idleCand
}

// idleReclaimer is implemented by links whose idle user streams can be closed.
type idleReclaimer interface {
	idleStreams(now time.Time, idle time.Duration, max int) []idleCand
}

type managedLink struct {
	link Link
	id   int

	// b399Stall: its path is stalled (HS2_B399_STALLPICK, lm_b399_stallpick.go)
	b399Stall atomic.Bool

	// rjEp/rjBits: b313's per-pick memo of the rescue-join filters
	// (HS2_B313_RJMEMO, mconn_b313_rjmemo.go); written and read only under
	// m.mu's write lock, valid while rjEp == LinkManager.rjEp.
	rjEp   uint64
	rjBits uint8

	// ccr: us200 (HS2_LINK_CC_REFRESH, link_ccrefresh.go); health goroutine only
	ccr ccRefreshState
	// stripeRes: when this new link was set aside for a stripe sub (zero:
	// not); HS2_MCONN_STRIPE, mconn_stripe_pool.go. Under the pool lock.
	stripeRes time.Time
	// stShared: shared stripe subs on this link (HS2_MCONN_STRIPE_SHARE)
	stShared atomic.Int32
	// stDlHot: shared stripe subs placed on this link as a download's hot
	// tier (HS2_FX212_DL_PRIM=2, dlp217; mconn_stripe_sharecopy.go)
	stDlHot atomic.Int32
	// stUpN / stDnN: stripe subs on this link placed for an upload / a
	// download (HS2_MCONN_STRIPE_XDIR, mconn_stripe_xdir.go)
	stUpN, stDnN atomic.Int32

	dead atomic.Bool
	// sessDead: the link's smux closed flag (b325, HS2_B325_STORMPICK; nil
	// for other link types), read by the storm pick instead of Alive().
	sessDead *atomic.Bool
	// b327Fac: the path's steering factor cached at the last steer tick
	// (HS2_B327_PICKLIST, written under the write lock); b327FacOK false
	// until the first tick after the link joined.
	b327Fac   float64
	b327FacOK bool
	// b327SecT/N: unix second and placements in it (st327b pile counter).
	b327SecT atomic.Int64
	b327SecN atomic.Int32
	born     time.Time
	// rsZero (l508h, under LinkManager.mu): first retire tick that saw this
	// retiring link empty (no users, no streams); zero while not empty.
	rsZero time.Time
	// users is the number of user connections assigned here. It is raised
	// inside Pick, under the lock, so a burst of simultaneous connections
	// spreads across links instead of every one seeing the same counts.
	users atomic.Int32

	// Sampler state, written by the pool goroutine under LinkManager.mu (Pick
	// reads the routing fields under the same lock).
	mtr              *linkMeter  // nil for links without metering (never soft-degrades)
	prevRd           uint64      // download byte counter at the last sample
	prevWr           uint64      // upload byte counter at the last sample
	prevRetrans      uint64      // local (upload) TCP retransmit counter at last sample
	prevBlocked      int64       // upload writer-blocked ns at the last sample
	prevBusy         uint64      // TCP_INFO busy time at the last sample
	prevRwnd         uint64      // TCP_INFO rwnd-limited time at the last sample
	goodput          float64     // EWMA bytes/sec, both directions (diagnostic)
	lowStreak        int         // the longer of upStreak and dnStreak
	upStreak         int         // consecutive ticks resending > lossFrac on upload
	dnStreak         int         // consecutive pong windows resending > lossFrac on download
	upBadAt, dnBadAt time.Time   // the last bad sample of each direction
	prevSegsOut      uint32      // TCP_INFO data segments sent at the last sample
	prevPeer         peerLossRec // the pong that opened the current download-loss window
	lossFrac         float64     // the last judged loss fraction (the worse direction)
	stuckStreak      int         // consecutive samples its traffic waited stuckWait+ (stuck.go)
	healStreak       int         // draining, consecutive samples it looked right again (probation)
	recovered        bool        // it came off a drain by probation once (HS2_PROBATION_ONCE)
	probationDenied  bool        // degraded again after that: counted once (obs.probationOnceDenied)
	stuck            bool        // degraded because it is stuck: drained without the maxDrain wait
	sampled          bool        // prev* are valid (skips the first delta)
	degraded         bool        // soft-bad: excluded from new-user routing
	draining         bool        // being retired after its replacement is up
	drainSince       time.Time
	drainNoted       bool         // the maxDrain step was logged
	drainReplace     bool         // it was serving when it degraded: its slot is replaced
	r39Lone          atomic.Int32 // r39: زیراتصال‌های بی همتای سالم در آخرین دور (lm_r39_holdlone.go)
	drainReclaim     atomic.Bool  // a stalled-connection reclaim runs for it (drain)

	// Sizing.
	retiring     bool      // takes no new users; closed once empty
	retireSince  time.Time //
	servingSince time.Time // when it (re)entered service — probe attribution
	upHist       uint8     // last 3 raw upload-pressure samples
	dnHist       uint8     // last 3 raw download-pressure samples (exit records)
	pressed      bool      // serving and its sender is blocked by the path
	suspect      bool      // nothing received for suspectAfter (see serving)
	rates        [5]float64
	doms         [3]float64
	nSamples     int
	rate         float64 // bytes/s this tick, both directions
	rate10       float64 // mean rate over the last 5 ticks
	sustained    float64 // min over 3 ticks of the dominant direction's rate
	flowing      int     // user streams really moving data
	heavy        int     // ... of which at a download's rate (HS2_PICK_CLASS)
	open         int     // user streams open
	recent       int     // user streams that moved a byte within drainIdle
	lastByte     time.Time
	picks        int                 // connections placed since the last sample
	fpPicks      atomic.Int32        // ... by the fast path under the read lock, not yet folded into picks (lm_fastpick.go)
	stripeHeldN  atomic.Int32        // stripe subs held on the link: stripeHeld.n[ml] kept by stripeHold, read lock-free by stripeOn under HS2_LM_FASTPICK (lk165)
	pickHist     [pickWindow - 1]int // ... and in the samples before
	lastRec      statsRec
	haveRec      bool
	lastRecAt    time.Time
	poolRefused  atomic.Bool // the exit refused kindPool on this link (older exit)
	ctlLive      atomic.Bool // its pool-control loop runs and its last write went out
	bornSpare    bool        // reverse: arrived while the pool already had its target
	lastRx       time.Time   // when the link last received anything (keepalives included)
	rxSeen       bool        // it has received something at all
	quietW       quietWatch  // HS2_QUIET_IDLE: the suspect check's idle/busy view
	reclaiming   atomic.Bool // an idle-reclaim goroutine is running for it
	heldLogAt    time.Time
	cutDrain     bool      // retired off a cut path (HS2_LB_CUT_DRAIN): its slot is replaced
	turnPaid     bool      // ... and its replacement was there before (lb_l105_way.go)
	turn         bool      // retired to change its direction (lb_turn.go): its slot is replaced
	warm         bool      // kept on plain TCP beside a path's UDP links (lb_touwarm.go)
	cutKey       string    // ... the cut report key of its path (HS2_B339_CUTGRACE, b339.go)
	cutLate      bool      // ... re-marked: it was already retiring when its path was cut, its slot is not replaced (b339.go)
	steer        steerLink // HS2_LB_STEER (lb_auto2.go), under LinkManager.mu
	zduOld       bool      // ZDU peerOld (zdu_counts.go): a link of an older peer instance, under LinkManager.mu
	zduMixOld    bool      // ZDU: an older generation's link while both serve (mix phase); outside reconcile only (zdu_recon.go)
}

// serving reports whether the link takes new users. Caller holds m.mu.
func (ml *managedLink) serving() bool {
	return !ml.retiring && !ml.degraded && !ml.draining && ml.link.Alive() && !ml.suspect && !ml.zduOld
}

// up is serving() without the ZDU generation test: the mconn pickers that
// carry the generation pin in their avoid list (zdu_pin.go) use it, so an
// old-generation connection keeps placing its subs on its own (peerOld)
// links while new connections, pinned to the current instance, never see
// them. Caller holds m.mu.
func (ml *managedLink) up() bool {
	return !ml.retiring && !ml.degraded && !ml.draining && ml.link.Alive() && !ml.suspect &&
		(ml.mtr == nil || !ml.mtr.l587.l587Going()) // l587
}

// bornSpareGrace: a reverse link that arrives while the pool already has its
// target may be the exit replacing a serving link that died without this side
// noticing yet (smux notices within its 24 s keepalive timeout). It is kept
// this long before it can be closed, so it can take over. (A variable only so
// the real-socket tests can shorten it.)
var bornSpareGrace = 30 * time.Second

// suspectAfter: a link that has received nothing at all — not even the
// other side's smux keepalive (every 4–8 s) or a control reply (every 3 s) —
// for this long has probably died on the far side first (a NAT rebinding in
// front of the exit, say); this side's TCP only gives up after 20 s or more.
// A suspect link takes no new users and does not count as serving, so the
// exit's replacement is used at once; it is serving again the moment
// anything arrives.
const suspectAfter = 12 * time.Second

// newManaged wraps a Link with a managed entry, capturing its meter (if any).
func (m *LinkManager) newManaged(l Link, id int, now time.Time) *managedLink {
	mtr := linkMeterOf(l)
	setGuardLinkID(mtr, id) // names the link in the post-release stall line
	ml := &managedLink{link: l, id: id, born: now, servingSince: now, mtr: mtr}
	ml.sessDead = sessDeadOf(l)  // b325 (lm_b325_stormpick.go)
	m.stripeAdoptLocked(ml, now) // HS2_MCONN_STRIPE (mconn_stripe_pool.go); nothing when off
	if mtr != nil && l587On.Load() {
		ask := func() bool { return m.l587Ask(mtr) }
		mtr.l587.ask.Store(&ask) // HS2_L587_IDLECLOSE
	}
	return ml
}

func NewLinkManager(dialer LinkDialer, min, max, perLink int, logf func(string, ...any)) *LinkManager {
	if min < 1 {
		min = 1
	}
	if max < min {
		max = min
	}
	if perLink < 1 {
		perLink = 8
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	m := &LinkManager{dialer: dialer, min: min, max: max, perLink: perLink, log: logf,
		ap: newAutopilot(min, max, perLink), growable: true, gate: linkGate}
	m.drainIdle.Store(int64(drainIdleDefault))
	m.target.Store(int32(warmSize(min, max)))
	logp := func(f string, a ...any) { m.log(f, a...) }
	m.upLog = newBurstLog("mtcp: ", "links up", logp)
	m.downLog = newBurstLog("mtcp: ", "links down", logp)
	m.closeLog = newBurstLog("mtcp: ", "retired links closed", logp)
	m.replLog = newBurstLog("mtcp: ", "replacement links", logp)
	m.retireLog = newRetireSum(logp)
	zduRegisterLM(m)
	return m
}

// SetWarm makes the pool come up at n links instead of warmStartLinks
// (clamped to [min,max]): the target it had before a restart, so a tunnel
// restarted under load does not put every reconnecting user on 8 links. The
// autopilot starts from the same number and shrinks as usual if the load is
// gone. Call before Run.
func (m *LinkManager) SetWarm(n int) {
	if n <= 0 {
		return
	}
	n = min(max(n, m.min), m.max)
	m.warm = n
	m.ap.T = n
	m.target.Store(int32(n))
}

// warmCount is the size the pool comes up at.
func (m *LinkManager) warmCount() int {
	if m.warm > 0 {
		return m.warm
	}
	return warmSize(m.min, m.max)
}

// SetDrainIdle sets how long a connection on a retiring link may sit idle
// before it is closed; 0 disables the reclaim.
func (m *LinkManager) SetDrainIdle(d time.Duration) {
	if d < 0 {
		d = 0
	}
	m.drainIdle.Store(int64(d))
}

func (m *LinkManager) now() time.Time {
	if m.clock != nil {
		return m.clock()
	}
	return time.Now()
}

// jitterGap returns a randomized inter-dial gap (~40–160ms) used to stagger link
// establishment so the pool does not appear as one synchronized burst. The window
// is deliberately small: over a typical pool it spreads establishment across
// roughly a second — enough to defeat a "N connections within a few ms" burst
// detector, but not so long that the spread itself becomes anomalous versus a
// real page load opening its parallel connections.
func jitterGap() time.Duration {
	if fastGate() { // 20–80 ms (fastlink.go)
		return 20*time.Millisecond + time.Duration(rand.IntN(60))*time.Millisecond
	}
	return 40*time.Millisecond + time.Duration(rand.IntN(120))*time.Millisecond
}

// closeJitter spaces closes (50–250 ms) so a shrink is not a burst of FINs.
func closeJitter() time.Duration {
	return 50*time.Millisecond + time.Duration(rand.IntN(200))*time.Millisecond
}

// AddLink injects an externally acquired link into the pool. It is used by the
// reverse edge, which does not dial links but accepts them from the peer that
// dials in; the pool, load-balancing and reaping are otherwise identical. from
// names the peer for the log. It returns the link's id. A link that arrives
// while the pool already has its target of serving links is born retiring: the
// exit dialed more than the edge wants (a restart, or its own minimum).
func (m *LinkManager) AddLink(l Link, from string) int {
	now := m.now()
	m.mu.Lock()
	id := m.linkSeq
	m.linkSeq++
	ml := m.newManaged(l, id, now)
	m.noteArrivalLocked(now)
	if S, _ := m.countsLocked(); S >= int(m.target.Load()) && !m.arrivalWantedLocked(ml) {
		ml.retiring, ml.retireSince, ml.bornSpare = true, now, true
	}
	spare := ml.retiring
	tripped := spare && m.noteSurplusArrivalLocked(now)
	m.links = append(m.links, ml)
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	n := m.aliveLocked()
	S, _ := m.countsLocked()
	m.mu.Unlock()
	m.peak.note(now, n)
	if spare {
		m.upLog.log("mtcp: reverse link %d up from %s (now %d) — spare: the pattern needs %d serving; it takes no connections and closes unless needed",
			id, from, n, S)
	} else {
		m.upLog.log("mtcp: reverse link %d up from %s (now %d)", id, from, n)
	}
	if tripped {
		m.log("mtcp: the exit redials links this server retires (check the exit's min_links) — keeping %d up for %s", n, fmtDur(churnHold))
	}
	if m.OnLink != nil {
		go m.OnLink(l)
	}
	m.fallKick(ml) // lb_fallfill.go
	return id
}

// noteSurplusArrivalLocked records a born-retiring arrival and reports whether
// it trips the churn guard. Caller holds m.mu.
func (m *LinkManager) noteSurplusArrivalLocked(now time.Time) bool {
	recent := false
	kept := m.retireCloses[:0]
	for _, c := range m.retireCloses {
		if now.Sub(c) <= churnWindow {
			kept = append(kept, c)
			if now.Sub(c) <= churnReArrive {
				recent = true
			}
		}
	}
	m.retireCloses = kept
	if !recent {
		return false
	}
	ra := m.reArrivals[:0]
	for _, a := range m.reArrivals {
		if now.Sub(a) <= churnWindow {
			ra = append(ra, a)
		}
	}
	m.reArrivals = append(ra, now)
	if len(m.reArrivals) >= churnTrips && !now.Before(m.noCloseUntil) {
		m.noCloseUntil = now.Add(churnHold)
		m.reArrivals = nil
		return true
	}
	return false
}

// DropLink removes a reverse link as soon as it closes, and logs why, so the
// pool and its "now N" count never include links that are already gone.
func (m *LinkManager) DropLink(l Link, from string) {
	m.mu.Lock()
	id := -1
	kept := m.links[:0]
	for _, ml := range m.links {
		if ml.link == l {
			id = ml.id
			continue
		}
		kept = append(kept, ml)
	}
	m.links = kept
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	m.zduRefreshLocked()
	n := m.aliveLocked()
	if n == 0 {
		m.exitInfo.Store(nil) // no link left: the next exit may be another process
	}
	m.mu.Unlock()
	m.peak.note(time.Now(), n)
	l.Close()
	if id < 0 || m.closing.Load() {
		return // already retired or reaped, or the whole pool is shutting down
	}
	m.downLog.log("mtcp: reverse link %d from %s down: %s (now %d)", id, from, linkDownReason(l), n)
}

// markPoolRefused records that the exit refused the pool-control stream on
// link l (an exit older than pool control).
func (m *LinkManager) markPoolRefused(l Link) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if ml.link == l {
			ml.poolRefused.Store(true)
		}
	}
}

// aliveLocked counts usable links. Caller holds m.mu.
func (m *LinkManager) aliveLocked() int {
	n := 0
	for _, ml := range m.links {
		if ml.link.Alive() && !ml.zduOld { // ZDU: an old generation's links are not capacity (zdu_counts.go)
			n++
		}
	}
	return n
}

// countsLocked returns the serving and retiring link counts. Caller holds m.mu.
func (m *LinkManager) countsLocked() (serving, retiring int) {
	for _, ml := range m.links {
		switch {
		case !ml.link.Alive() || ml.degraded || ml.draining || ml.suspect || ml.zduOld:
		case ml.retiring:
			retiring++
		default:
			serving++
		}
	}
	return
}

// linkDownReason asks a link why it stopped, when it can tell.
func linkDownReason(l Link) string {
	if r, ok := l.(interface{ downReason() string }); ok {
		return r.downReason()
	}
	return "closed"
}

// Run brings the pool up and then maintains it: rebuilds dead links, heals
// soft-bad ones and sizes the pool, until ctx ends. In accept mode (reverse
// edge) it never dials: it sizes the pool through the exit (runAccept).
func (m *LinkManager) Run(ctx context.Context) {
	// ZDU B3: this pool's share leaves the zdu_peerold gauges (zdu_counts.go)
	defer m.zduForget()
	m.mu.Lock() // AddLink (reverse) reads it under the lock: links may arrive at once
	m.scaleCtx = ctx
	m.mu.Unlock()
	if rescueOn.Load() {
		go m.l102Watch(ctx)   // HS2_L102_UPGMOVE (mconn_l102_upgmove.go)
		go m.rescueWatch(ctx) // er92: HS2_MCONN_RESCUE trigger (mconn_rescue_watch.go)
	}
	if m.accept && LBUDPWant != nil && (touWarmN > 0 || touKick) {
		go m.touLoop(ctx) // lb_touwarm.go
	}
	if l655On.Load() {
		go m.l655Loop(ctx) // HS2_L655_TXSTUCK (lm_l655_txstuck.go)
	}
	if l663On.Load() && l668On.Load() {
		go m.l668Loop(ctx) // HS2_L668_SIGN (mconn_l668_sign.go)
	}
	if m.accept {
		m.runAccept(ctx)
		return
	}
	// Initial fill, through the dial gate: opening the whole pool as one
	// simultaneous burst of identical TLS connections is a behavioral tell, so
	// the gate spaces the handshakes (dialgate.go) while the pool's tick runs
	// from the start. The pool comes up warm (warmStartLinks, or the target it
	// had before a restart — SetWarm) rather than at min, so a burst of user
	// connections arriving right after start spreads across enough links to
	// beat per-connection throttling at once; the autopilot then shrinks toward
	// what the traffic needs.
	// At most a quarter of the target at once; reconcile queues the rest tick
	// by tick (the gate paces all of them either way).
	for i := min(m.warmCount(), (m.warmCount()+3)/4+gateInflight); i > 0; i-- {
		m.queueDial(ctx, false)
	}
	if b399On.Load() {
		go m.b399Loop(ctx) // HS2_B399_STALLPICK
	}
	tick := time.NewTicker(healthTick)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			m.closeAll()
			return
		case <-tick.C:
			m.reap()
			m.sampleHealth() // per-link throughput, pressure, loss, active flows
			// ZDU B6: a draining old process dials nothing (zdu_drainmode.go)
			if !zduDraining.Load() {
				m.heal(ctx)      // replace soft-bad links make-before-break
				m.autoscale(ctx) // decide the serving count and move the pool to it
			}
			m.drainTick() // close retiring links once their connections end
			m.publishStats()
		}
	}
}

// decideTarget runs one autopilot tick on the last sample, publishes the
// result for the reverse exit and the live monitor, logs the controller's note
// if it has one, and returns the number of serving links wanted. Both the
// direct edge (which dials to match) and the reverse edge (which sends it to
// the exit) size the pattern here, by exactly the same logic.
func (m *LinkManager) decideTarget() int {
	if p := int(m.pin.Load()); p > 0 {
		m.setTarget(p)
		m.dec = apDecision{target: p, phase: apSteady, reason: "pinned"}
		return p
	}
	s := m.sample
	if s.now.IsZero() {
		s = apSample{now: m.now(), growable: true}
	}
	d := m.ap.decide(s)
	over := 0
	if x := m.stripeExtra(); x > 0 { // HS2_MCONN_STRIPE: its links come on top (mconn_stripe_pool.go)
		d.target, over = stripeHeadroomTarget(d.target, x, m.max) // HS2_MCONN_STRIPE_HEADROOM (mconn_stripe_headroom.go)
	}
	m.stripeOver.Store(int32(over))
	if over > 0 {
		stripeHeadroomStat.overTicks.Add(1)
		if int64(over) > stripeHeadroomStat.peak.Load() {
			stripeHeadroomStat.peak.Store(int64(over))
			m.log("stripe headroom: %d stripe-only link(s) over max_links %d (peak)", over, m.max)
		}
	}
	m.setTarget(d.target)
	m.dec = d
	if d.note != "" {
		m.log("mtcp: %s%s", d.note, m.capNote(d.target))
	}
	return d.target
}

// capNote (display only) completes a pattern log line on the REVERSE edge: the
// Kharej exit clamps the edge's target to its own max, so a target above the
// max it reported is not the number of links that will run. Direct exits do
// not clamp, so a direct edge never adds it. Nothing here changes the target.
func (m *LinkManager) capNote(target int) string {
	if !m.accept {
		return ""
	}
	if pm := m.peerMax(); pm > 0 && target > pm {
		return fmt.Sprintf(" — capped at %d by the Kharej server (its max_links), so at most %d links run", pm, pm)
	}
	return ""
}

// peerMax is the other server's ceiling as the live links report it over
// kindInfo (0 = not reported). Display, and the refill hold's count of links
// that can come on the reverse edge (refillTargetLocked).
func (m *LinkManager) peerMax() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.peerMaxLocked()
}

// peerMaxLocked is peerMax for a caller holding m.mu.
func (m *LinkManager) peerMaxLocked() int {
	best := 0
	for _, ml := range m.links {
		if ml.link.Alive() && ml.mtr != nil {
			if v := int(ml.mtr.peerMax.Load()); v > best {
				best = v
			}
		}
	}
	return best
}

// setTarget publishes a new desired link count and remembers when it went down.
func (m *LinkManager) setTarget(n int) {
	old := int(m.target.Swap(int32(n)))
	if n < old {
		m.targetDropAt = m.now()
	}
	if n != old {
		m.notifyCtl()
	}
}

// notifyCtl wakes the pool-control loops: the count the exit is asked to hold
// (ctlTarget) changed.
func (m *LinkManager) notifyCtl() {
	m.targetMu.Lock()
	if m.targetCh != nil {
		close(m.targetCh)
		m.targetCh = nil
	}
	m.targetMu.Unlock()
}

// noteOverCap counts a refused-over-cap reverse link and, at most once a
// minute, returns how many were refused since the last line (0: no line) and
// how long ago that line was (0: this is the first one) — the count can cover
// far more than a minute when refusals come in bursts.
func (m *LinkManager) noteOverCap() (n int, since time.Duration) {
	k := m.overCapN.Add(1)
	now := monoNano(time.Now())
	last := m.overCapLog.Load()
	if now-last < int64(time.Minute) || !m.overCapLog.CompareAndSwap(last, now) {
		return 0, 0
	}
	m.overCapN.Add(-k)
	if last != 0 {
		since = time.Duration(now - last)
	}
	return int(k), since
}

// targetChanged returns a channel closed at the next change of the target.
func (m *LinkManager) targetChanged() <-chan struct{} {
	m.targetMu.Lock()
	defer m.targetMu.Unlock()
	if m.targetCh == nil {
		m.targetCh = make(chan struct{})
	}
	return m.targetCh
}

// poolCtlFast reports whether l is one of the two oldest live links, which
// refresh the reverse exit's target every poolCtlInterval (openPoolCtl).
func (m *LinkManager) poolCtlLive(l Link, ok bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if ml.link == l {
			ml.ctlLive.Store(ok)
			return
		}
	}
}

func (m *LinkManager) poolCtlFast(l Link) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	// Among links whose pool-control loop delivers (any live link while none
	// has reported yet): a link whose loop ended must not be one of the two.
	anyLive := false
	for _, ml := range m.links {
		if ml.link.Alive() && ml.ctlLive.Load() {
			anyLive = true
			break
		}
	}
	first, second := -1, -1 // the two lowest live ids
	mine := -1
	for _, ml := range m.links {
		if !ml.link.Alive() || anyLive && !ml.ctlLive.Load() {
			continue
		}
		if ml.link == l {
			mine = ml.id
		}
		switch {
		case first < 0 || ml.id < first:
			first, second = ml.id, first
		case second < 0 || ml.id < second:
			second = ml.id
		}
	}
	return mine >= 0 && (mine == first || mine == second)
}

// warmSize is the pool size a tunnel comes up at: warmStartLinks, clamped to the
// envelope. Both ends use it so the exit's first dial count and the edge's first
// published target agree — no churn at start.
func warmSize(min, max int) int {
	w := warmStartLinks
	if w < min {
		w = min
	}
	if w > max {
		w = max
	}
	return w
}

// autoscale sizes the DIRECT pool: decide the serving count, then move the
// pool to it.
func (m *LinkManager) autoscale(ctx context.Context) {
	m.reconcile(ctx, m.decideTarget())
}

// reconcile moves the pool to T serving links. Growing first brings retiring
// links back into service (the busiest first: they are already up, cost
// nothing, and their connections stay put), then — direct mode only — dials the
// rest, at most a quarter of T per tick. Shrinking marks the surplus retiring,
// choosing the links that will empty soonest (fewest active, then recently
// active, then open connections) — with lb, each from the path most over its
// share of the links left (shareShrinkPick), so a shrink keeps the configured
// shares as placement does. Marking is free and reversible; a retiring
// link is closed by drainTick only once it is empty. In reverse the exit dials
// any shortfall itself when it learns the target.
func (m *LinkManager) reconcile(ctx context.Context, T int) {
	now := m.now()
	m.mu.Lock()
	var serving, retiring []*managedLink
	for _, ml := range m.links {
		switch {
		case !ml.link.Alive() || ml.degraded || ml.draining || ml.suspect:
		case zduReconOut(ml) && zduReconFix: // g401: an old generation's links are not capacity (zdu_recon.go)
		case ml.retiring:
			retiring = append(retiring, ml)
		default:
			serving = append(serving, ml)
		}
	}
	var back, gone []string
	serving, cutOut := m.cutDrainLocked(serving, now, T)
	retiring = append(retiring, cutOut...)
	if lbCutDrain {
		r := retiring[:0]
		for _, ml := range retiring {
			if !ml.cutDrain { // a cut path's links do not come back while it is cut
				r = append(r, ml)
			}
		}
		retiring = r
	}
	serving, paired := m.splitPairLocked(serving, now) // lb_l105_way.go
	serving, turned := m.turnLocked(serving, now, T)   // l689 (lb_turn.go)
	if m.wantTurn != nil || LBUDPWant != nil {
		r := retiring[:0]
		for _, ml := range retiring {
			if !ml.turn && (ml.mtr == nil || !pathGone(ml.mtr)) { // else it came back a tick later
				r = append(r, ml)
			}
		}
		retiring = r
	}
	if len(serving) < T && len(retiring) > 0 {
		sort.Slice(retiring, func(i, j int) bool {
			a, b := retiring[i], retiring[j]
			if a.open != b.open {
				return a.open > b.open
			}
			return a.lastByte.After(b.lastByte)
		})
		m.stripeBackOrderLocked(retiring, now) // HS2_MCONN_STRIPE_ADOPT_BACK (mconn_stripe_adopt.go)
		for len(serving) < T && len(retiring) > 0 {
			ml := retiring[0]
			retiring = retiring[1:]
			ml.retiring, ml.servingSince, ml.heldLogAt, ml.bornSpare = false, now, time.Time{}, false
			m.stripeBackAdoptLocked(ml, now) // HS2_MCONN_STRIPE_ADOPT_BACK: set aside for the stripe
			serving = append(serving, ml)
			back = append(back, fmt.Sprint(ml.id))
		}
	}
	if len(serving) > T {
		sort.Slice(serving, func(i, j int) bool {
			a, b := serving[i], serving[j]
			switch {
			case stripeOn(a) != stripeOn(b):
				// a stripe's link (or one set aside for it) goes last: an idle
				// stripe sub is not "flowing", and closing it under a sender
				// that just put a chunk on it resets the download
				// (HS2_MCONN_STRIPE; never true with the key off)
				return stripeOn(b)
			case m.fallSpent(a) != m.fallSpent(b): // lb_fallfill.go
				return m.fallSpent(a)
			case a.flowing != b.flowing:
				return a.flowing < b.flowing
			case a.recent != b.recent:
				return a.recent < b.recent
			case a.open != b.open:
				return a.open < b.open
			}
			return a.rate10 < b.rate10
		})
		var drop []bool // nil: the first len(serving)-T in that order
		if m.shrinkShares != nil {
			keys, w := m.shrinkShares(serving)
			drop = shareShrinkPick(keys, w, len(serving)-T)
			if lbAuto2 {
				keepPathMin(serving, drop) // lb_spare.go
			}
			if stripeShare { // HS2_MCONN_STRIPE_SHARE: a stripe's link stays while its sub does
				for i, ml := range serving {
					if drop[i] && stripeOn(ml) {
						drop[i] = false
					}
				}
			}
		}
		kept := make([]*managedLink, 0, T)
		for i, ml := range serving {
			if (drop == nil && i >= len(serving)-T) || (drop != nil && !drop[i]) {
				kept = append(kept, ml)
				continue
			}
			ml.retiring, ml.retireSince, ml.pressed = true, now, false
			retiring = append(retiring, ml)
			gone = append(gone, fmt.Sprint(ml.id))
		}
		serving = kept
	}
	S, R, up := len(serving), len(retiring), m.aliveLocked()
	zduReconTraceLocked(m, T, serving, retiring, back, gone)
	m.mu.Unlock()
	if len(cutOut) > 0 {
		m.log("%s", cutDrainNote(cutOut))
	}
	if paired > 0 {
		m.log("%s", splitNoteLine(paired))
	}
	if turned != nil {
		m.log("lb direct: link %d on %s takes no new connections (its %d stay until they end); one in the path's direction replaces it", turned.id, mlPath(turned), turned.open)
	}
	m.retireLog.note(time.Now(), back, gone, up, S, R) // b271 Q6: per-minute summary past the first few (retire_summary.go)
	if m.accept || m.dialer == nil {
		return
	}
	// What the dials queued since the last tick did.
	if k := m.dialedN.Swap(0); k > 0 {
		m.log("mtcp: dialed %d link(s) — %d up, %d of %d serving", k, up, S, T)
	}
	if m.dialFails.Load() > 0 && now.Sub(m.dialFailAt) >= dialFailLogEvery {
		m.dialFails.Store(0)
		m.dialFailAt = now
		why := "?"
		if e := m.dialErr.Load(); e != nil {
			why = *e
		}
		m.log("mtcp: want %d serving links, only %d up — dials failing (peer down or path blocked): %s", T, S, why)
	}
	// Queue the shortfall, at most a quarter of T per tick; the gate paces the
	// handshakes, and the tick never waits for them.
	inflight := int(m.dialing.Load())
	n := T - S - inflight
	step := (T + 3) / 4
	if step < 1 {
		step = 1
	}
	if n > step {
		n = step
	}
	if room := m.dialRoom() - inflight; n > room {
		n = room
	}
	if q := step + gateInflight - inflight; n > q { // a bounded queue: the gate is the pace anyway
		n = q
	}
	for i := 0; i < n; i++ {
		m.queueDial(ctx, false)
	}
}

// dialFailRun: dials failed in a row before the queued ones are dropped.
const dialFailRun = 3

// wantsDial reports whether a (non-replacement) dial still has a place: the
// pool is below max and serving below the target.
func (m *LinkManager) wantsDial() bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.dialRoomLocked() <= 0 {
		return false
	}
	serving := 0
	for _, ml := range m.links {
		if ml.serving() {
			serving++
		}
	}
	return serving < int(m.target.Load())
}

// alive counts live links.
func (m *LinkManager) alive() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.aliveLocked()
}

// queueDial starts one dial off the pool's tick: it waits for a turn from the
// gate, dials, and adds the link. A replacement (heal) may take the pool past
// max (make-before-break); any other dial is dropped if the pool reached max
// meanwhile. A dial queued before another one failed is dropped unattempted.
func (m *LinkManager) queueDial(ctx context.Context, replacement bool) {
	m.dialing.Add(1)
	m.dialWG.Add(1)
	epoch := m.dialEpoch.Load()
	// Still wanted? Not after a run of failures, not past max, and not once
	// enough links serve (retiring links came back, or the target fell). A
	// replacement is wanted while its epoch holds.
	valid := func() bool {
		if m.dialEpoch.Load() != epoch {
			return false
		}
		return replacement || m.wantsDial()
	}
	go func() {
		defer m.dialWG.Done()
		defer m.dialing.Add(-1) // after the link is in the pool: never a gap
		release, ok := m.gate.acquireIf(ctx, valid)
		if !ok {
			return
		}
		defer release()
		if !valid() { // re-checked after the start spacing
			return
		}
		l, err := m.dialer.DialLink(ctx)
		if err != nil {
			if m.failStreak.Add(1) >= dialFailRun || m.alive() == 0 {
				m.dialEpoch.Add(1)
			}
			why := err.Error()
			m.dialErr.Store(&why)
			m.dialFails.Add(1)
			return
		}
		m.failStreak.Store(0)
		m.mu.Lock()
		if ctx.Err() != nil || m.closing.Load() {
			m.mu.Unlock()
			l.Close()
			return
		}
		id := m.linkSeq
		m.linkSeq++
		m.noteArrivalLocked(m.now())
		m.links = append(m.links, m.newManaged(l, id, m.now()))
		m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
		m.mu.Unlock()
		if replacement {
			m.replLog.log("mtcp: dialed replacement link %d (make-before-break)", id)
		} else {
			m.dialedN.Add(1)
		}
		if m.OnLink != nil {
			go m.OnLink(l)
		}
	}()
}

// drainTick closes retiring links that have emptied and reclaims long-idle
// connections on retiring links. An empty link is taken out of the pool under
// the same lock Pick uses, so no new user can land on it, and closed outside
// the lock with a little jitter. In reverse the close also waits until the
// exit knows the lower target (so it retires the slot instead of redialing),
// until the link is old enough to have learned it, and never while the exit is
// found to redial what is retired or cannot take pool control at all.
func (m *LinkManager) drainTick() {
	now := m.now()
	drainIdle := time.Duration(m.drainIdle.Load())
	m.mu.Lock()
	guard := true
	if m.accept {
		ok := 0 // links whose pool control has had time to be refused and was not
		for _, ml := range m.links {
			if ml.link.Alive() && !ml.poolRefused.Load() && now.Sub(ml.born) >= retireAfterDrop {
				ok++
			}
		}
		guard = now.Sub(m.targetDropAt) >= retireAfterDrop && ok > 0 && !now.Before(m.noCloseUntil)
	}
	var closing, reclaim []*managedLink
	var held []string
	heldN := 0
	maxCloses := closesPerTick(m.retiringLocked())
	kept := m.links[:0]
	for _, ml := range m.links {
		if !ml.retiring || ml.draining || !ml.link.Alive() {
			kept = append(kept, ml)
			continue
		}
		if ml.retireSince.IsZero() { // set retiring elsewhere without a time: its age is from now
			ml.retireSince = now
		}
		empty := ml.users.Load() == 0 && ml.link.Active() == 0
		if guard && len(closing) < maxCloses && empty &&
			(!m.accept || now.Sub(ml.born) >= retireAfterDrop) &&
			(!ml.bornSpare || now.Sub(ml.born) >= bornSpareGrace) &&
			retireSafeEdgeOK(ml, now) { // l508h HS2_L508_RETIRESAFE (lb_l508g_retiresafe.go)
			closing = append(closing, ml)
			continue
		}
		if !empty {
			ml.rsZero = time.Time{} // l508h: not empty: the quiet clock starts again
		}
		kept = append(kept, ml)
		if m.b339GraceLocked(ml, now) { // HS2_B339_CUTGRACE: a short cut closes nothing (b339.go)
			b339Stat.graceHeld.Add(1)
		} else if drainIdle > 0 && ml.open > 0 && ml.reclaiming.CompareAndSwap(false, true) {
			reclaim = append(reclaim, ml)
		}
		if age := now.Sub(ml.retireSince); age >= heldLogFirst && (ml.heldLogAt.IsZero() || now.Sub(ml.heldLogAt) >= heldLogEvery) {
			ml.heldLogAt = now
			heldN++
			if len(held) >= 4 { // at hundreds of links: a few examples and a count
				continue
			}
			if n := max(ml.open, int(ml.users.Load())); n > 0 {
				held = append(held, fmt.Sprintf("link %d retiring %s: held by %d open connection(s), %d active", ml.id, fmtDur(age), n, ml.flowing))
			} else {
				held = append(held, fmt.Sprintf("link %d retiring %s: empty but kept up — the exit would redial it (no pool control, or its min_links is above this server's target)", ml.id, fmtDur(age)))
			}
		}
	}
	m.links = kept
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	m.l560NoteLinksLocked()
	if m.accept {
		kept := m.retireCloses[:0]
		for _, c := range m.retireCloses {
			if now.Sub(c) <= churnWindow {
				kept = append(kept, c)
			}
		}
		m.retireCloses = kept
		for range closing {
			m.retireCloses = append(m.retireCloses, now)
		}
	}
	cutClosed := false
	for _, ml := range closing {
		if ml.cutDrain {
			ml.cutDrain, ml.cutLate, cutClosed = false, false, true
		}
		if ml.turn {
			ml.turn, cutClosed = false, true
		}
	}
	ctlChanged := false
	if cutClosed && m.accept {
		d := m.replacingLocked()
		ctlChanged = d != m.ctlDrain
		m.ctlDrain = d
	}
	up := m.aliveLocked()
	S, R := m.countsLocked()
	var strict map[*managedLink]bool // HS2_RETIRE_KEEP_IDLE: links still on the old rules
	keepLog := ""
	if retireKeepIdle {
		strict = m.retireStrictLocked(reclaim, up)
		if now.Sub(m.retireKeepLogAt) >= retireKeepLogEvery {
			heldL, heldC := 0, 0
			for _, ml := range m.links {
				if ml.retiring && ml.link.Alive() && ml.open > 0 {
					heldL++
					heldC += ml.open
				}
			}
			if heldL > 0 {
				m.retireKeepLogAt = now
				keepLog = fmt.Sprintf("mtcp: retire keep: %d retiring link(s) kept for %d open connection(s) (idle ones reclaimed after %s; %d up, max %d, %d on old rules)",
					heldL, heldC, fmtDur(retireKeepThreshold(drainIdle)), up, m.max, len(strict))
			}
		}
	}
	m.mu.Unlock()
	if keepLog != "" {
		m.log("%s", keepLog)
	}
	if ctlChanged {
		m.notifyCtl() // before the closes: the exit should not redial a cut-drained link's slot
	}

	what := "link"
	if m.accept {
		what = "reverse link"
	}
	for i, ml := range closing {
		left := len(closing) - i - 1 // closed in this batch after this one
		m.closeLog.log("mtcp: %s %d retired: its connections ended (%s after retiring) — now %d up (%d serving, %d retiring)",
			what, ml.id, fmtDur(now.Sub(ml.retireSince)), up+left, S, R+left)
		go func(l Link) {
			time.Sleep(closeJitter())
			l.Close() // DropLink then finds nothing and stays quiet
		}(ml.link)
	}
	cutForced, evacLeft := 0, evacPerTick
	for _, ml := range reclaim {
		if evacDue(ml, now) && evacLeft > 0 && now.Sub(ml.retireSince) < cutDrainForce { // HS2_LB_EVAC (lb_evac.go)
			n := min(evacPerLink, evacLeft)
			evacLeft -= n
			go m.evacLight(ml, now, n, time.Sleep)
			continue
		}
		force := now.Sub(ml.retireSince) >= retireForce
		idle := drainIdle
		if retireKeepIdle && !strict[ml] && !ml.cutDrain {
			force, idle = false, retireKeepThreshold(drainIdle)
		}
		if !force && ml.cutDrain && now.Sub(ml.retireSince) >= cutDrainForce && cutForced < cutDrainForcePerTick {
			force = true // a few cut-drained links a tick: their users reconnect gradually, not as one burst
			cutForced++
			go func(ml *managedLink) { m.forcedCut.Add(m.reclaimIdle(ml, now, drainIdle, true)) }(ml)
			continue
		}
		if l509CutIdleHold(ml.cutDrain, force, now.Sub(ml.retireSince)) { // HS2_L509_CUTIDLE_S (l509_cutidle.go)
			ml.reclaiming.Store(false)
			continue
		}
		go m.reclaimIdle(ml, now, idle, force)
	}
	for _, h := range held {
		m.log("mtcp: %s", h)
	}
	if n := m.evacuated.Load(); n > 0 && now.Sub(m.evacLogAt) >= 10*time.Second {
		m.evacuated.Add(-n)
		m.evacLogAt = now
		m.log("mtcp: lb evac: %d light connection(s) closed between requests on cut-path links (%d since start) — they reconnect onto good paths; heavy ones stay (passed over: %d copy-only, %d busy, %d mid-request)", n, m.evacTotal.Load(), evacSkipCopy.Swap(0), evacSkipBusy.Swap(0), evacSpared.Swap(0))
	}
	if heldN > len(held) {
		m.log("mtcp: %d more retiring links held %s+ (same reasons)", heldN-len(held), fmtDur(heldLogFirst))
	}
	if n := m.reclaimed.Load(); n > 0 && now.Sub(m.reclaimLogAt) >= time.Minute {
		m.reclaimed.Add(-n)
		f := m.forced.Swap(0)
		fc := min(m.forcedCut.Swap(0), f)
		m.reclaimLogAt = now
		if f > 0 {
			var parts []string
			if f > fc {
				parts = append(parts, fmt.Sprintf("%d on links retiring %s+", f-fc, fmtDur(retireForce)))
			}
			if fc > 0 {
				parts = append(parts, fmt.Sprintf("%d on cut-path links retiring %s+", fc, fmtDur(cutDrainForce)))
			}
			m.log("mtcp: closed %d connection(s) on retiring links: %d idle for over %s, %d trickling (not flowing): %s — they reconnect onto serving links",
				n, n-f, fmtDur(drainIdle), f, strings.Join(parts, ", "))
		} else {
			if retireKeepIdle { // HS2_RETIRE_KEEP_IDLE: the 5 m rule only above max_links or on cut paths
				m.log("mtcp: closed %d connection(s) idle on retiring links (retire keep: over %s; over %s above max_links / on cut paths)", n, fmtDur(retireKeepThreshold(drainIdle)), fmtDur(drainIdle))
			} else {
				m.log("mtcp: closed %d connection(s) idle for over %s on retiring links", n, fmtDur(drainIdle))
			}
		}
	}
}

// closesPerTick is how many empty retiring links drainTick closes per tick:
// 2 for up to 64 retiring links, a 32nd of them above that (at most 8), so a
// pool shrinking from hundreds is back down in about a minute of closes
// rather than five.
func closesPerTick(retiring int) int {
	return min(max(maxClosesPerTick, (retiring+31)/32), 8)
}

// retiringLocked counts live retiring links. Caller holds m.mu.
func (m *LinkManager) retiringLocked() int {
	n := 0
	for _, ml := range m.links {
		if ml.retiring && ml.link.Alive() {
			n++
		}
	}
	return n
}

// reclaimIdle closes, with FIN, the connections on a retiring link that have
// not moved a byte for drainIdle — and, once the link has been retiring for
// retireForce (force), those that are not flowing either. A connection that
// moves anything between being chosen and being closed is spared. Closing a
// stream can block, so this runs in its own goroutine, one per link at a time.
func (m *LinkManager) reclaimIdle(ml *managedLink, now time.Time, idle time.Duration, force bool) (forced int64) {
	defer ml.reclaiming.Store(false)
	ir, ok := ml.link.(idleReclaimer)
	if !ok {
		return 0
	}
	cands := ir.idleStreams(now, idle, idleReclaimMax)
	idleN := len(cands)
	if sr, ok := ml.link.(slowReclaimer); ok && force && len(cands) < idleReclaimMax {
		seen := map[*countedStream]bool{}
		for _, c := range cands {
			seen[c.cs] = true
		}
		for _, c := range sr.slowStreams(idleReclaimMax) {
			if len(cands) >= idleReclaimMax {
				break
			}
			if !seen[c.cs] {
				cands = append(cands, c)
			}
		}
	}
	for i, c := range cands {
		if i > 0 {
			time.Sleep(closeJitter())
		}
		if c.cs.bytes.Load() != c.snap {
			continue
		}
		c.cs.Close()
		m.reclaimed.Add(1)
		if i >= idleN {
			m.forced.Add(1)
			forced++
		}
	}
	return forced
}

// runAccept maintains the reverse-edge pool. It never dials: it runs the same
// autopilot and publishes the serving count for the exit (which dials) over the
// pool-control channel (exit_pool.go / openPoolCtl), retires surplus links
// exactly like the direct pool, and routes users away from soft-bad links and
// drops them — the exit then redials a fresh one to keep its count.
func (m *LinkManager) runAccept(ctx context.Context) {
	if b399On.Load() {
		go m.b399Loop(ctx) // HS2_B399_STALLPICK
	}
	tick := time.NewTicker(healthTick)
	defer tick.Stop()
	for n := 1; ; n++ {
		select {
		case <-ctx.Done():
			m.closeAll()
			return
		case <-tick.C:
			m.sampleHealth()
			if !zduDraining.Load() { // ZDU B6: no autopilot / poolctl target from a draining old edge (zdu_drainmode.go)
				m.reconcile(ctx, m.decideTarget())
			}
			m.drainTick()
			m.sweepReverse()
			m.publishStats()
			if linkSpreadLog && n%5 == 0 { // every 10 s (lab diagnostic)
				if line := m.spreadLine(); line != "" {
					m.log("%s", line)
				}
			}
		}
	}
}

// sweepReverse drops dead links and drains degraded ones on the reverse edge.
// A degraded serving link's replacement is asked of the exit at once: the count
// it is sent (ctlTarget) includes the draining links whose slot is replaced.
func (m *LinkManager) sweepReverse() {
	now := m.now()
	m.mu.Lock()
	var logs []string
	var closing []Link
	var reclaim []*managedLink
	alive := m.links[:0]
	for _, ml := range m.links {
		if !ml.link.Alive() {
			closing = append(closing, ml.link)
			logs = append(logs, fmt.Sprintf("reverse link %d down: %s", ml.id, linkDownReason(ml.link)))
			continue
		}
		if ml.degraded && !ml.draining {
			ml.draining, ml.drainReplace, ml.retiring, ml.drainSince = true, !ml.retiring, false, now
			if ml.drainReplace {
				logs = append(logs, fmt.Sprintf("reverse link %d degraded — draining; the exit is asked for a replacement", ml.id))
			} else {
				logs = append(logs, fmt.Sprintf("reverse link %d degraded — draining (it was retiring: not replaced)", ml.id))
			}
		}
		if ml.draining {
			d, note, r := m.drainStepLocked(ml, now, "reverse link")
			if note != "" {
				logs = append(logs, note)
			}
			if d {
				closing = append(closing, ml.link)
				continue
			}
			if r {
				reclaim = append(reclaim, ml)
			}
		}
		alive = append(alive, ml)
	}
	m.links = alive
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	m.r39MarkLocked()
	// The exit holds as many links as it is told, up to its ceiling; an older
	// exit (no pool control) holds a fixed count. A link it cannot add is a
	// slot a draining link must give back.
	room := 0
	if m.growable {
		room = m.exitCeilingLocked() - len(m.links)
	}
	back := m.slotsBackLocked(now, room, 0)
	for _, ml := range back {
		closing = append(closing, ml.link)
	}
	if note := slotBackNote("reverse link", back); note != "" {
		logs = append(logs, note)
	}
	d := m.replacingLocked()
	changed := d != m.ctlDrain
	m.ctlDrain = d
	m.mu.Unlock()
	if changed {
		m.notifyCtl() // before the closes: the exit should not redial a slot it is told to drop
	}
	for _, l := range closing {
		l.Close()
	}
	for _, s := range logs {
		m.downLog.log("mtcp: %s", s)
	}
	m.reclaimStalled(reclaim, now)
}

// drainStepLocked is what a draining (degraded) link calls for now: drop it
// (no user left, or degraded for maxDrainActive), or close its stalled
// connections (degraded for maxDrain), with the line to log when a step is
// first taken. Caller holds m.mu.
func (m *LinkManager) drainStepLocked(ml *managedLink, now time.Time, what string) (drop bool, note string, reclaim bool) {
	age := now.Sub(ml.drainSince)
	users := ml.users.Load()
	switch {
	case users == 0:
		return true, "", false
	case age > maxDrainActive && ml.r39HoldsLocked(now): // r39 HS2_R39_HOLDLONE (lm_r39_holdlone.go)
		return false, "", ml.drainReclaim.CompareAndSwap(false, true)
	case age > maxDrainActive:
		return true, fmt.Sprintf("%s %d degraded for %s — closed with its %d remaining connection(s) (they reconnect onto healthy links)",
			what, ml.id, fmtDrain(maxDrainActive), users), false
	case age > maxDrain || ml.stuck:
		if !ml.drainNoted && ml.stuck {
			ml.drainNoted = true
			note = fmt.Sprintf("%s %d stuck — its connections that moved no data for %s are closed now (they reconnect onto healthy links); those still moving data stay %s at most",
				what, ml.id, fmtDrain(drainStall), fmtDrain(maxDrainActive))
		}
		if !ml.drainNoted {
			ml.drainNoted = true
			note = fmt.Sprintf("%s %d degraded for %s — its connections that moved no data for %s (idle or stuck) are closed now (they reconnect onto healthy links); those still moving data (%d active) stay until they end, %s at most",
				what, ml.id, fmtDrain(maxDrain), fmtDrain(drainStall), ml.flowing, fmtDrain(maxDrainActive))
		}
		return false, note, ml.drainReclaim.CompareAndSwap(false, true)
	}
	return false, "", false
}

// fmtDrain is fmtDur that keeps the seconds of a drain step past a minute
// (fmtDur rounds 90 s to "2m").
func fmtDrain(d time.Duration) string {
	if d >= time.Minute && d%time.Minute != 0 {
		return d.Truncate(time.Second).String()
	}
	return fmtDur(d)
}

// drainHeadroom is how far over max the pool may go while degraded links
// drain: heal's replacements, and the draining links that keep users still
// moving data, together never more than an eighth over max (at least 2).
func drainHeadroom(n int) int { return max(2, (n+7)/8) }

// slotsBackLocked picks the draining links that must give their slot back and
// removes them from the pool. Past maxDrain a draining link keeps only users
// still moving data, and only while the pool can be refilled without its slot:
// when it is short of serving links (retiring ones count: they come back first)
// by more than the room it has left (room: links it can still add beyond the
// inflight ones being dialed), the oldest close as before — their users
// reconnect onto the links that take their place. Caller holds m.mu.
func (m *LinkManager) slotsBackLocked(now time.Time, room, inflight int) []*managedLink {
	serving, retiring := m.countsLocked()
	need := int(m.target.Load()) - serving - retiring - inflight - max(room, 0)
	if need <= 0 {
		return nil
	}
	var cand []*managedLink
	for _, ml := range m.links {
		if ml.draining && ml.link.Alive() && (now.Sub(ml.drainSince) > maxDrain || ml.stuck) && !ml.r39HoldsLocked(now) {
			cand = append(cand, ml)
		}
	}
	if len(cand) == 0 {
		return nil
	}
	sort.Slice(cand, func(i, j int) bool { return cand[i].drainSince.Before(cand[j].drainSince) })
	cand = cand[:min(need, len(cand))]
	gone := make(map[*managedLink]bool, len(cand))
	for _, ml := range cand {
		gone[ml] = true
	}
	kept := m.links[:0]
	for _, ml := range m.links {
		if !gone[ml] {
			kept = append(kept, ml)
		}
	}
	m.links = kept
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	return cand
}

// slotBackNote is the one log line for the draining links closed to free
// their slots ("" for none).
func slotBackNote(what string, back []*managedLink) string {
	if len(back) == 0 {
		return ""
	}
	ids, users := make([]string, 0, 4), 0
	for i, ml := range back {
		users += int(ml.users.Load())
		if i < 4 {
			ids = append(ids, fmt.Sprint(ml.id))
		}
	}
	if len(back) > 4 {
		ids = append(ids, fmt.Sprintf("+%d more", len(back)-4))
	}
	return fmt.Sprintf("%d degraded %s(s) (%s) closed with their %d remaining connection(s): the pool is at its ceiling and needs their slots (they reconnect onto healthy links)",
		len(back), what, strings.Join(ids, ", "), users)
}

// exitCeilingLocked is the most links the reverse exit will hold: the lower
// of the two servers' ceilings. Caller holds m.mu.
func (m *LinkManager) exitCeilingLocked() int {
	hi := m.max
	if pm := m.peerMaxLocked(); pm > 0 && pm < hi {
		hi = pm
	}
	return hi + int(m.stripeOver.Load()) // HS2_MCONN_STRIPE_HEADROOM: the exit with the key follows
}

// replacingLocked counts the live draining links whose slot is being
// replaced (they were serving when they degraded). Caller holds m.mu.
func (m *LinkManager) replacingLocked() int {
	n := 0
	for _, ml := range m.links {
		if ml.draining && ml.drainReplace && ml.link.Alive() && !ml.zduOld {
			n++
		}
	}
	return n + m.cutDrainingLocked() + m.turningLocked()
}

// ctlTarget is the link count the reverse exit is asked to hold: the serving
// target plus the draining links whose slot is being replaced, so a degraded
// link's replacement is dialed at once (make-before-break, as heal does on the
// direct edge) and the draining link can keep its users still moving data. The
// exit clamps it to its ceiling; slotsBackLocked handles that case.
func (m *LinkManager) ctlTarget() int {
	t := m.Target()
	if t <= 0 {
		return t
	}
	m.mu.RLock()
	d := m.ctlDrain
	m.mu.RUnlock()
	return t + d + m.zduForeignTerm(time.Now) + m.zduBoostTerm() // HS2_ZDU foreign-drain term (zdu_exit.go), handover boot (zdu_gate.go)
}

// reclaimStalled closes, with FIN, the connections on the given draining links
// that have moved no data for drainStall — idle ones, and on a stuck link
// every one (a connection that moves anything between being chosen and being
// closed is spared) — and logs the count once a minute. A connection whose
// data still passes, however little, stays: closing an SSH session being typed
// in or a game's slow beat would cut an active user. Each close runs on its
// own: the app sees its connection end at once,
// but the FIN frame waits for the link's writer, and on a stuck link that is
// smux's 30 s open/close timeout — one close after another would keep most
// users waiting minutes. The link is not picked again until all have returned.
func (m *LinkManager) reclaimStalled(links []*managedLink, now time.Time) {
	for _, ml := range links {
		m.mu.RLock()
		capped := ml.r39CapLocked(now)
		m.mu.RUnlock()
		go func(ml *managedLink) {
			defer ml.drainReclaim.Store(false)
			ir, ok := ml.link.(idleReclaimer)
			if !ok {
				return
			}
			var wg sync.WaitGroup
			held := 0
			if l := r39LinkOf(ml.link); l != nil && r39On.Load() {
				ml.r39Scan(l, capped)
			}
			for i, c := range ir.idleStreams(now, drainStall, math.MaxInt) {
				if i > 0 {
					time.Sleep(drainCloseGap)
				}
				if c.cs.bytes.Load() != c.snap || !r39MayClose(c.cs, capped, &held) {
					continue
				}
				m.stalled.Add(1)
				wg.Add(1)
				go func() {
					defer wg.Done()
					c.cs.Close()
				}()
			}
			wg.Wait()
		}(ml)
	}
	m.mu.Lock()
	n := m.stalled.Load()
	logNow := n > 0 && now.Sub(m.stalledLogAt) >= time.Minute
	if logNow {
		m.stalled.Add(-n)
		m.stalledLogAt = now
	}
	m.mu.Unlock()
	if logNow {
		m.log("mtcp: closed %d connection(s) on degraded links that moved no data for %s — they reconnect onto healthy links", n, fmtDur(drainStall))
		if s := r39Line(); s != "" {
			m.log("%s", s)
		}
	}
}

// drainCloseGap spaces the closes of a degraded link's stalled connections:
// short, since its users should reach a healthy link soon, but not one burst.
const drainCloseGap = 20 * time.Millisecond

// reap takes links that died out of the pool and logs each with its reason.
// The pool is refilled to its serving target by reconcile in the same tick
// (a retiring link is brought back first), so idle connections no longer
// decide how many links are redialed.
func (m *LinkManager) reap() {
	m.mu.Lock()
	alive := m.links[:0]
	var dead []*managedLink
	for _, ml := range m.links {
		if ml.link.Alive() {
			alive = append(alive, ml)
		} else {
			dead = append(dead, ml)
		}
	}
	m.links = alive
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	if len(dead) > 0 {
		m.notePartialLossLocked(m.now(), len(dead), len(alive))
	}
	if len(alive) == 0 {
		// No link left: the exit that answered may have restarted with
		// another table, so links whose own answer is late must not go by it.
		m.exitInfo.Store(nil)
	}
	m.mu.Unlock()
	now := m.now()
	for _, ml := range dead {
		ml.link.Close()
		m.downLog.log("mtcp: link %d down: %s", ml.id, linkDownReason(ml.link))
		if hint := m.shortLived.note(now.Sub(ml.born)); hint != "" {
			m.log("mtcp: %s", hint)
		}
	}
}

// shortLivedLinks notices a path that lets a TCP link come up and then kills
// it (the Iran border does this to TCP after ~10 KB): several links in a row
// dead within shortLinkLife. It says so once, with the way out, instead of an
// endless column of "link down: timed out".
type shortLivedLinks struct {
	run    int
	hinted bool
}

const (
	shortLinkLife = 20 * time.Second
	shortLinkRun  = 3
)

// note takes one dead link's lifetime and returns the hint when it is due.
func (s *shortLivedLinks) note(life time.Duration) string {
	if life >= shortLinkLife {
		s.run, s.hinted = 0, false
		return ""
	}
	s.run++
	if s.run < shortLinkRun || s.hinted {
		return ""
	}
	s.hinted = true
	return fmt.Sprintf("%d links in a row died within %s of coming up — this path lets TCP start and then kills it (common on the Iran border after ~10 KB); the tun over icmp transport (tun → icmp) does not use TCP on the wire", s.run, shortLinkLife)
}

// pickKey orders candidate links for a new user connection; smaller is better.
// An unpressed link comes first; then the one with the fewest flows actually
// moving data (counting connections placed since the last sample, so a burst
// in one tick still spreads); then the fewest open connections, which spreads
// idle ones and limits how many one link's death resets. A fresh link has key
// zero and takes the next flows. The simulator uses the same ordering.
//
// With HS2_PICK_CLASS=1 an unpressed link that carries no heavy stream (a
// download: heavyRate) comes before one that does. A connection cannot move
// once placed, and whether it will be a download or a game is not known when
// it opens; but a loss on a link stalls every stream on it until TCP's
// retransmit arrives, so an interactive flow next to a download inherits the
// download's loss stalls (in the lab: echo p50 ~177 ms on a link of its own,
// ~320 ms beside a download, 1% loss). Keeping new connections off the links
// that already carry downloads halves the time interactive flows spend next
// to one in a placement simulation (32.7% → 16.7% of their time, 8 links;
// 21% → 7.8%, 32 links) and spreads the downloads more evenly as well (the
// most on one link 1.53 → 1.07). Predicting a new connection's kind from its
// client IP did worse at a realistic accuracy (CGNAT) and piled the
// downloads onto few links.
type pickKey struct {
	cutNew  bool // HS2_LB_CUT_NONEW: on a path the dialing side reports cut (steerCutNewLocked)
	pressed bool
	path    uint8 // HS2_LB_STEER: steerRankLocked (0 when off)
	heavy   bool
	load    int
	users   int
}

// pickClass: HS2_PICK_CLASS=1 (see pickKey); on with the lane too.
var pickClass bool // HS2_PICK_CLASS=1 or pickLane > 0 (loadEnvKeys)

// pickLane: HS2_PICK_LANE — while downloads run, the autopilot keeps this
// many serving links free of them (autopilot.decide), and pickKey sends new
// connections there first. On its own the ordering cannot help: the pool is
// sized to ~per_link active flows a link, so every link carries a download
// and none is free (in the lab, 12 of 12 runs with 1% loss put a game that
// started beside running downloads at ~300 ms). With a few free links: 0 of
// 8, echo p50 ~176 ms, p95 halved, download throughput the same.
// "on" (or any other word) is laneDefault, a number is used up to laneMax;
// unset, "", "0" or "off" is off.
var pickLane int // loadEnvKeys

// heavyBacklog: HS2_HEAVY_BACKLOG=1 — a stream is heavy (pickKey, the lane,
// the autopilot's lane floor) while it builds a queue (backlogChunk), not
// merely while it is fast: a steady call that never waits stays in the lane.
var heavyBacklog bool // loadEnvKeys

// linkProbation: HS2_LINK_PROBATION=1 lets a degraded link that comes right
// stop draining (sampleHealth) instead of cutting its users at maxDrain.
var linkProbation bool // loadEnvKeys

// probationOnce: HS2_PROBATION_ONCE=1 — a link gets probation once: one that
// recovered and is degraded again drains as without probation. On the main
// tunnel at peak 27% of the verdicts were repeats on the same link (recovered,
// then degraded again) and 26% of the connections cut were on such links: a
// link on a lossy path that comes right for 10 s is not a link that stays
// right.
var probationOnce = os.Getenv("HS2_PROBATION_ONCE") == "1"

// probationTicks: samples running a draining link must look right again.
const probationTicks = 5

// laneDefault is what the lab measured best. Two free links gave the whole
// gain (a game starting 8 s into 8 downloads at 1% loss: echo p50 299 →
// 176 ms, p95 413 → 199 ms; often with no extra link at all), and with 64
// downloads on every link no worse than none. Eight gave the same gain, six
// more links, and with 64 downloads a higher echo p50 (171 → 204 ms, p=0.05):
// every extra link is one more BBR flow filling the path's queue.
const laneDefault = 2

// laneMax caps a configured lane.
const laneMax = 8

func parseLane(v string) int {
	switch v = strings.TrimSpace(v); v {
	case "", "0", "off":
		return 0
	}
	n, err := strconv.Atoi(v)
	switch {
	case err != nil || n < 0:
		return laneDefault
	case n > laneMax:
		return laneMax
	}
	return n
}

func (a pickKey) less(b pickKey) bool {
	if a.cutNew != b.cutNew {
		return !a.cutNew // fl107: a cut path last, even when every other link is pressed
	}
	if a.pressed != b.pressed {
		return !a.pressed
	}
	if a.path != b.path {
		return a.path < b.path
	}
	if a.heavy != b.heavy {
		return !a.heavy
	}
	if a.load != b.load {
		return a.load < b.load
	}
	return a.users < b.users
}

// newPickKey builds a link's key. Pressure is measured a few seconds late
// (2 of 3 samples), so an unpressed link that has already taken half of
// perLink new connections within that window counts as pressed until its
// measurement catches up: a burst spreads over every link instead of piling
// onto the few that looked free. recentPicks covers the last pickWindow
// samples, picks only the current one.
func newPickKey(pressed bool, flowing, picks, recentPicks, users, perLink int) pickKey {
	return pickKey{pressed: pressed || recentPicks >= max(1, perLink/2), load: flowing + picks, users: users}
}

// pickWindow is how many samples of placements count toward the burst cap.
const pickWindow = 3

func (ml *managedLink) recentPicks() int {
	n := ml.curPicks()
	for _, p := range ml.pickHist {
		n += p
	}
	return n
}

// Pick returns the best link for a NEW user connection, and a release func to
// call when that user disconnects. Choosing and counting happen under one
// lock, so N connections arriving together land on N different links. Ties
// are broken at random so load does not pile onto the oldest link.
//
// Pick never waits: a new user connection made while the pool refills after a
// start or a total loss goes through pickHeld instead (refill.go).
func (m *LinkManager) Pick() (Link, func(), bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	chosen := m.pickLocked(0)
	if chosen == nil {
		return nil, func() {}, false
	}
	m.placeLocked(chosen)
	return chosen.link, m.releaseFor(chosen), true
}

// placeLocked counts a new user connection on ml. Caller holds m.mu.
func (m *LinkManager) placeLocked(ml *managedLink) {
	ml.users.Add(1)
	ml.picks++
	ml.steer.picksAll++
	m.users.Add(1)
}

// releaseFor is the release func of a connection placed on ml.
func (m *LinkManager) releaseFor(ml *managedLink) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			ml.users.Add(-1)
			m.users.Add(-1)
		})
	}
}

// pickLocked chooses among serving links first; if there are none, a healthy
// retiring link (better than refusing the user); and only if every link is
// degraded or draining, one of those. limit > 0 skips links that already have
// that many open user connections (the refill hold's cap); 0 = no limit.
// Caller holds m.mu.
func (m *LinkManager) pickLocked(limit int) *managedLink {
	ml, _ := m.pickLockedFP(limit)
	return ml
}

// pickLockedFP is pickLocked, also returning the chosen link's fast-path
// placement count as read while ranking it (lm_fastpick.go re-checks it). It
// only reads the pool, so a caller holding m.mu for reading may call it.
func (m *LinkManager) pickLockedFP(limit int) (*managedLink, int32) {
	return m.pickLockedSkipFP(limit, nil)
}

// pickLockedSkipFP is pickLockedFP leaving out every link in skip (b449h: the
// links a user open just failed on). nil skip: pickLockedFP exactly.
func (m *LinkManager) pickLockedSkipFP(limit int, skip []Link) (*managedLink, int32) {
	// HS2_LB_STEER: the path this connection should take (lb_auto2.go).
	sk := newSkipIndex(skip) // l536 HS2_L536_AVOIDSET (mconn_l536_avoidset.go)
	drawn := m.steerDrawLocked(false, func(ml *managedLink) bool {
		return ml.link.Alive() && m.infoReadyLocked(ml) && ml.serving() && (limit <= 0 || int(ml.users.Load()) < limit) && !stripeOn(ml) && !sk.has(ml.link)
	})
	// g400 (ZDU): tier 1 (a healthy retiring link) takes the current
	// generation's links only; an older generation's healthy link (peerOld)
	// comes after them, in tier 2: a flow placed there keeps the old exit
	// draining (zdu392: UDP flows opened at a storm second, when no new link
	// was in tier 0, held the old Kharej to its next storm). Key off: zduOld
	// is never set, tiers 1 and 2 hold the same links, the choice is as before.
	for pass := touPass0(); pass < touPasses+4; pass++ { // the first touPasses: lb_toulast.go
		var chosen *managedLink
		var chosenFP int32
		var best pickKey
		ties := 0
		for _, ml := range m.links {
			if !ml.link.Alive() || !m.infoReadyLocked(ml) || len(skip) > 0 && sk.has(ml.link) {
				continue
			}
			if limit > 0 && int(ml.users.Load()) >= limit || stripeGuardSkip(ml, limit) { // HS2_MCONN_STRIPE_RES_GUARD
				continue
			}
			tier, not := touPass(pass, ml)
			if not {
				continue
			}
			switch tier {
			case 0:
				if ml.retiring || ml.degraded || ml.draining || ml.suspect || ml.zduOld {
					continue
				}
			case 1:
				if ml.degraded || ml.draining || ml.suspect || ml.zduOld {
					continue
				}
			case 2:
				if ml.degraded || ml.draining || ml.suspect {
					continue
				}
			}
			fp := ml.fpPicks.Load()
			picks := ml.picks + int(fp)
			k := newPickKey(ml.pressed, ml.flowing, picks, picks+ml.histPicks(), int(ml.users.Load()), m.perLink)
			k.heavy = pickClass && (ml.heavy > 0 || stripeOn(ml))
			k.pressed = k.pressed || stripeGuardPressed(ml) // HS2_MCONN_STRIPE_RES_GUARD (mconn_stripe_resguard.go)
			k.path = m.steerRankLocked(ml, drawn)
			k.cutNew = m.steerCutNewLocked(ml) || m.upThinLastLocked(ml, k.path)
			if stripeOn(ml) {
				k.path = stripeSteerRank // HS2_MCONN_STRIPE: after every path's other links
			}
			switch {
			case chosen == nil || k.less(best):
				chosen, chosenFP, best, ties = ml, fp, k, 1
			case !best.less(k):
				ties++
				if pickTie(ties) {
					chosen, chosenFP = ml, fp
				}
			}
		}
		if chosen != nil {
			if stripeLog {
				stripeNoteLight(chosen)
			}
			return chosen, chosenFP
		}
	}
	return nil, 0
}

// linkObs is what sampleHealth reads from one link outside the pool lock.
type linkObs struct {
	alive      bool
	rd, wr     uint64
	blocked    int64
	ts         tcpStat
	tsOK       bool
	peerSeen   bool
	peerLoss   *peerLossRec
	rec        *statsRec
	statsState int32
	fs         flowSnap
	ctrlWait   time.Duration // how long its oldest control ping has waited (stuck.go)
	ctrlAns    int64         // ctrlNow when the last ping that got its own answer was sent (0: none)
	wedged     bool          // its reader was parked on a full receive buffer lately (stuck.go)
}

// sampleHealth measures every link once per tick and builds the autopilot's
// sample:
//
//   - throughput per link and in total;
//   - active flows (per-stream rate EWMA) and open connections;
//   - pressure: whether the link's sender is blocked by the path — upload from
//     this side's own writer and TCP_INFO, download from the exit's records
//     (kindStats), each sticky over 2 of 3 samples;
//   - loss: a link actively moving data and retransmitting more than lossFrac
//     of its packets for degradeStreak samples is flagged degraded. The
//     activity gate (activeBytes) keeps an idle link from being condemned.
//
// Socket reads and per-stream bookkeeping happen outside the pool lock; the
// results are applied under it.
func (m *LinkManager) sampleHealth() {
	now := m.now()
	dt := healthTick
	if !m.lastSampleAt.IsZero() {
		if d := now.Sub(m.lastSampleAt); d > time.Millisecond {
			dt = d
		} else {
			dt = time.Millisecond
		}
	}
	m.lastSampleAt = now
	recentWin := time.Duration(m.drainIdle.Load())
	if recentWin <= 0 {
		recentWin = drainIdleDefault
	}

	m.mu.RLock()
	snap := append([]*managedLink(nil), m.links...)
	m.mu.RUnlock()
	obs := make(map[*managedLink]*linkObs, len(snap))
	for _, ml := range snap {
		o := &linkObs{alive: ml.link.Alive()}
		obs[ml] = o
		if !o.alive {
			continue
		}
		if fs, ok := ml.link.(flowSource); ok {
			o.fs = fs.flowStats(now, dt, recentWin)
		} else {
			o.fs.open = int(ml.link.Active())
		}
		if ml.mtr != nil {
			o.rd, o.wr, o.blocked = ml.mtr.rdBytes.Load(), ml.mtr.wrBytes.Load(), ml.mtr.wrBlocked.Load()
			o.ts, o.tsOK = linkTCPStatsOf(ml.link)
			ccRefreshLink(ml, o.ts, o.tsOK) // us200 (link_ccrefresh.go)
			o.peerSeen = ml.mtr.peerSeen.Load()
			o.peerLoss = ml.mtr.peerLoss.Load()
			o.rec = ml.mtr.peer.Load()
			o.statsState = ml.mtr.statsState.Load()
			o.ctrlWait = ctrlWaitOf(ml.mtr)
			o.ctrlAns = ml.mtr.ctrlAnsweredSent.Load()
			hn := int32(o.fs.heavy)
			if hn == 0 && stripeOn(ml) {
				hn = 1 // a stripe link (or one set aside for it) is heavy for the lane, used or not
			}
			ml.mtr.heavyN.Store(hn) // for the TUN lane (HS2_L3_LANE)
			if g := ml.mtr.guard; g != nil {
				if p := g.parkedAt.Load(); p != 0 && ctrlNow()-p < int64(stuckWait) {
					o.wedged = true
				}
			}
		}
	}

	if censor.Active() { // censor351 (censor351_edge.go): read-only copies; nothing when off
		if m.accept { // the reverse edge only: the dialing side has LB.measure
			co := make([]censorEdgeObs, 0, len(snap))
			for _, ml := range snap {
				if o := obs[ml]; o != nil && o.alive && o.tsOK {
					co = append(co, censorEdgeObs{ml, o.ts})
				}
			}
			m.censorEdgeTick(now, co)
		}
	}

	// The other server's kernel TCP memory, from its links' latest records
	// (mempressure.go): the guard reads it too.
	peerPress := false
	for _, o := range obs {
		if r := o.rec; r != nil && r.flags&statsFlagMemPressure != 0 && now.Sub(r.at) <= statsStale {
			peerPress = true
			break
		}
	}
	peerMemPressure.Store(peerPress)
	press := memPressure()

	var logs []string
	rwndHint := false
	secs := dt.Seconds()
	perTick := func(b uint64) float64 { return float64(b) * healthTick.Seconds() / secs }
	s := apSample{now: now, open: int(m.users.Load())}
	nOK, nOld, poolOK, aged := 0, 0, 0, 0
	var stuckCand []stuckObs
	perPath := map[string]*pathStallCount{} // HS2_B337_PATHSTALL: waiting / prompt links per path (stuck_b337.go)
	pathCount := func(ml *managedLink) *pathStallCount {
		k := b337PathOf(ml)
		c := perPath[k]
		if c == nil {
			c = &pathStallCount{}
			perPath[k] = c
		}
		return c
	}
	var lossCand []lossObs
	var judgedLoss []lossJudged     // what every link judged this tick resends and moves
	var pressedRates []float64      // what each pressed link moves, bytes/s (its path\'s rate)
	degradedNow := 0                // links degraded (lossy or stuck), still up
	var answering []time.Duration   // control RTT of the busy links that answer promptly
	var answeringMoved []float64    // ... what each moved this tick
	lastAns := int64(math.MinInt64) // ... and when the latest ping they got answered went out
	busyN := 0                      // links carrying traffic (or waiting to), for the log
	waitingN := 0                   // links waiting stuckWait+ while moving under activeBytes
	stuckNow := 0                   // links found stuck before, still up (draining)

	m.mu.Lock()
	m.zduRefreshLocked() // ZDU peerOld marks (zdu_counts.go): nothing when off
	// The path was slow for most links lately, or they are still getting
	// over it (stuck.go): neither a stuck wait nor a burst of retransmits
	// says anything about one link then — TCP resends what the slow spell
	// held back as it recovers. As of the last tick; this one's is applied
	// to the verdicts after the loop.
	calm := (m.stuckSlowAt.IsZero() || now.Sub(m.stuckSlowAt) >= m.stuckRecoverFor()) && !press
	for _, ml := range m.links {
		o := obs[ml]
		if o == nil { // arrived after the snapshot: counted, measured next tick
			if ml.link.Alive() {
				if !ml.zduOld { // ZDU: not in the autopilot's link counts (zdu_counts.go)
					s.links = append(s.links, apLink{id: ml.id, serving: ml.serving(), retiring: ml.retiring, servingSince: ml.servingSince})
				}
			}
			continue
		}
		if !o.alive {
			continue
		}
		if m.steer != nil {
			m.steer.note(ml, o)
		}
		ml.foldFastPicksLocked() // HS2_LM_FASTPICK (lm_fastpick.go): write lock, no fast picker runs
		copy(ml.pickHist[1:], ml.pickHist[:len(ml.pickHist)-1])
		ml.pickHist[0], ml.picks = ml.picks, 0
		ml.flowing, ml.open, ml.recent, ml.heavy = o.fs.flowing, o.fs.open, o.fs.recent, o.fs.heavy
		if o.fs.last.After(ml.lastByte) {
			ml.lastByte = o.fs.last
		}
		if now.Sub(ml.born) >= retireAfterDrop { // old enough to have been refused
			aged++
			if !ml.poolRefused.Load() {
				poolOK++
			}
		}
		if ml.mtr != nil {
			switch o.statsState {
			case statsOK:
				nOK++
			case statsUnsupported:
				nOld++
			}
		}
		if ml.mtr != nil {
			if o.rd != ml.prevRd || !ml.sampled && o.rd > 0 {
				ml.lastRx, ml.rxSeen = now, true
			}
			wasSuspect := ml.suspect
			after, ref := suspectAfter, ml.lastRx
			if q := ml.mtr.quiet; q != nil { // HS2_QUIET_IDLE: an idle link may be quiet
				lax := q.lenient()
				ref = ml.quietW.ref(lax, ml.lastRx, now)
				if lax {
					after = quietSilent
				}
			}
			ml.suspect = ml.rxSeen && now.Sub(ref) >= after
			if ml.suspect && !wasSuspect {
				logs = append(logs, fmt.Sprintf("link %d: nothing received for %s — not used for new connections until it answers", ml.id, fmtDur(now.Sub(ml.lastRx))))
			}
			if deadCarrier(ml.mtr) { // lb_tou.go
				ml.suspect = true
			}
		}
		if ml.mtr == nil || !ml.sampled {
			if ml.mtr != nil {
				ml.prevRd, ml.prevWr, ml.prevBlocked = o.rd, o.wr, o.blocked
				ml.prevRetrans, ml.prevBusy, ml.prevRwnd = o.ts.retrans, o.ts.busyUs, o.ts.rwndUs
				ml.sampled = true
				ml.prevSegsOut = o.ts.segsOut
				if o.peerLoss != nil {
					ml.prevPeer = *o.peerLoss
				}
			}
			ml.pressed = false
			if !ml.zduOld {
				s.links = append(s.links, ml.apLink())
			}
			s.flowing += ml.flowing
			continue
		}
		dRd := o.rd - ml.prevRd
		dWr := o.wr - ml.prevWr
		dUp := o.ts.retrans - ml.prevRetrans
		dBlocked := o.blocked - ml.prevBlocked
		upRwnd := 0.0
		if o.tsOK && o.ts.chronoValid && o.ts.busyUs > ml.prevBusy && o.ts.rwndUs >= ml.prevRwnd {
			upRwnd = float64(o.ts.rwndUs-ml.prevRwnd) / float64(o.ts.busyUs-ml.prevBusy)
		}
		dSegsOut := o.ts.segsOut - ml.prevSegsOut // uint32: wraps safely
		if o.ts.segsOut == 0 || ml.prevSegsOut == 0 {
			dSegsOut = 0 // the kernel does not count them: bytes / mss instead
		}
		ml.prevRd, ml.prevWr, ml.prevBlocked = o.rd, o.wr, o.blocked
		ml.prevRetrans = o.ts.retrans
		ml.prevBusy, ml.prevRwnd = o.ts.busyUs, o.ts.rwndUs
		ml.prevSegsOut = o.ts.segsOut

		// Throughput.
		ml.rate = float64(dRd+dWr) / secs
		dom := float64(max(dRd, dWr)) / secs
		ml.rates[ml.nSamples%len(ml.rates)] = ml.rate
		ml.doms[ml.nSamples%len(ml.doms)] = dom
		ml.nSamples++
		ml.rate10 = mean(ml.rates[:min(ml.nSamples, len(ml.rates))])
		ml.sustained = 0
		if ml.nSamples >= len(ml.doms) {
			ml.sustained = ml.doms[0]
			for _, d := range ml.doms[1:] {
				ml.sustained = min(ml.sustained, d)
			}
		}
		if ml.goodput == 0 {
			ml.goodput = ml.rate
		} else {
			ml.goodput = gpAlpha*ml.rate + (1-gpAlpha)*ml.goodput
		}

		// Upload pressure: this side's writer waited for the network.
		rawUp := perTick(dWr) >= pressMinBytes && float64(dBlocked)/float64(dt) >= pressBlocked && upRwnd < rwndShareMax
		ml.upHist = (ml.upHist<<1 | b2u(rawUp)) & 7
		// Download pressure: the exit's writer waited for the network.
		if ml.consumeRecord(o.rec, now) {
			rwndHint = true
		}
		up := bits.OnesCount8(ml.upHist) >= 2
		dn := o.statsState == statsOK && bits.OnesCount8(ml.dnHist) >= 2 && now.Sub(ml.lastRecAt) <= statsStale
		ml.pressed = ml.serving() && (up || dn)
		if ml.pressed && !ml.degraded && !ml.draining {
			pressedRates = append(pressedRates, dom)
		}
		// Ask the exit for a fresh record only while the link moves data, so
		// an idle link carries no extra periodic beat.
		if perTick(dRd+dWr) >= pressMinBytes {
			pollStats(ml.mtr)
		}

		// Loss. A direction is "bad" when it is actively moving data and
		// resending more than lossFrac of its segments (lossOf, stuck.go):
		// upload per tick from local TCP_INFO, download per pong window from
		// the exit's retransmits against what came in over the same window,
		// each with its own streak. Not judged while the path is slow for
		// most links or getting over it (calm): in the load test 4-8 links
		// resending what a squeeze held back were drained just after each
		// (main: 1-2); it takes degradeStreak fresh samples after.
		if !ml.degraded && !ml.draining {
			up := judgeUpLoss(o.tsOK, dWr, dUp, dSegsOut, secs)
			dn, _ := ml.judgeDownLoss(o.peerLoss)
			// A quiet sample (too little moved to judge, or a pong window
			// still open) keeps a streak whose last bad sample is recent: a
			// lossy link whose traffic dips under activeBytes now and then
			// was never judged three times running (a real server: one of
			// two links at 20% loss not drained in 150 s).
			switch {
			case !calm:
				ml.upStreak = 0
			case up.bad():
				ml.upStreak++
				ml.upBadAt = now
			case up.judged || now.Sub(ml.upBadAt) > lossQuietKeep:
				ml.upStreak = 0
			}
			switch {
			case !calm:
				ml.dnStreak = 0
			case dn.bad():
				ml.dnStreak++
				ml.dnBadAt = now
			case dn.judged || now.Sub(ml.dnBadAt) > lossQuietKeep:
				ml.dnStreak = 0
			}
			ml.lowStreak = max(ml.upStreak, ml.dnStreak)
			if up.judged || dn.judged {
				ml.lossFrac = max(up.frac(), dn.frac())
				w := worse(up, dn)
				judgedLoss = append(judgedLoss, lossJudged{frac: w.frac(), rate: w.rate, path: mlPath(ml)})
			}
			// judged after the loop, if this tick is calm too
			if (ml.upStreak >= degradeStreak && up.bad()) || (ml.dnStreak >= degradeStreak && dn.bad()) {
				lossCand = append(lossCand, lossObs{ml: ml, up: up, dn: dn})
			}
		}
		if ml.degraded && ml.link.Alive() {
			degradedNow++
		}
		// Stuck (stuck.go): its traffic has waited stuckWait or more for an
		// answer while too little moves for the loss rule to judge it.
		moved := perTick(dRd + dWr)
		busy := moved >= ctrlBusyBytes
		if ml.stuck && ml.link.Alive() {
			stuckNow++
		}
		// Waiting: its traffic has waited stuckWait+ while it moves under
		// activeBytes, streak or not. Only such links count against the path
		// (the slow test after the loop) — not one answering in 2-6 s, nor a
		// heavy one waiting behind its own load, nor one that never answers
		// (an older exit): those say nothing about the path, and counting
		// them let a few lossy or heavy links hold off both rules for good.
		waits := !ml.degraded && !ml.draining && !o.wedged && o.ctrlWait >= stuckWait && moved < activeBytes
		if waits {
			waitingN++
			pathCount(ml).wait++
		}
		if waits || busy && !ml.degraded && !ml.draining && o.ctrlAns != 0 {
			busyN++
		}
		if waits && !ml.suspect {
			ml.stuckStreak++
			if ml.stuckStreak >= stuckStreak {
				stuckCand = append(stuckCand, stuckObs{ml: ml, wait: o.ctrlWait, moved: dRd + dWr, perTick: moved, sent: ctrlNow() - int64(o.ctrlWait)})
			}
		} else {
			ml.stuckStreak = 0
			// Evidence that the path works (stuck.go): a link carrying traffic
			// that answers promptly now — an idle one answers quickly through
			// any squeeze, having nothing queued — what it moves, and when its
			// last answered ping went out.
			if rtt := time.Duration(ml.mtr.rttMicros.Load()) * time.Microsecond; busy && !ml.degraded && !ml.draining && !ml.suspect && o.peerSeen &&
				o.ctrlWait < stuckPrompt && rtt < stuckPrompt && o.ctrlAns != 0 {
				answering = append(answering, rtt)
				pathCount(ml).prompt++
				answeringMoved = append(answeringMoved, moved)
				lastAns = max(lastAns, o.ctrlAns)
			}
		}
		// Probation (HS2_LINK_PROBATION): a draining link is still judged, and
		// one that has come right — its loss back under the rule's bar, or a
		// stuck one answering promptly again, for probationTicks running on
		// a calm path — stops draining before its users are cut. Degraded
		// used to be for good: a link hit by a momentary loss burst cut its
		// idle connections at maxDrain and its active ones — a call, a game —
		// at maxDrainActive, however soon it recovered. It retires instead:
		// no new connections, its own stay, and heal or the autopilot can put
		// it back into service; its replacement is already up.
		once := probationOnce && ml.recovered
		if once && linkProbation && ml.draining && ml.degraded && !ml.probationDenied {
			ml.probationDenied = true // a second drain: no second probation
			noteProbationOnceDenied()
		}
		if linkProbation && !once && ml.draining && ml.degraded && ml.link.Alive() && now.Sub(ml.drainSince) < maxDrainActive {
			up := judgeUpLoss(o.tsOK, dWr, dUp, dSegsOut, secs)
			dn, _ := ml.judgeDownLoss(o.peerLoss)
			var good, bad bool
			if ml.stuck {
				good = busy && o.ctrlAns != 0 && o.ctrlWait < stuckPrompt
				bad = o.ctrlWait >= stuckWait
			} else {
				good = (up.judged || dn.judged) && !up.bad() && !dn.bad()
				bad = up.bad() || dn.bad()
			}
			switch {
			case !calm || bad:
				ml.healStreak = 0
			case good:
				ml.healStreak++
			}
			if ml.healStreak >= probationTicks {
				why := "its loss is back under the bar"
				if ml.stuck {
					why = "it answers promptly again"
				}
				logs = append(logs, fmt.Sprintf("link %d recovered: %s for %s — draining stopped after %s; its %d connection(s) stay, it takes no new ones (retiring)",
					ml.id, why, fmtDur(probationTicks*healthTick), fmtDur(now.Sub(ml.drainSince)), ml.users.Load()))
				ml.degraded, ml.draining, ml.stuck, ml.drainNoted, ml.drainReplace = false, false, false, false, false
				ml.retiring, ml.retireSince, ml.healStreak, ml.recovered = true, now, 0, true
				ml.upStreak, ml.dnStreak, ml.lowStreak, ml.stuckStreak = 0, 0, 0, 0
			}
		}
		s.G += ml.rate
		s.flowing += ml.flowing
		if !ml.zduOld {
			s.links = append(s.links, ml.apLink())
		}
	}
	logs = m.pathSilentMark(now, logs) // HS2_LB_PATH_SILENT (lb_pathsilent84.go); nothing when off
	// The path is slow when two or more links wait (stuckWait+, moving
	// little) and they outnumber the busy links that answer promptly: the
	// path or the other server, slow or down for most — moving users between
	// links would not help, so none is drained (logged once a minute), nor
	// judged for loss, nor for as long again after (stuckRecoverFor: TCP
	// backed off through it and resumes up to that long after; judged
	// earlier, links still waiting look stuck while they are only
	// recovering — in the load test 27 links drained just after a 60 s
	// squeeze, 400 more users cut, none helped, and after a 120 s one a link
	// resumed 65 s later by itself). Counting who answers keeps a minority of
	// stuck links (4 of 10 at night, say) from passing for a slow path. It is
	// slow too when links wait and the ones that answer promptly take
	// stuckInflate times their usual time (stuck.go, rttFloor): a congested
	// path, where light links still answer within stuckPrompt and outnumber
	// the heavy ones backing off — in the load test a 30 s squeeze from 190
	// to 60 Mbit/s over 300 links drained 33 of those as stuck, the others
	// answering in 1.1-1.4 s against their usual 0.11 s.
	var promptMed time.Duration
	if len(answering) > 0 {
		sort.Slice(answering, func(i, j int) bool { return answering[i] < answering[j] })
		promptMed = answering[len(answering)/2]
	}
	usual := m.promptFloor.base()
	if len(answering) >= stuckBaseMinN {
		m.promptFloor.note(now, promptMed)
	}
	inflated := usual > 0 && len(answering) >= stuckBaseMinN && promptMed > max(stuckInflateFloor, stuckInflate*usual)
	// Kernel TCP memory pressure on either server (mempressure.go) squeezes
	// every socket there: what the links do then is not theirs either.
	slow := press || waitingN >= 2 && (waitingN > len(answering) || inflated)
	if slow {
		if m.stuckSlowAt.IsZero() || now.Sub(m.stuckSlowAt) >= m.stuckRecoverFor() {
			m.stuckSlowFor = 0 // a new spell
		}
		m.stuckSlowFor += dt
		m.stuckSlowAt = now
	}
	recovering := !m.stuckSlowAt.IsZero() && now.Sub(m.stuckSlowAt) < m.stuckRecoverFor()
	// Loss verdicts (loss.go, lossVerdicts): only a link resending well
	// above the busy links around it, and at most drainHeadroom draining at
	// a time — when most busy links resend this much it is the path (or a
	// per-connection throttle every link meets), not those links.
	if !recovering {
		logs = append(logs, m.lossVerdicts(now, lossCand, judgedLoss, pressedRates, degradedNow)...)
	} // else: from the next tick on their streaks restart (calm)
	if press && now.Sub(m.stuckMassLogAt) >= time.Minute {
		m.stuckMassLogAt = now
		where := "this server"
		if !tcpMemPressure.Load() {
			where = "the other server"
		}
		logs = append(logs, fmt.Sprintf("kernel TCP memory on %s is above its pressure mark — every socket there is squeezed, not the links: none is judged (look for stalled readers)", where))
	} else if slow && now.Sub(m.stuckMassLogAt) >= time.Minute {
		m.stuckMassLogAt = now
		if waitingN > len(answering) {
			logs = append(logs, fmt.Sprintf("%d of %d busy links have waited %s+ for an answer and only %d answer promptly — the path or the other server is slow, not those links: none is drained",
				waitingN, busyN, fmtDur(stuckWait), len(answering)))
		} else {
			logs = append(logs, fmt.Sprintf("%d of %d busy links have waited %s+ for an answer and the %d that answer promptly take ~%dms, %.0f× their usual ~%dms — the path is congested, not those links: none is drained",
				waitingN, busyN, fmtDur(stuckWait), len(answering), promptMed.Milliseconds(), float64(promptMed)/float64(usual), usual.Milliseconds()))
		}
	}
	// A stuck link is degraded only if another link carrying traffic answers
	// promptly now and got an answer to a ping sent after this link's oldest
	// one went out — a whole round trip that started later (a pong merely
	// arriving later proves nothing: it may have left before an outage) — and
	// it moves under stuckMoveFloor or half of what those links move: a link
	// whose users wait while it moves its share is waiting on its own load
	// (the path is full), not on a throttle. At most drainHeadroom stuck
	// links drain at a time, the longest waits first.
	if len(answering) > 0 && !recovering {
		med := promptMed
		sort.Float64s(answeringMoved)
		share := max(stuckMoveFloor, answeringMoved[len(answeringMoved)/2]/2)
		sort.Slice(stuckCand, func(i, j int) bool { return stuckCand[i].wait > stuckCand[j].wait })
		room := drainHeadroom(m.max) - stuckNow
		stalled := b337StalledPaths(perPath) // HS2_B337_PATHSTALL (stuck_b337.go)
		b337Stat.paths.Add(int64(len(stalled)))
		hyst := m.b339HoldPathsLocked(stalled, now) // HS2_B339_PATHHYST (b339.go)
		held := 0
		for _, c := range stuckCand {
			if lastAns <= c.sent || c.perTick >= share || room <= 0 {
				continue
			}
			if b339Hold(stalled, hyst, c) {
				held++
				continue
			}
			room--
			c.ml.degraded, c.ml.stuck, c.ml.pressed = true, true, false
			logs = append(logs, fmt.Sprintf("link %d stuck: its traffic has waited %s for an answer while it moved %s in %s (the other links answer in ~%dms) — draining",
				c.ml.id, fmtDur(c.wait), fmtBytes(c.moved), fmtDur(dt), med.Milliseconds()))
		}
		if held > 0 && now.Sub(m.b337LogAt) >= time.Minute {
			m.b337LogAt = now
			logs = append(logs, b337HoldLog(stalled, perPath, held))
		}
	}
	// Growable unless every link old enough to have been refused pool control
	// was refused (a pre-pool-control exit); while all links are fresh, as at
	// start, assume it can.
	s.growable = !m.accept || aged == 0 || poolOK > 0
	noPool := m.growable && !s.growable && !m.noPoolLogged
	if noPool {
		m.noPoolLogged = true
	}
	m.growable = s.growable
	m.b327Bump()        // HS2_B327_PICKLIST: flags, flowing, heavy, pressure changed
	if m.steer != nil { // HS2_LB_STEER (lb_auto2.go)
		m.steerTickLocked(now, dt)
		logs = append(logs, m.steer.takeLogs()...)
	}
	m.mu.Unlock()
	m.sample = s

	switch {
	case nOK+nOld == 0:
		m.exitStats = ""
	case nOld == 0:
		m.exitStats = "ok"
	case nOK == 0:
		m.exitStats = "older exit: download pressure unknown"
	default:
		m.exitStats = "partial"
	}
	for _, l := range logs {
		m.log("mtcp: %s", l)
	}
	if noPool {
		m.log("mtcp: the exit has no pool control (older hs2) — the link count is fixed by its rev_links until it is upgraded")
	}
	if rwndHint && now.Sub(m.rwndHintAt) >= rwndHintEvery {
		m.rwndHintAt = now
		m.log("mtcp: downloads are limited by this server's receive side (a slow reader or small tcp_rmem), not the path — more links would not help")
	}
}

// consumeRecord turns a fresh exit record into one download-pressure sample:
// over the time between it and the previous record, did the exit's writer wait
// for the network while moving real data, and not because this side's receive
// window was full? A gap longer than statsGap re-baselines. It reports whether
// the sample would have been pressure but for the receive window (a tuning
// hint). Caller holds m.mu.
func (ml *managedLink) consumeRecord(rec *statsRec, now time.Time) (rwndHint bool) {
	if rec == nil || (ml.haveRec && rec.seq == ml.lastRec.seq) {
		return false
	}
	p, had := ml.lastRec, ml.haveRec
	ml.lastRec, ml.haveRec = *rec, true
	if !had {
		return false
	}
	if rec.mono <= p.mono || rec.tx < p.tx || rec.txBlocked < p.txBlocked {
		ml.dnHist = 0
		return false
	}
	dt := time.Duration(rec.mono - p.mono)
	if dt > statsGap {
		ml.dnHist = 0
		return false
	}
	perTick := float64(rec.tx-p.tx) * healthTick.Seconds() / dt.Seconds()
	blk := float64(rec.txBlocked-p.txBlocked) / float64(dt)
	rwnd := 0.0
	if rec.chrono() && p.chrono() && rec.busy > p.busy && rec.rwnd >= p.rwnd {
		rwnd = float64(rec.rwnd-p.rwnd) / float64(rec.busy-p.busy)
	}
	limited := perTick >= pressMinBytes && blk >= pressBlocked
	raw := limited && rwnd < rwndShareMax
	ml.dnHist = (ml.dnHist<<1 | b2u(raw)) & 7
	ml.lastRecAt = rec.at
	if ml.lastRecAt.IsZero() {
		ml.lastRecAt = now
	}
	return limited && !raw
}

func (ml *managedLink) apLink() apLink {
	return apLink{
		id: ml.id, serving: ml.serving(), retiring: ml.retiring && ml.link.Alive(),
		servingSince: ml.servingSince, pressed: ml.pressed,
		rate: ml.rate, rate10: ml.rate10, sustained: ml.sustained,
		flowing: ml.flowing, open: ml.open, heavy: ml.heavy,
	}
}

func b2u(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// heal performs make-before-break on degraded links: for each newly-degraded
// serving link it first brings a retiring link back into service, and only if
// there is none dials a replacement — so capacity never dips — then drops any
// draining link that has emptied or overstayed maxDrainActive. Its users are
// moved off it in steps (drainStepLocked): after maxDrain those that moved no
// data for drainStall are closed; those moving data stay until they end, while
// the pool can refill without the link's slot (slotsBackLocked).
func (m *LinkManager) heal(ctx context.Context) {
	now := m.now()
	m.mu.Lock()
	need := 0
	for _, ml := range m.links {
		if ml.degraded && !ml.draining {
			if !ml.retiring {
				need++
			}
			ml.draining, ml.drainReplace, ml.retiring, ml.drainSince = true, !ml.retiring, false, now
		}
	}
	var back []string
	for need > 0 {
		var best *managedLink
		for _, ml := range m.links {
			if ml.retiring && !ml.cutDrain && ml.link.Alive() && !ml.degraded && !ml.suspect && (best == nil || ml.open > best.open) {
				best = ml
			}
		}
		if best == nil {
			break
		}
		best.retiring, best.servingSince, best.heldLogAt = false, now, time.Time{}
		back = append(back, fmt.Sprint(best.id))
		need--
	}
	// Dial replacements before dropping anything (make-before-break) — but
	// at a pool of hundreds a lossy path degrades many links in the same tick,
	// and the replacements cross the same path: at most a quota per tick, and
	// never more than an eighth over max in total. The rest is refilled by
	// reconcile as the draining links leave, at the gate's pace.
	if m.dialer != nil && need > 0 {
		quota := drainHeadroom(m.max)
		room := m.max + quota - len(m.links) - int(m.dialing.Load())
		need = min(need, quota, max(room, 0))
	}
	m.mu.Unlock()
	if len(back) > 0 {
		m.log("mtcp: link(s) %s back in service to replace a degraded link", strings.Join(back, ","))
	}
	for i := 0; i < need && m.dialer != nil; i++ {
		m.queueDial(ctx, true)
	}

	m.mu.Lock()
	kept := m.links[:0]
	var drop []Link
	var notes []string
	var reclaim []*managedLink
	for _, ml := range m.links {
		if ml.draining {
			d, note, r := m.drainStepLocked(ml, now, "link")
			if note != "" {
				notes = append(notes, note)
			}
			if d {
				drop = append(drop, ml.link)
				continue
			}
			if r {
				reclaim = append(reclaim, ml)
			}
		}
		kept = append(kept, ml)
	}
	m.links = kept
	m.b327Bump() // HS2_B327_PICKLIST: the pool changed (lm_b327_picklist.go)
	m.r39MarkLocked()
	inflight := int(m.dialing.Load())
	freed := m.slotsBackLocked(now, m.max+drainHeadroom(m.max)-len(m.links)-inflight, inflight)
	for _, ml := range freed {
		drop = append(drop, ml.link)
	}
	n := len(m.links)
	m.mu.Unlock()
	for _, l := range drop {
		l.Close()
	}
	// At hundreds of links a lossy path degrades many at once: a few lines
	// and a count.
	for i, s := range notes {
		if i == 3 && len(notes) > 4 {
			m.log("mtcp: … and %d more degraded link(s) at the same step", len(notes)-3)
			break
		}
		m.log("mtcp: %s", s)
	}
	if note := slotBackNote("link", freed); note != "" {
		m.log("mtcp: %s", note)
	}
	m.reclaimStalled(reclaim, now)
	if len(drop) > 0 {
		m.log("mtcp: retired %d drained link(s), now %d", len(drop), n)
	}
}

func (m *LinkManager) count() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.links)
}

// dialRoom is how many links the pool may add: a draining link does not count
// against max (it leaves as its users end, and its slot is replaced), but all
// links together stay within max + drainHeadroom.
func (m *LinkManager) dialRoom() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.dialRoomLocked()
}

// dialRoomLocked is dialRoom for a caller holding m.mu.
func (m *LinkManager) dialRoomLocked() int {
	slotted, n := 0, 0
	for _, ml := range m.links {
		if ml.zduOld { // ZDU: an old generation's links hold no slot (zdu_counts.go)
			continue
		}
		n++
		if !ml.draining {
			slotted++
		}
	}
	c := m.ceilLocked() // HS2_MCONN_STRIPE_HEADROOM (mconn_stripe_headroom.go)
	return min(c-slotted, c+drainHeadroom(m.max)-n)
}

// Target is the number of serving links the autopilot currently wants; the
// reverse exit reads it over the pool-control channel to size its dial pool.
func (m *LinkManager) Target() int { return int(m.target.Load()) }

// PoolStats is a snapshot of the pattern for the live monitor. Fields are only
// ever added, so older readers keep working.
type PoolStats struct {
	Links    int     // live links now (serving + retiring + draining)
	Target   int     // serving links the autopilot wants
	Min, Max int     // envelope
	Users    int     // open user connections
	MbitPerS float64 // aggregate throughput, Mbit/s
	// Counted: Users, Flowing, MbitPerS and PeakMbit are this side's own
	// measurement (every side of this hs2 counts them; false only from code
	// that does not, so a display can say where the numbers live instead of
	// showing zero).
	Counted    bool
	Phase      string  // steady | scaling | probing | holding | shrinking (exit: following | listening)
	Saturated  bool    // some serving link is at its limit (= Pressed > 0)
	Serving    int     // links taking new connections
	Retiring   int     // links closing once their connections end
	HeldBy     int     // open connections still on retiring links
	HeldActive int     // ... of which actively moving data
	Flowing    int     // connections actively moving data
	Pressed    int     // serving links at their limit
	CapMbit    float64 // measured per-link limit, Mbit/s (0 = none seen)
	PeakMbit   float64 // last minute's peak throughput, Mbit/s
	Reason     string  // why the pattern is this size, with the numbers
	// Refill: new connections are held for a link with room while the pool
	// refills after a start or a total loss (or the last such episode's
	// summary, for a few minutes). "" = nothing to say.
	Refill     string
	NextProbeS int    // seconds until growth is tried again (holding), else 0
	ExitStats  string // "ok" | "partial" | "older exit: ..." | "" (unknown yet)
	PeerMax    int    // the OTHER server's link-pool ceiling as it reported it
	// (stream: kindInfo; datagram: pool-control frames). 0 = not known (an older
	// hs2 on the other server, no link up, or not exchanged yet). Display only.
	// Routes is what the other server reported about per-port routing (nil =
	// this pool does not carry it). Display only.
	Routes *PeerRoutes
	// LB is each multipath path's state (nil = lb off; dialing side only).
	LB []LBPathStat
	// Pairs (listening side): a row per (this side's IP, the dialer's IP)
	// pair — lb_paths there merges the dialer's IPs. Verdicts: the fast
	// auto's IP verdicts. Report: the dialing side's latest path report.
	Pairs    []LBPathView
	Verdicts []string
	Report   *LBReport
	// Paths is the per-path live view, on both sides (nil = lb off;
	// lbview.go), PathTotal its totals row and PathSide "dial" or "listen".
	Paths     []LBPathView
	PathTotal *LBPathView
	PathSide  string

	// Datagram pools (dgtun): what this side's carriers see on what they SEND
	// (the peer reports its loss) and what they receive.
	Datagram      bool
	LossPct       float64 // wire loss of what this side sends, pool-wide (rate-weighted)
	MaxLossPct    float64 // the worst active carrier's
	ParityPct     float64 // FEC parity per data byte, mean over active carriers
	FECAtCeiling  int     // active carriers whose parity is at its maximum
	FECRecovered  uint64  // received data rebuilt from parity (live carriers)
	FECLost       uint64  // received data lost for good (live carriers)
	RxDropped     uint64  // received datagrams dropped for a full carrier queue (live carriers)
	TunDrops      uint64  // tunnel packets dropped for a full carrier queue (since start)
	TunRead       uint64  // packets read from the tun (to send)
	SentPkts      uint64  // ... handed to a carrier and sent
	RecvPkts      uint64  // packets received from carriers
	TunWritten    uint64  // ... written to the tun
	DropNoCarrier uint64  // tun packets dropped: no live carrier
	DropQueueFull uint64  // tun packets dropped: the carrier's queue was full
	DropAged      uint64  // tun packets dropped: waited > 50 ms in a carrier's queue
	MuteClosed    uint64  // carriers closed for hearing nothing while others did (since start)
	// The TUN's TCP offloads (set by the caller): on, what the start log said
	// about them, and since start the kernel reads and the packets they gave,
	// the writes and the packets they carried, malformed kernel packets
	// dropped, and merged packets the kernel refused.
	TunOffload                            bool
	TunMode                               string
	TunReads, TunSegs, TunWrites, TunPkts uint64
	TunBad, TunRefused                    uint64
	Carriers                              string // per carrier: see dgPool.carrierLine
	// TCP reorder buffer before the TUN (live carriers): segments held behind a
	// gap, gaps that filled while held, and gaps given up after the hold.
	ReorderHeld, ReorderFilled, ReorderTimedOut uint64
	Policed                                     bool    // the pool is held under a policer cap (being tested or confirmed)
	PoliceConfirm                               bool    // the cap stretched the loss episodes: a confirmed policer
	PoliceCapMbit                               float64 // that cap, Mbit/s (wire: data + parity)
	// The pool's fair share per busy carrier (Mbit/s) and the standing
	// queue its busy carriers see (ms): see udpcarrier.Governor.
	ShareMbit, BusyQueueMs float64
	// The send stage since the last sample (live carriers): what the pacers
	// sent (Mbit/s), the share of the time the writers waited for pacer
	// room (mean per carrier), the mean fair-queue wait (ms), and the mean
	// socket write (µs: the syscall, and the shared socket's lock where there
	// is one) with datagrams per write.
	SendMbit, SendHeldPct, FQWaitMs, WriteUs, PerWrite float64
}

// publishStats stores the monitor snapshot at the end of a pool tick.
func (m *LinkManager) publishStats() {
	now := m.now()
	st := PoolStats{
		Min: m.min, Max: m.max,
		MbitPerS: mbitps(m.sample.G), Phase: m.dec.phase.String(), Reason: m.dec.reason,
		Flowing: m.sample.flowing, CapMbit: mbitps(m.ap.cCap), PeakMbit: mbitps(max(m.ap.gPeak, m.sample.G)),
		ExitStats: m.exitStats,
	}
	if m.pin.Load() == 0 && m.ap.next.After(now) && m.dec.phase == apHolding {
		st.NextProbeS = int(m.ap.next.Sub(now).Seconds() + 0.5)
	}
	m.stats.Store(&st)
}

// Stats returns a snapshot of the pool for monitoring: the counts are read
// live, the measurements come from the last pool tick.
func (m *LinkManager) Stats() PoolStats {
	st := PoolStats{Min: m.min, Max: m.max, Phase: apSteady.String(),
		Reason: fmt.Sprintf("starting — bringing up the first %d links", warmSize(m.min, m.max))}
	if p := m.stats.Load(); p != nil {
		st = *p
	}
	var routes *PeerRoutes
	older := false
	m.mu.RLock()
	for _, ml := range m.links {
		if !ml.link.Alive() {
			continue
		}
		st.Links++
		// Every link told us the exit's ceiling over kindInfo; they all carry
		// the same value, so the max over the live links is that number (0: no
		// link has exchanged yet, or the exit is an older hs2).
		if ml.mtr != nil {
			if v := int(ml.mtr.peerMax.Load()); v > st.PeerMax {
				st.PeerMax = v
			}
			// The exit's routing report: every link carries the same one.
			if pi := ml.mtr.peerInfo.Load(); pi != nil && pi.V2 {
				if routes == nil || !routes.Known {
					routes = exitRoutes(pi)
				}
			} else if ml.mtr.infoRefused.Load() || pi != nil {
				older = true // closed the exchange, or answered v1: an older exit
			}
		}
		switch {
		case ml.degraded || ml.draining:
		case ml.retiring:
			st.Retiring++
			st.HeldBy += ml.open
			st.HeldActive += ml.flowing
		default:
			st.Serving++
			if ml.pressed {
				st.Pressed++
			}
		}
	}
	m.mu.RUnlock()
	if m.gateInfo {
		if routes == nil {
			routes = &PeerRoutes{}
		}
		routes.Older = !routes.Known && older
		st.Routes = routes
	}
	m.mu.RLock()
	st.Refill = m.refillNoteLocked(m.now())
	m.mu.RUnlock()
	st.Target = int(m.target.Load())
	st.Users = int(m.users.Load())
	st.Saturated = st.Pressed > 0
	st.Counted = true
	return st
}

func (m *LinkManager) closeAll() {
	m.closing.Store(true)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, ml := range m.links {
		ml.link.Close()
	}
	m.links = nil
}
