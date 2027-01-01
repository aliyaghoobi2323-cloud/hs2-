package engine

import (
	"context"
	crand "crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// HS2_MCONN=1: a user TCP connection rides several sub-streams on different
// links of the pool (mConn, mconn.go) instead of one stream on one link, so a
// light connection never stalls behind a heavy one or behind one link's loss
// recovery, and a heavy one moves off the light links. This file is the
// tunnel side of it:
//
//   - Wire: a server announces capMConn over kindInfo only with the key on.
//     The edge opens kindMConn sub-streams only when the key is on AND the
//     exit announced capMConn; otherwise (and when no sub can be opened at
//     all) it uses the one kindTCP/kindTCPPort stream, byte for byte as
//     before. Every exit that has this code reads kindMConn whatever its key.
//     Sub header: [kindMConn][port u16][conn id u64][role u8]; role 0 is the
//     first sub (the exit creates the connection and dials the target), role
//     1 a join (the exit attaches it, holding it up to mconnJoinWait if it
//     came before role 0). Role 2 (lite, the exit announced capMConnRaw) is a
//     first sub whose bytes are raw until an upgrade (mconn_raw.go).
//   - Edge: the opener places every sub with the pool's own bookkeeping (a
//     sub counts as one user connection on its link and is released when it
//     closes). planeLight: a link that carries no heavy stream (the pool's
//     own heavy measure: heavyRate, or queue-building with HS2_HEAVY_BACKLOG),
//     the least loaded one; failing that, any other live link. planeBulk: a
//     link that already carries heavy streams and is not pressed, so the
//     downloads gather on few links and the others stay clean; failing that,
//     the least loaded link.
//   - Lane (autopilot, HS2_PICK_LANE): its floor is the serving links with a
//     heavy stream plus `lane` free ones. Bulk subs gathering on the links
//     that are already heavy keep that count, and with it the floor, low;
//     light subs avoid heavy links, so they land on the lane's free links.
//   - Exit: a table of open connections by id; each sub counts toward its
//     link's heavy streams (exitTraffic.openSub), the connection itself once
//     as a user connection.
//
// UDP and the TUN side channel are not touched.

// mconnOn: HS2_MCONN=1 or HS2_MCONN=lite (atomic so tests can switch it).
// mconnLite: HS2_MCONN=lite, the adaptive-redundancy mode (mconn.go, "lite").
var mconnOn, mconnLite atomic.Bool

func setMConnMode(v string) {
	mconnOn.Store(v == "1" || v == "lite")
	mconnLite.Store(v == "lite")
}

// mconnCap is the capMConn bit this server announces (0 with the key off, so
// its kindInfo bytes stay as before).
func mconnCap() uint8 {
	if mconnOn.Load() {
		return capMConn | capMConnRaw
	}
	return 0
}

const (
	mconnRoleFirst byte = 0
	mconnRoleJoin  byte = 1
	// mconnRoleFirstRaw: a lite first sub that carries the user's bytes raw
	// until an upgrade (mconn_raw.go); only to an exit announcing capMConnRaw.
	mconnRoleFirstRaw byte = 2
	mconnHdrLen            = 1 + 2 + 8 + 1

	// mconnFirstWait: how long the first sub waits for a link (as pickWait).
	// mconnNextWait: a later sub (a second light one, a bulk one) waits less;
	// the connection runs on what it has meanwhile.
	mconnFirstWait = 6 * time.Second
	mconnNextWait  = 2 * time.Second
	mconnPickGap   = 150 * time.Millisecond
)

// mconnJoinWait: how long the exit holds a join (role 1) that arrived before
// its connection's first sub. A variable so tests can shorten it.
var mconnJoinWait = 5 * time.Second

var errMConnNoLink = errors.New("mconn: no link for a sub")

// mconnHeader opens a sub on the wire.
func mconnHeader(port int, id uint64, role byte) []byte {
	if port < 0 || port > 65535 {
		port = 0
	}
	b := make([]byte, mconnHdrLen)
	b[0] = kindMConn
	binary.BigEndian.PutUint16(b[1:3], uint16(port))
	binary.BigEndian.PutUint64(b[3:11], id)
	b[11] = role
	return b
}

func newMConnID() uint64 {
	var b [8]byte
	crand.Read(b[:])
	return binary.BigEndian.Uint64(b[:])
}

// ---- counters (hs2 status) ------------------------------------------------

var mconnStat struct {
	open       atomic.Int64  // connections open (edge: users; exit: relays)
	light      atomic.Int64  // edge: subs open on light links
	bulk       atomic.Int64  // edge: subs open on bulk links
	exitSubs   atomic.Int64  // exit: subs attached (the plane is not on the wire)
	total      atomic.Uint64 // connections ever opened
	joinMissed atomic.Uint64 // exit: joins whose connection never came (or had ended)
}

// MConnSnap is the multi-link connections' state now (HS2_MCONN).
type MConnSnap struct {
	Open, SubsLight, SubsBulk, SubsExit int64
	Total, JoinMissed                   uint64
	// fx168/fx170: connections reset because their data was cut — exit
	// targets (mConn upload), edge users (mConn download), and either end
	// of the one-stream path
	TargetRst, UserRst, StreamRst uint64
	// hc183/hc213 half-close (halfclose.go): relays half-closed, of them
	// reset for halfCloseIdle, over halfCloseMax, ended because the peer
	// dropped its side, EOFs taken as a cut (the peer's "dropped" mark), and
	// relays waiting half-closed now
	HalfCloses, HalfCloseIdles, HalfCloseOver, HalfCloseGone, HalfCloseAborts uint64
	HalfOpen                                                                  int64
	// l527 (mconn_l527_rstcause.go): RST ends by cause/size/class (sent)
	// and by hint/size/class (recv); non-zero cells only, nil when none
	RstSent, RstRecv map[string]uint64
}

// MConnObserved returns the multi-link connection counters now.
func MConnObserved() MConnSnap {
	s := MConnSnap{Open: mconnStat.open.Load(), SubsLight: mconnStat.light.Load(), SubsBulk: mconnStat.bulk.Load(),
		SubsExit: mconnStat.exitSubs.Load(), Total: mconnStat.total.Load(), JoinMissed: mconnStat.joinMissed.Load(),
		TargetRst: mconnTargetRst.Load(), UserRst: mconnUserRst.Load(), StreamRst: streamLocalRst.Load(),
		HalfCloses: halfCloses.Load(), HalfCloseIdles: halfCloseIdles.Load(), HalfCloseOver: halfCloseOver.Load(),
		HalfCloseGone: halfCloseGone.Load(), HalfCloseAborts: halfCloseAborts.Load(), HalfOpen: halfOpenNow.Load()}
	s.RstSent, s.RstRecv = l527Snap()
	return s
}

func mconnPlaneGauge(p mPlane) *atomic.Int64 {
	if p != planeLight { // bulk, stripe
		return &mconnStat.bulk
	}
	return &mconnStat.light
}

// ---- edge: choosing a link for a sub --------------------------------------

// linkMConn: the exit on ml's link reads kindMConn. A link whose own kindInfo
// answer has not come yet goes by the pool's (as userStreamHeader).
func linkMConn(ml *managedLink, pool *peerInfo) bool {
	if ml.mtr == nil {
		return false
	}
	pi := ml.mtr.peerInfo.Load()
	if pi == nil && !ml.mtr.infoRefused.Load() {
		pi = pool
	}
	return pi.mconn()
}

func avoided(l Link, avoid []any) bool {
	k := avoidKey(l) // mem70: *mtcpLink entries are IDs (mconn_avoidkey.go)
	for _, a := range avoid {
		if a == k || a == any(l) {
			return true
		}
	}
	if l559MarkAvoids(l, avoid) { // rc15p14: the probe's link rule (l559_probe.go)
		return true
	}
	if zduOn.Load() {
		return zduPinAvoids(l, avoid) // ZDU generation pin (zdu_pin.go)
	}
	return false
}

// planeKey orders candidate links for a sub; smaller is better. class is the
// plane's own preference (light: no heavy stream; bulk: heavy and not
// pressed), then the pool's usual order (pickKey).
type planeKey struct {
	class int
	pk    pickKey
}

func (a planeKey) less(b planeKey) bool {
	if a.class != b.class {
		return a.class < b.class
	}
	return a.pk.less(b.pk)
}

func (m *LinkManager) planeKeyLocked(p mPlane, ml *managedLink) planeKey {
	return m.planeKeyFP(p, ml, ml.fpPicks.Load())
}

// planeKeyFP is planeKeyLocked with the link's fast-path placements read as
// fp (lm_fastpick.go).
func (m *LinkManager) planeKeyFP(p mPlane, ml *managedLink, fp int32) planeKey {
	picks := ml.picks + int(fp)
	k := planeKey{pk: newPickKey(ml.pressed, ml.flowing, picks, picks+ml.histPicks(), int(ml.users.Load()), m.perLink)}
	switch p {
	case planeBulk:
		// The pool's usual spread (pressed last, then least loaded): packing
		// the bulk subs onto the links that already carry downloads put 32
		// downloads on a few links, and under the path's loss one TCP link
		// carries only so much — 10% less throughput, and whatever shared
		// those links waited seconds (lab, 300 light + 32 bulk, 1% loss).
		// Light subs keep off downloads by their own order (pk.heavy).
	default:
		// The pool's own order (pickLocked with pickClass): a link that is
		// not pressed (nor took a burst of placements) first, then one with
		// no heavy stream, then the least loaded. "No heavy" must not come
		// before "not pressed": then every light sub piled onto the few
		// links without a download (300 light connections on 2–3 links in
		// the lab: a game's p50 81 → 381 ms and up to 7 s, 10% less
		// throughput).
		k.pk.heavy = ml.heavy > 0 || stripeOn(ml)
		k.pk.pressed = k.pk.pressed || stripeGuardPressed(ml) // HS2_MCONN_STRIPE_RES_GUARD (mconn_stripe_resguard.go)
	}
	return k
}

// pickPlane places a sub of plane p on a link not in avoid whose exit reads
// kindMConn, and returns the release func of that placement. Serving links
// first; then healthy retiring ones; then any (as pickLocked). Ties are
// broken at random.
func (m *LinkManager) pickPlane(p mPlane, avoid []any) (Link, func(), bool) {
	pool := m.exitInfo.Load()
	if lmFastPick.Load() {
		if l, rel, ok, done := m.pickPlaneFast(p, avoid, pool); done {
			return l, rel, ok // HS2_LM_FASTPICK (lm_fastpick.go)
		}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	ml := m.pickPlaneLocked(p, avoid, pool)
	if ml == nil {
		return nil, nil, false
	}
	if stripeLog && p == planeLight {
		stripeNoteLight(ml)
	}
	m.placeLocked(ml)
	return ml.link, m.releaseFor(ml), true
}

func (m *LinkManager) pickPlaneLocked(p mPlane, avoid []any, pool *peerInfo) *managedLink {
	ml, _, dup := m.pickPlaneLockedFP(p, avoid, pool)
	dup.count()
	return ml
}

// dupNote is where pickPlaneLockedFP's light sub went for countDupPath:
// dupNone (not counted), dupSame or dupOther.
type dupNote int8

const (
	dupNone dupNote = iota
	dupSame
	dupOther
)

func dupNoteOf(other bool) dupNote {
	if other {
		return dupOther
	}
	return dupSame
}

func (d dupNote) count() {
	if d != dupNone {
		countDupPath(d == dupOther, false)
	}
}

// pickPlaneLockedFP is pickPlaneLocked without the counting: it returns the
// link, its fast-path placements as read while ranking it, and the
// countDupPath note for the caller to record once the placement holds. It
// only reads the pool (a read lock is enough).
func (m *LinkManager) pickPlaneLockedFP(p mPlane, avoid []any, pool *peerInfo) (*managedLink, int32, dupNote) {
	if p != planeLight {
		ml, fp := m.pickPlaneTiersFP(p, avoid, pool, nil)
		return ml, fp, dupNone
	}
	if cs229MinPlace() && cs226LitePath() && !dupPathsOn { // cs229: original pick, re-pick only on a shared path
		return m.cs229LiteLocked(p, avoid, pool)
	}
	// HS2_DUP_PATHS (dup_paths.go): a light sub placed beside live ones goes
	// to another healthy path first.
	skip, healthy := m.dupPathsLocked(avoid)
	if healthy != nil && cs228Place() && !dupPathsOn { // HS2_DUP_PATHS=1 keeps its unconditional rule
		healthy = m.cs228PlaceQualLocked(skip, healthy) // cs228: no path worse than the primary's
	}
	if skip == nil {
		ml, fp := m.pickPlaneTiersFP(p, avoid, pool, nil)
		return ml, fp, dupNone
	}
	// Order: a link carrying no download on another path; then one carrying
	// no download on any path; then another path; then the usual pick. A
	// light copy behind a download waits in that download's queue, which
	// costs it more than sharing a path (lab: games did not improve while
	// the other path came first).
	otherPath := func(ml *managedLink) bool {
		return inPaths(healthy, ml) && !ml.degraded && !ml.draining && !ml.suspect && !m.pathCooledLocked(ml) &&
			!cs226LowLink(ml.link) // cs226: not a path the balancer lowered/cut
	}
	noDownload := func(ml *managedLink) bool {
		return ml.heavy == 0 && !stripeOn(ml) && !ml.degraded && !ml.draining && !ml.suspect
	}
	if healthy != nil {
		if ml, fp := m.pickPlaneTiersFP(p, avoid, pool, func(ml *managedLink) bool { return otherPath(ml) && noDownload(ml) }); ml != nil {
			return ml, fp, dupOther
		}
	}
	if ml, fp := m.pickPlaneTiersFP(p, avoid, pool, noDownload); ml != nil {
		return ml, fp, dupNoteOf(!inPaths(skip, ml))
	}
	if healthy != nil {
		if ml, fp := m.pickPlaneTiersFP(p, avoid, pool, otherPath); ml != nil {
			return ml, fp, dupOther
		}
	}
	ml, fp := m.pickPlaneTiersFP(p, avoid, pool, nil)
	if ml != nil {
		return ml, fp, dupNoteOf(!inPaths(skip, ml))
	}
	return nil, 0, dupNone
}

// pickPlaneTiers is pickPlaneLocked's search over the links ok accepts (nil:
// all); in the first pass (tier 0) ok only narrows the usual candidates.
func (m *LinkManager) pickPlaneTiers(p mPlane, avoid []any, pool *peerInfo, ok func(*managedLink) bool) *managedLink {
	ml, _ := m.pickPlaneTiersFP(p, avoid, pool, ok)
	return ml
}

// pickPlaneTiersFP is pickPlaneTiers, also returning the chosen link's
// fast-path placements as read while ranking it (lm_fastpick.go).
func (m *LinkManager) pickPlaneTiersFP(p mPlane, avoid []any, pool *peerInfo, ok func(*managedLink) bool) (*managedLink, int32) {
	if ok2 := l499PlaneOK(p, ok); ok2 != nil && m.l499AnyWaitingLocked() { // HS2_L499_WAITMS (l499_waitskip.go)
		if ml, fp := m.pickPlaneTiersFP0(p, avoid, pool, ok2); ml != nil {
			l499Stat.planeMoved.Add(1)
			return ml, fp
		}
		l499Stat.planeSame.Add(1)
	}
	return m.pickPlaneTiersFP0(p, avoid, pool, ok)
}

// pickPlaneTiersFP0 is pickPlaneTiersFP without the l499 wait skip.
func (m *LinkManager) pickPlaneTiersFP0(p mPlane, avoid []any, pool *peerInfo, ok func(*managedLink) bool) (*managedLink, int32) {
	// HS2_LB_STEER: the path this sub should take (light: the best paths).
	if p == planeLight && hasSkipCutMark(avoid) { // HS2_B340_SKIPCUT (lb_b340_skipcut.go)
		ok0 := ok
		ok = func(ml *managedLink) bool { return !rescueCutKey(ml.link) && (ok0 == nil || ok0(ml)) }
	}
	ax := newAvoidIndex(avoid) // l536 HS2_L536_AVOIDSET (mconn_l536_avoidset.go)
	drawn := m.steerDrawLocked(p == planeLight, func(ml *managedLink) bool {
		return ml.link.Alive() && m.infoReadyLocked(ml) && ml.up() && linkMConn(ml, pool) &&
			!ax.has(ml.link) && (ok == nil || ok(ml)) && !stripeOn(ml)
	})
	for pass := touPass0(); pass < touPasses+3; pass++ { // the first touPasses: lb_toulast.go
		var chosen *managedLink
		var chosenFP int32
		var best planeKey
		ties := 0
		for _, ml := range m.links {
			if !ml.link.Alive() || !m.infoReadyLocked(ml) {
				continue
			}
			if !linkMConn(ml, pool) || ax.has(ml.link) || ok != nil && !ok(ml) {
				continue
			}
			if ok != nil && pathGone(ml.mtr) {
				continue // a preference (no download on it, another path) must not refill an emptying link; the plain pick still may
			}
			tier, not := touPass(pass, ml)
			if not {
				continue
			}
			switch tier {
			case 0:
				if ml.retiring || ml.degraded || ml.draining || ml.suspect {
					continue
				}
			case 1:
				if ml.degraded || ml.draining || ml.suspect {
					continue
				}
			}
			fp := ml.fpPicks.Load()
			k := m.planeKeyFP(p, ml, fp)
			k.pk.path = m.steerRankLocked(ml, drawn)
			k.pk.cutNew = m.steerCutNewLocked(ml) || m.upThinLastLocked(ml, k.pk.path)
			if stripeOn(ml) {
				k.pk.path = stripeSteerRank // HS2_MCONN_STRIPE: after every path's other links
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
			if touLast(chosen.mtr) {
				touLastStat.joins.Add(1)
			}
			return chosen, chosenFP
		}
	}
	return nil, 0
}

// ---- edge: one user connection --------------------------------------------

// mconnSub is a sub as the edge opened it: closing it releases its place on
// the link (once).
type mconnSub struct {
	stream
	raw       bool // a raw first sub (mconnRoleFirstRaw)
	rescue    bool // ... opened with role 3 (HS2_MCONN_RESCUE, mconn_rescue.go)
	rescRec   bool // ... toward an exit announcing capExtMConnRescueRec (er97)
	closeHS   bool // its exit reads CLOSE-REQ (flagMConnCloseHS, mconn_closehs.go)
	h6        bool // a raw first sub toward an exit announcing capExtLiteH6 (b469n)
	plainJoin bool // opened with mconnRoleJoin: the exit may read it and not know the connection (lb_toufirst.go)
	hsLink    Link // l550 HS2_L550_HSPOOL: its link, for a flag learned after the open
	evacHS    bool // a stripe sub whose exit reads CLOSE-REQ (HS2_MCONN_STRIPE_EVAC_DOWN, mconn_stripe_evac.go)
	plane     mPlane
	once      sync.Once
	release   func()
	edge      *mconnEdge // forgets s when it closes (mem64)
}

func (s *mconnSub) mconnRaw() bool { return s.raw }

func (s *mconnSub) mconnCloseHS() bool { return s.l550LateHS() }

func (s *mconnSub) mconnRescue() bool { return s.rescue }

func (s *mconnSub) mconnRescueRec() bool { return s.rescRec }

// SetWriteDeadline cuts a raw write stuck on a dead sub (a rescue,
// mconn_rescue.go).
func (s *mconnSub) SetWriteDeadline(t time.Time) error {
	if d, ok := s.stream.(interface{ SetWriteDeadline(time.Time) error }); ok {
		return d.SetWriteDeadline(t)
	}
	return errors.ErrUnsupported
}

func (s *mconnSub) mconnEvacHS() bool { return s.evacHS }

// SetReadDeadline wakes a blocked raw read (mconn_raw.go). Only a raw first
// sub uses it, and only on a stream that has it (rawCapable).
func (s *mconnSub) SetReadDeadline(t time.Time) error {
	if d, ok := s.stream.(readDeadliner); ok {
		return d.SetReadDeadline(t)
	}
	return errors.ErrUnsupported
}

func (s *mconnSub) Close() error {
	err := s.stream.Close()
	s.once.Do(func() {
		s.release()
		mconnPlaneGauge(s.plane).Add(-1)
		if s.edge != nil {
			s.edge.forget(s)
		}
	})
	return err
}

// mconnEdge is the edge's side of one connection: its opener and its subs.
type mconnEdge struct {
	l627Cur atomic.Pointer[l576Try] // تنها ردپا (l627Try)
	l82     atomic.Bool             // HS2_L82_OPENSHARE: granted (l82_openshare.go)

	ctx  context.Context
	lm   *LinkManager
	port int
	id   uint64

	mu     sync.Mutex  // serialises the first open (role 0), every install and end
	first  bool        // a role-0 sub went out (never goes back to false)
	subs   []*mconnSub // the open subs (a closed one forgets itself)
	opened int         // subs ever opened (end's result)
	ended  bool
	endedA atomic.Bool             // b312: ended, readable without mu (set under mu by end)
	zduPin atomic.Pointer[zduInst] // ZDU: the peer instance its subs stay on (zdu_pin.go)
	b458MC atomic.Pointer[mConn]   // b458: its connection, for the latency class (mconn_b458_capstat.go)

	// diagnostics (HS2_MCONN_STRIPE_LOG): the first sub's placement
	pickDur  time.Duration
	pickLink string

	lastNoMConn bool                   // b449g: pickFirstLite's last miss was a non-mconn exit (under mu)
	hfFirst     atomic.Pointer[string] // l508f HS2_L508_HEDGEFAST: the first sub's path
	failed      []Link                 // b449h: links the first open failed on (under mu; mconn_b449h_openskip.go)
}

// open is the connection's mOpener.
func (e *mconnEdge) open(p mPlane, avoid []any) (mSub, any, error) {
	if p == planeStripe {
		return e.openStripe(avoid) // mconn_stripe.go
	}
	avoid, fresh := takeRescueFreshMark(avoid) // er94 (mconn_rescue.go)
	avoid, rstJ := takeRstJoinMark(avoid)      // rr156 (mconn_rescue_rst.go)
	avoid, hedgeR := takeHedgeMark(avoid)      // b459 HS2_LITE_HEDGE3 (mconn_b459_hedge3.go)
	avoid, h6R := takeH6Mark(avoid)            // b469n HS2_LITE_H6 (mconn_b469n_h6wire.go)
	avoid = e.zduAvoid(avoid)                  // ZDU generation pin (zdu_pin.go)
	// mem70: the wait counts from the call, not from getting e.mu: an open
	// queued behind another one's wait is bounded by its own wait too.
	t0 := time.Now()
	e.mu.Lock()
	if e.first && !e.ended && b312OpenNoLock.Load() {
		// b312: a join sub's pick, open and header run without e.mu
		// (mconn_b312_open.go); only its install takes the lock.
		e.mu.Unlock()
		return e.openNoLock(p, avoid, fresh, rstJ, hedgeR, h6R, t0)
	}
	defer e.mu.Unlock()
	b312Open.locked.Add(1)
	wait := mconnNextWait
	if !e.first {
		wait = mconnFirstWait
	}
	deadline := t0.Add(wait)
	why := b449gNoPick // b449g: the last reason, counted when the first open fails
	if e.ended {
		why = b449gEnded
	}
	for tries := 0; !e.ended && tries < 3; {
		var l Link
		var rel func()
		var ok, raw bool
		if !e.first && mconnLite.Load() {
			// lite: the first sub sits exactly where the one stream of the
			// old path would (pickWait), so the connection's placement is
			// unchanged; only a link whose exit reads kindMConn will do.
			l, rel, raw, ok = e.pickFirstLite(p, avoid)
			if !ok && e.lastNoMConn {
				why = b449gNoMConn
			}
		} else if !e.first && len(e.failed) > 0 && b449hSkipOn.Load() {
			l, rel, ok = e.lm.pickPlaneCall(p, slices.Concat(avoid, e.failedAny())) // b449h
			if !ok {
				l, rel, ok = e.lm.pickPlaneCall(p, avoid)
			}
		} else {
			l, rel, ok = e.l508HedgePick(hedgeR && e.first, p, avoid) // HS2_MCONN_CALL_AVOID (mconn_call.go); HS2_L508_HEDGEFAST
		}
		if ok && !l559PickOK(l, rel, avoid) { // rc15p14: the probe's link rule, last check (l559_probe.go)
			ok = false
		}
		if !ok {
			if time.Now().After(deadline) {
				break
			}
			if !sleepCtx(e.ctx, mconnPickGap) {
				why = b449gEnded
				break
			}
			continue
		}
		tries++                                 // a link can die between the pick and the open: try another
		if !e.first && l627FirstOK(p, l, raw) { // HS2_L627_FIRSTWAIT (mconn_l627_iran.go)
			seen := e.l655Watch(l)
			t := e.l576OpenTry(p, avoid, l, rel, func(Link) byte { return mconnRoleFirst }, e.l76Hdr(l, raw))
			if t == nil {
				seen(nil, false)
				why = b449gStream
				e.failed = append(e.failed, l)
				continue
			}
			nl := t.l
			seen(nl, true)
			e.l508HFFirst(nl)
			e.first = true
			e.zduPinTo(nl)
			s := e.l576Sub(p, t.st, nl, t.rel)
			s.setFirstRole(t.role, t.h6)
			l76Note(s, nl != l)
			mconnPlaneGauge(p).Add(1)
			e.subs = append(e.subs, s)
			e.opened++
			return s, nl, nil
		}
		seen := func(Link, bool) {}
		if !e.first {
			seen = e.l655Watch(l)
		}
		st, err := l.OpenStream()
		seen(l, err == nil)
		why = b449gStream
		if err == nil {
			autoWinOffForStripe(e.lm, st) // HS2_SMUX_AUTOWIN (smux_autowin.go)
			dl76Mark(st)
			role := mconnRoleJoin
			if fresh && e.first {
				role = mconnRoleRescueJoin
			}
			if rstJ && e.first && rstLinkOK(l) {
				role = mconnRoleRstJoin // rr156: the exit answers it, with an RST when it has no conn
			}
			if hedgeR && e.first && hedgePeerOK(l) {
				role = mconnRoleHedge // b459: first-or-join at the exit (rc15: only toward an exit announcing capExtLiteHedge; else a plain join)
			}
			if h6R && e.first {
				role = mconnRoleH6 // b469n: the request copy (mconn_b469n_h6wire.go)
			}
			h6 := false
			if !e.first {
				role, h6 = e.l82FirstRole(raw, l, st) // HS2_L82_OPENSHARE (l82_openshare.go)
			}
			if _, err = st.Write(mconnHeader(e.port, e.id, role)); err == nil {
				if (role == mconnRoleJoin || role == mconnRoleRescueJoin || role == mconnRoleRstJoin || role == mconnRoleHedge || role == mconnRoleH6) && p == planeLight {
					if cs, ok := st.(*countedStream); ok {
						cs.markCopy() // a copy of the first sub's bytes: not demand
					}
				}
				if !e.first {
					e.l508HFFirst(l) // HS2_L508_HEDGEFAST
				}
				e.first = true
				e.zduPinTo(l)
				s := &mconnSub{stream: st, plane: p, release: rel, closeHS: l550CloseHSAtOpen(e.lm, l), hsLink: l, edge: e}
				s.setFirstRole(role, h6)
				mconnPlaneGauge(p).Add(1)
				e.subs = append(e.subs, s)
				e.opened++
				return s, l, nil
			}
			why = b449gHeader
			st.Close()
		}
		if !e.first {
			e.failed = append(e.failed, l) // b449h: the next try leaves it out
		}
		rel()
	}
	if !e.first {
		if e.ended && why == b449gNoPick {
			why = b449gEnded
		}
		b449gOpenFail(why)
	}
	return nil, nil, errMConnNoLink
}

// pickFirstLite places a lite connection's first sub with the old path's own
// choice (pickWait); false when that link's exit does not read kindMConn
// (the caller then falls back to the one stream, as with the key off).
func (e *mconnEdge) pickFirstLite(p mPlane, avoid []any) (Link, func(), bool, bool) {
	tp := time.Now()
	l, rel, ok := pickWaitSkip(e.ctx, e.lm, true, e.failed) // b449h
	if !ok {
		return nil, nil, false, false
	}
	tr98 := l98Trace{}
	tr98.add("pick", l)
	l, rel = e.l480FirstPick(l, rel) // l480b NEWPICK (mconn_l480_stick.go)
	tr98.add("480", l)
	l, rel = e.l499FirstPick(l, rel) // HS2_L499_WAITMS (l499_waitskip.go)
	tr98.add("499", l)
	l, rel = e.l573FirstPick(l, rel) // HS2_L573_NEWRESCUE (mconn_l573_newrescue.go)
	tr98.add("573", l)
	l, rel = e.l526FirstPick(p, avoid, l, rel) // HS2_L526_LITEFAST (mconn_l526_litefast.go)
	tr98.add("526", l)
	l, rel = e.l655FirstPick(l, rel) // HS2_L655_TXSTUCK (lm_l655_txstuck.go)
	tr98.add("655", l)
	l, rel = e.touFirstPick(l, rel) // HS2_TOU_LAST (lb_toulast.go)
	tr98.add("tou", l)
	// l491 APART: a hedge racing the first sub (mconn_l491.go)
	if l2, rel2, moved := e.lm.l491FirstApart(p, avoid, l); moved {
		rel()
		l, rel = l2, rel2
	}
	// l517 CALLDIV: off both IPs of the conn's live subs (mconn_l517_calldiv.go)
	if l2, rel2, moved := e.lm.l517FirstApart(p, avoid, l); moved {
		rel()
		l, rel = l2, rel2
	}
	tr98.add("apart", l)
	l, rel = e.l98FirstPick(l, rel) // HS2_L98_SILENTPICK (l98_silentpick.go)
	tr98.add("98", l)
	tr98.done(e, l)
	if zduOn.Load() {
		// ZDU (zdu_pin.go): pickWait knows no pin; a link of another
		// instance gives way to the pinned placement
		if in, pinned := zduPinOf(avoid); pinned && linkZDUInst(l) != in {
			rel()
			zduStat.liteMoved.Add(1)
			if l, rel, ok = e.lm.pickPlaneCall(p, avoid); !ok {
				return nil, nil, false, false
			}
		}
	}
	if l559Live.Load() > 0 && l559Marked(avoid) && !linkL559(l) {
		// rc15p14: pickWait knows no mark; the probe goes to a link with the bit
		rel()
		if l, rel, ok = e.lm.pickPlaneCall(p, avoid); !ok {
			return nil, nil, false, false
		}
	}
	if stripeLog {
		e.pickDur, e.pickLink = time.Since(tp), e.lm.stripeDescribe(l)
	}
	pi := e.lm.exitInfo.Load()
	if mtr := linkMeterOf(l); mtr != nil {
		if lpi := mtr.peerInfo.Load(); lpi != nil || mtr.infoRefused.Load() {
			pi = lpi
		}
	}
	if !pi.mconn() {
		rel()
		e.lastNoMConn = true // b449g diagnostic
		return nil, nil, false, false
	}
	e.lastNoMConn = false
	return l, rel, pi.mconnRaw(), true
}

// forget drops a closed sub from e.subs. mem64: subs were only dropped at
// end, so a long-lived connection whose subs were retired, re-opened or lost
// with their link (every link kill, every idle retire) kept every closed sub
// it ever had, and each pinned its smux stream and, through it, the stream's
// session: a dead link's whole session (streams, buffered frames, TLS
// buffers). The heap grew with time and link turnover, not with users.
func (e *mconnEdge) forget(s *mconnSub) {
	e.mu.Lock()
	if i := slices.Index(e.subs, s); i >= 0 {
		last := len(e.subs) - 1
		e.subs[i] = e.subs[last]
		e.subs[last] = nil
		e.subs = e.subs[:last]
	}
	e.mu.Unlock()
}

// end closes every sub the connection opened (releasing their places) and
// refuses later opens. It returns how many subs were opened.
func (e *mconnEdge) end() int {
	e.mu.Lock()
	e.ended = true
	e.endedA.Store(true)
	subs := e.subs
	e.subs = nil
	n := e.opened
	e.mu.Unlock()
	keep := e.b458MC.Load().l618RstSubs() // l618 HS2_L618_RSTFLUSH: the RST first (l618_rstflush.go)
	for _, s := range subs {
		if !slices.Contains(keep, mSub(s)) {
			s.Close()
		}
	}
	return n
}

// mCloseWaitEnd bounds how long serveUserMConn waits after Close for the
// queued bytes and the FIN to be written before it closes the subs (fn164).
// Most conns end within a few ms (the records go into the sub streams'
// buffers); a sub blocked on its window (a slow link) needs longer. fx168
// (audit rel66 H2): 1 s still cut uploads whose tail took longer to drain —
// the exit saw its subs die without a FIN and the target a clean FIN on a
// truncated upload. The manager itself ends the conn when everything is
// written (clean) or at mCloseLinger with an RST to the peer; wait for that,
// plus the RST's own time and a margin.
const mCloseWaitEnd = mCloseLinger + mRSTWait + 500*time.Millisecond

// mCloseWaitMax caps the connections waiting in serveUserMConn after Close
// (each holds a goroutine; the conn's queue is held by its manager anyway
// until mCloseLinger). Over the cap a closer waits only mCloseWaitShort and
// then resets what is left (an RST, never a silent cut).
const (
	mCloseWaitMax   = 8192
	mCloseWaitShort = time.Second
)

// testHookUserMConnClosed (tests only) runs right after serveUserMConn's
// mc.Close. Atomic (fx171): a test sets it while warm-up connections of
// the same tunnel may still be closing (go test -race flagged the plain var).
var testHookUserMConnClosed atomic.Pointer[func()]

// mconnCloseWaiting counts the connections waiting in closeWaitEnd.
var mconnCloseWaiting atomic.Int64

// waitMConnDie waits until mc ended, at most d; false: it had not.
func waitMConnDie(mc *mConn, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-mc.GetDieCh():
		return true
	case <-t.C:
		return false
	}
}

// closeWaitEnd (fx168) waits, after mc.Close, until the manager ended mc —
// the tail and the FIN written, or an RST at mCloseLinger — bounded by
// mCloseWaitEnd (mCloseWaitShort over mCloseWaitMax waiters). A conn still
// not ended then is aborted: the peer gets an RST, and the exit resets its
// target rather than closing it cleanly on a truncated upload.
func closeWaitEnd(mc *mConn) {
	d := mCloseWaitEnd
	if mconnCloseWaiting.Add(1) > mCloseWaitMax {
		d = mCloseWaitShort
	}
	ok := waitMConnDie(mc, d)
	mconnCloseWaiting.Add(-1)
	if !ok {
		mc.abort()
	}
}

// serveUserMConn carries a user connection as an mConn. false: no sub could
// be opened at all and nothing was sent — the caller uses the one stream,
// leaving out the links returned (b449h: the ones the first open failed on).
func serveUserMConn(ctx context.Context, user io.ReadWriteCloser, lm *LinkManager, port int) (bool, []Link) {
	t0 := time.Now()
	e := &mconnEdge{ctx: ctx, lm: lm, port: port, id: newMConnID()}
	mc, err := newMConnIran(e.id, e.open)
	if err == nil {
		e.b458MC.Store(mc)
		mc.mu.Lock()
		mc.rstEndFn = e.sendEndNotice // rr157 (mconn_rescue_rst.go)
		mc.mu.Unlock()
	}
	if err != nil {
		if e.end() == 0 {
			b449gOpen.fallback.Add(1) // b449g diagnostic
			b449Log()
			e.mu.Lock()
			failed := e.failed
			e.mu.Unlock()
			return false, failed
		}
		b449gOpen.lateFail.Add(1) // b449g diagnostic
		b449Log()
		obs.openErr.Add(1)
		user.Close()
		return true, nil
	}
	obs.openLat.observe(uint64(time.Since(t0).Microseconds()))
	mc.l525Start(port, t0, 0) // HS2_L525_TRACE
	mc.l80Edge(user, e, t0)   // HS2_L80_SLOWPROBE (l80_slowprobe.go)
	mc.p33Edge(user)          // HS2_P33_SEEN
	mc.l532Start(t0, port)    // HS2_L532_TTFB
	mc.tr.setPort(port)
	if mtracePort != 0 { // l478 trace: map a client port to the conn id
		if c, ok := user.(interface{ RemoteAddr() net.Addr }); ok {
			mc.tr.ev("l478: user %v", c.RemoteAddr())
		}
	}
	mc.cp331SetPort(user) // HS2_CALLPATH_LOG (mconn_cp331.go)
	// HS2_MCONN_STRIPE needs HS2_MCONN_DEADLINE_FIX: it upgrades raw
	// connections at full rate, where the stale wake deadline reset 4 of ~30
	// striped downloads in the lab without the fix
	if k := int(stripeK.Load()); k > 0 && mconnLite.Load() && mconnDeadlineFix.Load() && lm.exitInfo.Load().mconnStripe() {
		mc.setStripe(k, &lm.peak) // HS2_MCONN_STRIPE (mconn_stripe.go)
		if stripeUp.Load() && lm.exitInfo.Load().mconnStripeUp() {
			mc.setStripeUp() // HS2_MCONN_STRIPE_UP (mconn_stripe_up.go)
		}
	}
	if !e.l559Probe() { // rc15p14: a probe is no user conn (l559_probe.go)
		mconnStat.total.Add(1)
		mconnStat.open.Add(1)
		defer mconnStat.open.Add(-1)
	}
	tOpen := time.Since(t0)
	if relayStreamHC(user, mc, nil, hcIf(lm.exitInfo.Load().halfClose(), hcEdge)) { // hc183
		mconnUserRst.Add(1) // fx170: the download was cut; the user got an RST
	}
	mc.Close()
	if h := testHookUserMConnClosed.Load(); h != nil {
		(*h)()
	}
	// fn164: e.end closes every sub at once. Right after Close the user's
	// last bytes and the FIN were often still queued: the exit saw its subs
	// die without a FIN (errMConnSubsDied) and the target got a truncated
	// upload. The manager ends the conn (die closed) once the queue and the
	// FIN are written, or at mCloseLinger; wait for that, bounded (fx168:
	// the whole linger, not 1 s).
	closeWaitEnd(mc)
	e.end()
	if stripeLog {
		if fr := mc.firstRx.Load(); fr != 0 {
			stripeLogf("newconn: pick=%v open=%v first=%v link=[%s]", e.pickDur.Round(time.Millisecond), tOpen.Round(time.Millisecond),
				time.Duration(fr-monoNano(t0)).Round(time.Millisecond), e.pickLink)
		}
	}
	return true, nil
}

// ---- exit -----------------------------------------------------------------

// mconnTable is the exit's open multi-link connections by id. A join that
// arrives before its connection's first sub waits in a slot for it.
//
// b307 (sc307 4x, Kharej): one table lock was the exit's top mutex wait
// once exitTraffic was sharded (join/reserve/remove 2528/1418/1381 s per
// 20 s). The table is split into mconnShards shards by id; every operation
// on an id takes only its shard's lock, so its semantics per id are exactly
// the single-lock table's (a slot lives in one shard for its whole life).
type mconnTable struct {
	sh   [mconnShards]mconnShard
	l620 l620Store // HS2_L620_KEEPANS (mconn_l620_keepans.go)
}

// mconnShards: number of table shards (power of two).
const (
	mconnShardBits = 6
	mconnShards    = 1 << mconnShardBits
)

type mconnShard struct {
	mu   sync.Mutex
	m    map[uint64]*mconnSlot
	tomb l502Tombs // HS2_L502_TOMB (l502_tomb.go)
	_    [40]byte  // keep neighbouring shards' locks off one cache line
}

// shard: id's shard (ids are random or sequential: a Fibonacci mix spreads
// both).
func (t *mconnTable) shard(id uint64) *mconnShard {
	return &t.sh[(id*0x9E3779B97F4A7C15)>>(64-mconnShardBits)]
}

type mconnSlot struct {
	mc      *mConn        // nil until the first sub came
	pub     bool          // ul173: mc has its first sub attached (joins may attach)
	ready   chan struct{} // closed when mc is published
	waiters int           // joins waiting for mc
}

func newMConnTable() *mconnTable {
	t := &mconnTable{}
	for i := range t.sh {
		t.sh[i].m = map[uint64]*mconnSlot{}
	}
	return t
}

// exitMConns is the table of an exit whose config has none (tests that call
// serveStream directly).
var exitMConns = newMConnTable()

// create registers mc as connection id and publishes it at once (reserve +
// publish). false: the id is taken by a live connection.
func (t *mconnTable) create(id uint64, mc *mConn) bool {
	if !t.reserve(id, mc) {
		return false
	}
	t.publish(id, mc)
	return true
}

// reserve registers mc as connection id (its first sub came) without letting
// joins attach yet: the caller attaches the first sub, then publishes.
// false: the id is taken by a live connection.
//
// ul173: create used to wake the joins before the first sub was attached. A
// join could then become the connection's only sub; when it ended empty —
// Iran's openLight/openBulk close a sub that opens after the user closed, so
// its stream carries the header and a FIN only — the exit ended the
// connection ("every sub died") just before the first sub, carrying the whole
// upload, attached: the upload was lost whole, and the exit reset its target.
func (t *mconnTable) reserve(id uint64, mc *mConn) bool {
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	return sh.reserveLocked(id, mc)
}

func (sh *mconnShard) reserveLocked(id uint64, mc *mConn) bool {
	s := sh.m[id]
	if s == nil {
		s = &mconnSlot{ready: make(chan struct{})}
		sh.m[id] = s
	} else if s.mc != nil {
		return false
	}
	s.mc = mc
	return true
}

// publish lets the joins of a reserved connection attach.
func (t *mconnTable) publish(id uint64, mc *mConn) {
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if s := sh.m[id]; s != nil && s.mc == mc && !s.pub {
		s.pub = true
		close(s.ready)
	}
}

// join returns connection id, waiting up to wait for its first sub (nil: it
// did not come, or stop closed). A connection whose first sub is being
// attached (reserved, not yet published) is waited for whatever wait is: that
// takes microseconds.
func (t *mconnTable) join(id uint64, wait time.Duration, stop <-chan struct{}) *mConn {
	sh := t.shard(id)
	sh.mu.Lock()
	s := sh.m[id]
	if s == nil {
		s = &mconnSlot{ready: make(chan struct{})}
		sh.m[id] = s
	}
	if s.pub {
		sh.mu.Unlock()
		return s.mc
	}
	s.waiters++
	reserved := s.mc != nil
	sh.mu.Unlock()
	var tmC <-chan time.Time
	if !reserved {
		tm := time.NewTimer(wait)
		defer tm.Stop()
		tmC = tm.C
	}
	select {
	case <-s.ready:
	case <-tmC:
		sh.mu.Lock()
		reserved = s.mc != nil && !s.pub
		sh.mu.Unlock()
		if reserved { // the first sub came meanwhile: wait for its attach
			select {
			case <-s.ready:
			case <-stop:
			}
		}
	case <-stop:
	}
	sh.mu.Lock()
	defer sh.mu.Unlock()
	s.waiters--
	if s.mc == nil && s.waiters == 0 && sh.m[id] == s {
		delete(sh.m, id)
	}
	if !s.pub {
		return nil
	}
	return s.mc
}

// peek returns connection id if its first sub came (nil otherwise); it
// never waits nor leaves a slot (rr157 end notice).
func (t *mconnTable) peek(id uint64) *mConn {
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	if s := sh.m[id]; s != nil {
		return s.mc
	}
	return nil
}

// remove forgets connection id if it is still mc.
func (t *mconnTable) remove(id uint64, mc *mConn) {
	used := mc.l577Used()   // HS2_L577_TOMBRECHECK (mconn_l577_tombrecheck.go)
	clean := mc.l606Clean() // HS2_L606_LATESUB (mconn_l606_latesub.go)
	t.l620Put(mc)           // HS2_L620_KEEPANS (mconn_l620_keepans.go)
	t.l627Put(mc, clean)    // HS2_L627_KEEPREC (mconn_l627_keeprec.go)
	sh := t.shard(id)
	sh.mu.Lock()
	if s := sh.m[id]; s != nil && s.mc == mc {
		delete(sh.m, id)
		if s.pub && l502TombKeep() { // HS2_L502_TOMB (l502_tomb.go)
			sh.tomb.add(id, time.Now(), used)
			if clean {
				sh.tomb.clean[id] = monoNano(time.Now())
			}
			l502TombStat.kept.Add(1)
		}
		if !s.pub {
			close(s.ready) // never published: its waiting joins get nil
			s.pub, s.mc = false, nil
		}
	}
	sh.mu.Unlock()
}

func (t *mconnTable) size() int {
	n := 0
	for i := range t.sh {
		sh := &t.sh[i]
		sh.mu.Lock()
		n += len(sh.m)
		sh.mu.Unlock()
	}
	return n
}

// has: id has a slot (tests).
func (t *mconnTable) has(id uint64) bool {
	sh := t.shard(id)
	sh.mu.Lock()
	defer sh.mu.Unlock()
	_, ok := sh.m[id]
	return ok
}

// exitMConnCounted counts a multi-link connection's bytes as one user
// connection (relayStream reads its GetDieCh).
type exitMConnCounted struct {
	*mConn
	c *exitConn
}

func (s exitMConnCounted) Read(p []byte) (int, error) {
	n, err := s.mConn.Read(p)
	if n > 0 {
		s.c.bytes.Add(uint64(n))
	}
	return n, err
}

func (s exitMConnCounted) Write(p []byte) (int, error) {
	n, err := s.mConn.Write(p)
	if n > 0 {
		s.c.bytes.Add(uint64(n))
	}
	return n, err
}

// serveMConnSub serves one kindMConn sub-stream (its kind byte already read).
func serveMConnSub(ctx context.Context, st *smux.Stream, cfg KharejConfig, mtr *linkMeter) {
	var h [mconnHdrLen - 1]byte
	st.SetReadDeadline(time.Now().Add(kindTimeout))
	if _, err := io.ReadFull(st, h[:]); err != nil {
		st.Close()
		return
	}
	st.SetReadDeadline(time.Time{})
	port := int(binary.BigEndian.Uint16(h[0:2]))
	id := binary.BigEndian.Uint64(h[2:10])
	role := h[10]
	tbl := cfg.mconns
	if tbl == nil {
		tbl = exitMConns
	}
	if role == mconnRoleJoin || role == mconnRoleRescueJoin && rescueOn.Load() { // HS2_L620_KEEPANS
		if mc := tbl.l620Ghost(id); mc != nil {
			attachExitSub(st, mc, mconnRoleJoin, cfg.traffic, mtr)
			return
		}
	}
	if l627Late(st, tbl, id, port, role, cfg.traffic, mtr) { // HS2_L627_KEEPREC (mconn_l627_keeprec.go)
		return
	}
	if role == mconnRoleRescueJoin { // er94 (mconn_rescue.go)
		if !rescueOn.Load() {
			st.Close() // never sent to a server not announcing it
			return
		}
		if mc := tbl.join(id, 0, ctx.Done()); mc != nil {
			attachExitSub(st, mc, mconnRoleJoin, cfg.traffic, mtr)
			return
		}
	}
	if role == mconnRoleRstEnd { // rr157 (mconn_rescue_rst.go): Iran's end notice, header only
		rstEndNoticeIn(tbl, id)
		st.Close()
		return
	}
	if role == mconnRoleRstJoin { // rr156 (mconn_rescue_rst.go)
		if !rescueRstOn.Load() {
			st.Close() // never sent to a server not announcing it
			return
		}
		if mc := tbl.join(id, 0, ctx.Done()); mc != nil {
			rstStat.joinIn.Add(1)
			attachExitSub(st, mc, mconnRoleJoin, cfg.traffic, mtr)
			return
		}
		// no such conn (ended, or never here): refuse at once
		rstStat.nakSent.Add(1)
		rtrace("%x exit rst join: no conn, RST", id)
		st.SetWriteDeadline(time.Now().Add(kindTimeout))
		st.Write([]byte{mRecRst})
		st.Close()
		return
	}
	if role == mconnRoleHedge && !liteHedge3 { // b459: never sent to an exit without the key
		hedge3Stat.hedgeClose.Add(1)
		st.Close()
		return
	}
	if role == mconnRoleH6 { // b469n HS2_LITE_H6: the request copy, never written to
		serveH6Sub(ctx, st, tbl, id)
		return
	}
	switch role {
	case mconnRoleFirst, mconnRoleFirstRaw, mconnRoleFirstRawRescue, mconnRoleRescueJoin, mconnRoleHedge:
		if role == mconnRoleFirstRawRescue && !rescueOn.Load() {
			st.Close() // never sent to a server not announcing it
			return
		}
		if l502TombRefuse(tbl, id, role, st) { // HS2_L502_TOMB (l502_tomb.go): a late sub of an ended conn
			return
		}
		target, ok := l559ExitTarget(cfg.routeTable(), port) // l559 probe responder (l559_probe.go)
		if !ok {
			cfg.noRoute.note(port, "tcp", cfg.Log)
			st.Close()
			return
		}
	l606Retry:
		var mc *mConn
		raw := role == mconnRoleFirstRaw || role == mconnRoleFirstRawRescue
		if raw {
			mc = newMConnExitRaw(id)
		} else {
			mc = newMConnExit(id)
		}
		if role == mconnRoleRescueJoin {
			mc.mu.Lock()
			mc.rscFresh = true
			mc.mu.Unlock()
		}
		mc.tr.setPort(port)
		l5s := time.Now() // HS2_L525_TRACE: the sub came (before the hedge8 wait)
		if mc2 := exitHedge8WaitOn(tbl, id, role, ctx.Done(), mtr); mc2 != nil {
			// b466 HS2_LITE_HEDGE8: the first sub came within the wait
			mc.Close()
			attachExitSub(st, mc2, mconnRoleJoin, cfg.traffic, mtr)
			mc2.exitHedge3Mark(false)
			return
		}
		mc.l525Start(port, l5s, role) // HS2_L525_TRACE (before any sub reads)
		// HS2_L80_SLOWPROBE (l80_slowprobe.go)
		l80c := mc.l80ExitStart(l559ExitProbe(port, target), l5s, role, mtr)
		if h := l577Hook.Load(); h != nil {
			(*h)(id)
		}
		ok, ended := tbl.l577Reserve(id, mc) // ul173: joins attach only after the first sub (publish below)
		if ended {                           // HS2_L577_TOMBRECHECK: id ended since the look above
			mc.Close()
			l577Refuse(id, role, st)
			return
		}
		if !ok {
			// mem64: mc's manage goroutine already runs; close it too.
			// zs291: Close ends it at once (no sub ever joined), raw or not.
			zsReserveLost[role&7].Add(1)
			mc.Close()
			if mc2 := exitHedge3Join(tbl, id, role, ctx.Done()); mc2 != nil {
				// b459 HS2_LITE_HEDGE3: the other of first/hedge created it
				if tbl.l606Dead(id, mc2, role, ctx.Done()) { // l606: ... and died without a byte
					goto l606Retry
				}
				if role == mconnRoleFirst {
					mc2.mu.Lock()
					mc2.l606UnholdLocked()      // l606: held, but nothing was lost
					mc2.hedge4WantFirstLocked() // b460 HS2_LITE_HEDGE4: it becomes the primary
					mc2.mu.Unlock()
				}
				attachExitSub(st, mc2, mconnRoleJoin, cfg.traffic, mtr)
				if role == mconnRoleHedge {
					mc2.exitHedge3Mark(false)
				}
				return
			}
			if role == mconnRoleRescueJoin {
				// er94: the first sub came meanwhile: a plain join
				if mc2 := tbl.join(id, 0, ctx.Done()); mc2 != nil {
					attachExitSub(st, mc2, mconnRoleJoin, cfg.traffic, mtr)
					return
				}
			}
			st.Close()
			return
		}
		if role == mconnRoleRescueJoin {
			rescueStat.freshNew.Add(1)
			rtrace("%x exit fresh conn from a rescue join", id)
		}
		defer tbl.remove(id, mc)
		if !l559ExitProbe(port, target) { // rc15p14: a probe is no user conn (l559_probe.go)
			mconnStat.total.Add(1)
			mconnStat.open.Add(1)
			defer mconnStat.open.Add(-1)
		}
		if raw {
			// no watcher goroutine: the sub is closed by the connection
			c := cfg.traffic.openSub(mtr)
			mconnStat.exitSubs.Add(1)
			mc.attachRaw(exitCountedStream{st, c}, func() {
				cfg.traffic.done(c)
				mconnStat.exitSubs.Add(-1)
			})
			if role == mconnRoleFirstRawRescue {
				mc.rescueEnable() // HS2_MCONN_RESCUE (mconn_rescue.go)
			}
		} else if role == mconnRoleHedge {
			mc.mu.Lock()
			mc.h4Made = true    // b460
			mc.b466MadeLocked() // b466 dbg
			mc.mu.Unlock()
			attachExitSub(st, mc, mconnRoleFirst, cfg.traffic, mtr)
			mc.exitHedge3Mark(true) // b459: the hedge sub came first
		} else {
			attachExitSub(st, mc, role, cfg.traffic, mtr)
		}
		tbl.publish(id, mc)
		p33t := time.Now()
		up, err := dialExitTCP(target)
		mc.p33Exit(p33t, l559ExitProbe(port, target), err) // HS2_P33_SEEN
		if err != nil {
			mc.Close()
			return
		}
		mc.l525Dial()
		if l80c != nil {
			defer l80c.dialed(up)()
		}
		c := cfg.traffic.openKill(nil, func() { up.Close(); mc.l618Kill() }) // the user connection, once; its subs count per link
		defer cfg.traffic.done(c)
		relayStreamHC(exitTarget{up, mc}, exitMConnCounted{mc, c}, nil, hcIf(halfCloseLink(mtr), hcExit)) // hc183
		mc.p33ExitEnd()
		mc.Close()
	case mconnRoleJoin:
		mc := tbl.join(id, mconnJoinWait, ctx.Done())
		if mc == nil {
			mconnStat.joinMissed.Add(1)
			rtrace("%x exit join missed (no conn)", id)
			if ctx.Err() == nil && !tbl.l606Missed(id) { // l606: not over an answer on its way
				jm271MissedJoin(st) // jm271: RST, so Iran ends the conn now (mconn_jm271.go)
			}
			st.Close()
			return
		}
		attachExitSub(st, mc, role, cfg.traffic, mtr)
	default:
		st.Close()
	}
}

// exitTarget is the exit's target connection of an mConn. fx168 (audit
// rel66 H2): its Close resets (RST) instead of a FIN when the connection
// ended abnormally before the peer's FIN — a reset, every sub died, a gap —
// so a truncated upload is never handed to the target as a complete one.
type exitTarget struct {
	net.Conn
	mc *mConn
}

func (t exitTarget) Close() error {
	if t.mc.failedEnd() {
		if tc, ok := t.Conn.(*net.TCPConn); ok {
			tc.SetLinger(0)
		}
		mconnTargetRst.Add(1)
	}
	return t.Conn.Close()
}

// mconnTargetRst counts exit targets reset by exitTarget.
var mconnTargetRst atomic.Uint64

// attachExitSub hands a sub to its connection, counted on its link (heavy
// streams) until it or the connection ends.
func attachExitSub(st *smux.Stream, mc *mConn, role byte, traffic *exitTraffic, mtr *linkMeter) {
	dl76Mark(st)
	c := traffic.openSub(mtr)
	mconnStat.exitSubs.Add(1)
	if b322ExitNoWatch.Load() { // HS2_B322_EXITNOWATCH (mconn_b322_exitwatch.go)
		attachExitNoWatch(st, exitCountedStream{st, c}, mc, role, func() {
			traffic.done(c)
			mconnStat.exitSubs.Add(-1)
		})
		return
	}
	go func() {
		select {
		case <-st.GetDieCh():
		case <-mc.GetDieCh():
			st.Close()
		}
		traffic.done(c)
		mconnStat.exitSubs.Add(-1)
	}()
	mc.attach(exitCountedStream{st, c}, role)
}

// ackMarks (hs112, HS2_MCONN_STRIPE_KEEPSTALL): the smux stream's written
// count and the peer's consumed count (mconn_stripe_keepstall.go).
func (s *mconnSub) ackMarks() (written, consumed uint32, ok bool) {
	return ackMarksOf(s.stream)
}
