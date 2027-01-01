package engine

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

// The reverse exit pool makes the kharej side's link count DYNAMIC.
//
// In reverse, only the exit (kharej) dials; the edge (iran) accepts. So the edge
// — which alone sees the users and the throughput — cannot create links itself.
// Instead the edge's autopilot decides how many links the pattern should have
// and sends that number down a pool-control stream (kindPool); the exit runs
// this pool, which keeps exactly that many dial "slots" alive, clamped to its
// own [min,max]. Each slot dials one carrier to the edge, serves its streams,
// and redials if it drops — so the whole pool is self-healing, and growing or
// shrinking is just starting or stopping slots.
//
// Before the edge has spoken (or against an older edge with no pool-control
// channel) the pool holds a safe default so the tunnel still works; the moment a
// target arrives, the edge is in charge.
//
// Wire (kindPool stream, after the one kind byte): a stream of 2-byte
// big-endian desired counts, one every poolCtlInterval and one on every change.
const (
	poolCtlInterval = 3 * time.Second
	poolCtlLen      = 2
)

// dialedLink is what a reverse dial slot holds — a live carrier to the edge.
// It is an interface only so the pool can be exercised with a fake in tests;
// production always uses *tlscarrier.Carrier.
type dialedLink interface{ Close() error }

// Slot redial pacing. A failed dial backs off with jitter, doubling from
// slotBackoffMin to slotBackoffMax; a link that ended waits a jittered pause
// before its slot redials, at the backoff floor if it had been up for
// slotStableAfter and doubling otherwise (a path that kills links right after
// the handshake must not become a dial loop). Every dial also takes a turn
// from the process's dial gate (dialgate.go).
const (
	slotBackoffMin = 500 * time.Millisecond
	slotBackoffMax = 8 * time.Second
	// scoutBackoffMax: while no link is up only the outage scout dials, so it
	// may try often — one attempt every 1-2 s from one slot is nothing next to
	// the hundreds a second the old pool made — and the first link is back
	// within ~2 s of the path returning (8 s of backoff put it up to 8 s late).
	scoutBackoffMax = 2 * time.Second
	slotStableAfter = 30 * time.Second
	slotFailLogGap  = 30 * time.Second
)

// jitterDur returns a duration in [d/2, d).
func jitterDur(d time.Duration) time.Duration {
	if d <= 1 {
		return d
	}
	return d/2 + time.Duration(rand.Int64N(int64(d/2)))
}

// exitPool keeps a dynamic set of reverse dial slots.
type exitPool struct {
	turnKeep func(want int) bool // set before start (lb_l83_turn.go)
	dial     func() (dialedLink, error)
	// scoutDial, if set, is dial with a short connect timeout, for the outage
	// scout (see KharejConfig.RevDialScout).
	scoutDial func() (dialedLink, error)
	// serve runs the smux-server loop for one link and returns, in operator
	// words, why the link ended (see sessionEndReason).
	serve func(ctx context.Context, car dialedLink) string
	min   int
	max   int
	log   func(string, ...any)
	gate  *dialGate

	mu      sync.Mutex
	slots   []*exitSlot
	seq     int
	want    int // last target requested by the edge (clamped)
	initial int // the count held until the edge speaks (first setTarget)
	live    int // slots whose link is currently up (for the log)
	zduBoot int // HS2_ZDU: boot spares started in this boost episode (zdu_gate.go)
	zduAsk  int // HS2_ZDU: the last unclamped target asked (b441 boost re-arm, zdu_gate.go)
	parent  context.Context

	l592Lo int // HS2_L592_SURPLUS: the surplus boost lasts while the ask is at least this (zdu_l592.go)

	// b443 (zdu_gate.go): the boot round (when, the newest Iran instance
	// then, the boot spare links up by then) and the boot spare links up.
	zduBootRound          int
	zduBootAt             time.Time
	zduBootInst           zduInst
	zduBootUp, zduBootUp0 int
	bootDial              func() (dialedLink, error) // b443: a boot spare's dial (a proven path); nil: dial

	// pk236: "exit pool target" lines at most once per exitTargetLogGap; the
	// changes in between are counted (with their range) into the next line.
	tgtLogAt     time.Time
	tgtQuiet     int
	tgtLo, tgtHi int

	// Outage: while no link is up and dials fail, only the scout slot dials
	// (with its backoff); the others wait on upCh until a link is up again,
	// then come back through the gate — not every slot hammering a dead edge.
	outage bool
	scout  *exitSlot
	upCh   chan struct{}
	// when the outage began and how many dials failed in it, for the two
	// lines that bracket it (one when it begins, one when a link is back)
	outageAt    time.Time
	outageFails int

	// failures since the last failure log line, and when that was
	failN   int
	failErr error
	failLog time.Time

	upLog, downLog *burstLog

	// peers is the exit's live links; each carries the ceiling its edge
	// reported over kindInfo (nil when the pool runs without one).
	peers *linkPeers
	// traffic: this exit's own count of user connections and throughput.
	traffic *exitTraffic

	// Start window (HS2_START_DIAL, startdial.go): dial turns from the start
	// gate until startUntil, at most startLeft more.
	startArmed, startUntil time.Time
	startLeft, startArms   int
	everUp                 bool // a link has been up since the pool started
}

type exitSlot struct {
	id     int
	cancel context.CancelFunc
	// spare: started beyond the target for the balancer (addSpares) and not
	// dialed yet: it does not retire for being over the target. Under p.mu.
	spare bool
	// boot: a ZDU handover boot spare (zdu_gate.go): its one dial goes to a
	// proven path (bootDial), and its link coming up is counted. Under p.mu.
	boot bool
	// zmtr: the meter of the slot's live link, bound with HS2_ZDU=1 so the
	// pool can tell a legacy slot (its edge an older Iran instance,
	// zdu_exit.go). Nil with the key off and between links.
	zmtr atomic.Pointer[linkMeter]
}

// newExitPool builds a pool but starts no slots; the caller sets p.serve and
// then calls setTarget to bring it up (so the serve closure can capture the
// pool without a data race on it).
func newExitPool(ctx context.Context, min, max int, dial func() (dialedLink, error),
	logf func(string, ...any)) *exitPool {
	if min < 1 {
		min = 1
	}
	if max < min {
		max = min
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	p := &exitPool{dial: dial, min: min, max: max, log: logf, parent: ctx, gate: linkGate,
		upCh: make(chan struct{})}
	logp := func(f string, a ...any) { p.log(f, a...) } // p.log may be swapped (tests)
	p.upLog = newBurstLog("mtcp: ", "exit links up", logp)
	p.armStartLocked(time.Now(), false) // not shared yet: no lock needed
	if startDial {
		logp("mtcp: start dial (HS2_START_DIAL): the first %s of the pool, and of a pool back after an outage (at most once a minute), dial through the start gate — %d at a time, %s–%s apart — so the edge's refill hold is short",
			fmtDur(startDialFor), startInflight, fmtDur(startGapMin), fmtDur(startGapMax))
	}
	p.downLog = newBurstLog("mtcp: ", "exit link ends", logp)
	return p
}

// bounds is the pool's [min,max], lowered to the edge's own ceiling when the
// edge has reported one (kindInfo): an edge never uses more links than its
// max, so dialing past it only makes links it has to hold as spares.
func (p *exitPool) bounds() (lo, hi int) {
	lo, hi = p.min, p.max
	if pm := p.peers.max(); pm > 0 && pm < hi {
		hi = pm
		if lo > hi {
			lo = hi
		}
	}
	// HS2_MCONN_STRIPE_HEADROOM (mconn_stripe_headroom.go): the edge asks
	// above the ceiling only for its stripe's temporary links.
	return lo, exitHeadroomHi(hi)
}

// setTarget sets the pool's target to n (clamped to bounds). Growing starts
// new dial slots at once; each dials when the gate gives it a turn. Shrinking
// only lowers the target: the exit cannot see which of its links carry users,
// so it never closes one itself. The edge, which can, closes an idle link, and
// the slot whose link that was retires instead of redialing (see runSlot). A
// link with users on it is therefore never cut to shrink the pool.
func (p *exitPool) setTarget(n int) {
	asked := n // HS2_ZDU handover boot: above the ceiling (zdu_gate.go)
	lo, hi := p.bounds()
	if n < lo {
		n = lo
	}
	if n > hi {
		n = hi
	}
	if zduDraining.Load() { // ZDU B6: no poolctl target while draining (zdu_drainmode.go)
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	prev := p.want
	p.want = n
	if p.initial == 0 {
		p.initial = n
	}
	grown := 0
	for c := p.curSlotsLocked(); c < n; c++ { // grow (legacy ZDU slots do not count)
		p.startSlotLocked()
		grown++
	}
	p.zduBootLocked(asked, hi, grown)
	switch {
	case prev == 0:
		p.log("mtcp: exit pool starting %d links (the edge sets the count once it is connected)", n)
	case n != prev:
		p.logTargetLocked(n, prev, time.Now())
	}
	if zduReconTrace && n != prev && zduOn.Load() { // HS2_ZDU_TRACE (lab only, zdu_recon.go)
		p.log("zdu-trace: exit target %s want=%d (was %d) slots=%d cur=%d live=%d", time.Now().UTC().Format("15:04:05.000"), n, prev, len(p.slots), p.curSlotsLocked(), p.live)
	}
}

// exitTargetLogGap: the shortest gap between two "exit pool target" lines.
// pk236: the edge's target is its autopilot's count plus the links its
// stripes hold (stripeExtra, no hold by design), so it moves by one as
// stripes come and go - prod rel69c logged 16 lines a minute during path
// cuts. A change costs nothing here (shrinking only lowers want; a slot left
// from a shrink covers the next grow without a dial), so the lines are
// folded: the first change after a quiet gap is logged at once, the rest
// within the gap are counted into the next line.
const exitTargetLogGap = 30 * time.Second

// logTargetLocked: the target line for a change prev -> n. Caller holds p.mu.
func (p *exitPool) logTargetLocked(n, prev int, now time.Time) {
	if p.tgtQuiet == 0 {
		p.tgtLo, p.tgtHi = prev, prev
	}
	p.tgtLo, p.tgtHi = min(p.tgtLo, n), max(p.tgtHi, n)
	if !p.tgtLogAt.IsZero() && now.Sub(p.tgtLogAt) < exitTargetLogGap {
		p.tgtQuiet++
		return
	}
	if p.tgtQuiet > 0 {
		p.log("mtcp: exit pool target %d links (edge asked; was %d, %d up; %d more change(s) in the last %s, within %d-%d)",
			n, prev, p.live, p.tgtQuiet, fmtDur(now.Sub(p.tgtLogAt)), p.tgtLo, p.tgtHi)
	} else {
		p.log("mtcp: exit pool target %d links (edge asked; was %d, %d up)", n, prev, p.live)
	}
	p.tgtLogAt, p.tgtQuiet = now, 0
}

// retireIfOver removes slot s when the pool holds more slots than the target,
// reporting whether it did. Called when a slot's link has ended, and before a
// slot without a link dials.
func (p *exitPool) retireIfOver(s *exitSlot) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	// ZDU B6: a draining old exit holds no slot target: every slot whose
	// link ended, or that would dial, leaves (zdu_drainmode.go).
	if !zduDraining.Load() && (s.spare || p.curSlotsLocked() <= p.want) {
		return false
	}
	for i, x := range p.slots {
		if x == s {
			p.slots = append(p.slots[:i], p.slots[i+1:]...)
			s.cancel()
			if p.scout == s { // let a waiting slot take over as scout
				p.scout = nil
				p.wakeLocked()
			}
			return true
		}
	}
	return false
}

// startSlotLocked launches one dial slot. Caller holds p.mu.
func (p *exitPool) startSlotLocked() {
	ctx, cancel := context.WithCancel(p.parent)
	s := &exitSlot{id: p.seq, cancel: cancel}
	p.seq++
	p.slots = append(p.slots, s)
	go p.runSlot(ctx, s)
}

// wakeLocked releases every slot waiting out an outage. Caller holds p.mu.
func (p *exitPool) wakeLocked() {
	close(p.upCh)
	p.upCh = make(chan struct{})
}

// waitTurn holds slot s while another slot scouts a dead edge; false if ctx
// ended.
func (p *exitPool) waitTurn(ctx context.Context, s *exitSlot) bool {
	for {
		p.mu.Lock()
		if !p.outage || p.scout == nil || p.scout == s {
			p.mu.Unlock()
			return true
		}
		ch := p.upCh
		p.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return false
		}
	}
}

// isScout reports whether slot s is the one dialing through an outage.
func (p *exitPool) isScout(s *exitSlot) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.outage && p.scout == s
}

// dialFailed records a failed dial: with no link up the pool is in an outage
// and s becomes its scout if there is none. Failure lines are folded into one
// every slotFailLogGap; the outage's start is logged at once.
//
// It returns how long s waits before it dials again: its backoff, capped at
// scoutBackoffMax when s is the outage scout — decided here, after this
// failure may have made it the scout, so the scout's first retry is not the
// slot's old backoff (up to 8 s) while the line just logged says ≤2 s.
func (p *exitPool) dialFailed(s *exitSlot, err error, backoff *time.Duration) (next time.Duration) {
	p.mu.Lock()
	now := time.Now()
	var line string
	if p.live == 0 && !p.outage {
		// The outage begins: said at once, not folded into the next summary
		// (30 s on, the path is often back and the summary never comes).
		p.outage, p.outageAt, p.outageFails = true, now, 0
		line = fmt.Sprintf("mtcp: no link up to the edge — dials fail (%v); one slot keeps trying (every ≤%s), the other %d wait for it",
			err, fmtDur(scoutBackoffMax), len(p.slots)-1)
		p.failN, p.failLog = 0, now
	}
	if p.outage {
		if p.scout == nil {
			p.scout = s
		}
		p.outageFails++
	}
	if p.outage && p.scout == s {
		*backoff = min(*backoff, scoutBackoffMax)
	}
	next = jitterDur(*backoff)
	if line == "" {
		p.failN++
		p.failErr = err
		if now.Sub(p.failLog) >= slotFailLogGap {
			if p.failN == 1 {
				line = fmt.Sprintf("mtcp: exit slot %d dial to edge failed: %v (retry in %s)", s.id, err, fmtDur(next))
			} else {
				line = fmt.Sprintf("mtcp: %d dials to the edge failed in the last %s, latest: %v", p.failN, fmtDur(now.Sub(p.failLog)), err)
			}
			if p.outage {
				line += fmt.Sprintf(" — no link up for %s: one slot keeps trying (every ≤%s), the other %d wait for it",
					fmtDur(now.Sub(p.outageAt)), fmtDur(scoutBackoffMax), len(p.slots)-1)
			}
			p.failN, p.failLog = 0, now
		}
	}
	p.mu.Unlock()
	if line != "" {
		p.log("%s", line)
	}
	return next
}

// dialed records a successful dial: an outage is over, and every waiting slot
// comes back (through the gate).
func (p *exitPool) dialed() int {
	p.mu.Lock()
	var line string
	if p.outage {
		p.armStartLocked(time.Now(), !p.everUp) // the edge is back: its pool starts over
		p.outage, p.scout = false, nil
		p.wakeLocked()
		line = fmt.Sprintf("mtcp: a link to the edge is back after %s with none up (%d dial(s) failed meanwhile); the other slots redial now",
			fmtDur(time.Since(p.outageAt)), p.outageFails)
		p.failN, p.failLog = 0, time.Time{} // the next failure is news again
	}
	p.live++
	p.everUp = true
	n := p.live
	p.mu.Unlock()
	if line != "" {
		p.log("%s", line)
	}
	return n
}

// runSlot keeps one link dialed until its slot is cancelled.
func (p *exitPool) runSlot(ctx context.Context, s *exitSlot) {
	backoff := slotBackoffMin
	sctx := zduSlotCtx(ctx, s) // HS2_ZDU: the serve path binds its link to s
	for ctx.Err() == nil {
		// A slot without a link above the target retires instead of dialing
		// (the target fell while it waited for its turn or backed off).
		if p.retireIfOver(s) {
			return
		}
		if !p.waitTurn(ctx, s) {
			return
		}
		// A slot that is over the target retires instead of taking a turn:
		// checked when a place is free and before the start spacing is
		// reserved, so after an outage the slots that must retire never hold
		// up the ones that must dial.
		retired := false
		release, ok := p.gateFor().acquireIf(ctx, func() bool {
			retired = p.retireIfOver(s)
			return !retired
		})
		if retired || !ok {
			return
		}
		if p.retireIfOver(s) { // the target fell during the spacing wait
			release()
			return
		}
		dial := p.dial
		if p.scoutDial != nil && p.isScout(s) {
			dial = p.scoutDial // keeps its SYNs ~1-2 s apart while the path is dead
		}
		p.mu.Lock()
		boot := s.boot
		p.mu.Unlock()
		if boot && p.bootDial != nil {
			dial = p.bootDial // b443: a ZDU boot spare on a proven path (zdu_gate.go)
		}
		car, err := dial()
		release()
		p.mu.Lock()
		s.spare = false // dialed once: an ordinary slot from now on
		if boot && err == nil {
			p.zduBootUp++ // b443: the round's spare reached an Iran process
		}
		s.boot = false
		p.mu.Unlock()
		if err != nil {
			wait := p.dialFailed(s, err, &backoff)
			if !sleepCtx(ctx, wait) {
				return
			}
			if backoff < slotBackoffMax {
				backoff *= 2
			}
			continue
		}
		n := p.dialed()
		up := time.Now()
		p.upLog.log("mtcp: exit link up to edge (slot %d; now %d)", s.id, n)
		why := p.serve(sctx, car) // returns when the link dies or ctx ends
		car.Close()
		n = p.incLive(-1)
		if ctx.Err() != nil {
			return
		}
		// HS2_ZDU: a link of an older Iran instance (the old process drains)
		// is not redialed; the new process has its own slots (zdu_exit.go).
		if p.zduRetireLegacy(s) {
			p.downLog.log("mtcp: exit slot %d retired — its link served an older Iran process (handover drain), not redialed (now %d)", s.id, n)
			return
		}
		// Above the edge's target, a slot whose link ended retires instead of
		// redialing. Two different events end up here, and the log must not
		// conflate them: the edge closing the link cleanly — normally the
		// autopilot retiring an idle link to shrink the pattern — and a link LOST
		// to a reset, a stalled path or a timeout while the pool happened to be
		// above target (a fault worth seeing). Only the behaviour is the same:
		// either way it is not redialed. (A clean close is reported as exactly
		// that: crypto/tls cannot tell the edge's close_notify from a bare FIN,
		// e.g. a crashed edge process, so the words do not claim more.)
		if p.turnKeep != nil && !zduDraining.Load() && p.overWant() && p.turnKeep(p.target()) { // lb_l83_turn.go: this slot goes to a path that changed its carrier
			p.mu.Lock()
			s.spare = true // else it retires before it dials: the pool is over its target
			p.mu.Unlock()
			continue
		}
		if p.retireIfOver(s) {
			switch {
			case edgeClosed(why):
				p.downLog.log("mtcp: exit slot %d retired — closed by the edge while above its target (pattern shrinking) (now %d)", s.id, n)
			case why == "": // reason unknown: claim neither
				p.downLog.log("mtcp: exit slot %d retired — pool above target (now %d)", s.id, n)
			default:
				p.downLog.log("mtcp: exit slot %d lost (%s) — not redialed, pool above target (now %d)", s.id, why, n)
			}
			return
		}
		if why == "" {
			why = "reason unknown"
		}
		p.downLog.log("mtcp: exit link down (slot %d: %s; now %d); redial", s.id, why, n)
		// A link that lived is redialed after a short jittered pause (at once
		// with HS2_FAST_LINK); one that died right after coming up backs off
		// like a failed dial.
		if !sleepCtx(ctx, slotRedialPause(time.Since(up), &backoff)) {
			return
		}
	}
}

// edgeClosed reports whether a link ended by the edge closing it cleanly — the
// first socket error was EOF on read (after its TLS close_notify, or a bare FIN)
// — as opposed to a reset, a stalled path or a keepalive loss.
func edgeClosed(why string) bool { return why == "read: "+reasonPeerClosed }

func (p *exitPool) incLive(d int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.live += d
	if p.live == 0 && d < 0 && p.initial > 0 && p.want > p.initial {
		// Every link is gone: the edge restarted, or the path dropped. Hold the
		// initial count until the edge speaks again (its target arrives on the
		// first link back): a restarted edge that wants 8 must not be handed
		// hundreds of links it can only hold as spares and close one by one.
		p.want = p.initial
	}
	return p.live
}

// stats reports the reverse exit pool for the live monitor. The exit follows the
// edge's target, so phase is always "following" (the edge decides the size);
// the user connections and throughput are this exit's own count of what it
// relays (exitstats.go).
func (p *exitPool) stats() PoolStats {
	p.mu.Lock()
	st := PoolStats{Links: p.live, Target: p.want, Min: p.min, Max: p.max, Phase: "following"}
	p.mu.Unlock()
	st.PeerMax = p.peers.max() // reported by the links up NOW (never a gone link's value)
	st.Routes = p.peers.edgeRoutes()
	p.traffic.fill(&st)
	return st
}

// poolCtlSlow: how often a link that is not one of the two refreshing links
// re-sends the target (every link sends at once on a change).
const poolCtlSlow = 30 * time.Second

// poolCtlSource is what openPoolCtl needs from the edge's pool.
type poolCtlSource interface {
	ctlTarget() int // the link count the exit is asked to hold
	targetChanged() <-chan struct{}
	poolCtlFast(l Link) bool
	// poolCtlLive records whether l's pool-control loop runs and its last
	// write went out, so the fast refreshers are links that can deliver.
	poolCtlLive(l Link, ok bool)
}

// poolCtlSpread: a changed target goes out on the two fast links at once and
// on every other link after a random delay up to this, so a change is not a
// burst of one small TLS record on every one of up to 300 links in the same
// instant (the periodic refresh used to spread it over ~1 s).
const poolCtlSpread = 1500 * time.Millisecond

// openPoolCtl runs the EDGE side of pool-control for one link: it opens a
// kindPool stream and sends the autopilot's desired serving-link count at
// once, on every change, and as a periodic refresh — every poolCtlInterval on
// the pool's two oldest links (a freshly started exit, or one that applied a
// late value from a congested link, is corrected within seconds) and every
// poolCtlSlow on the others, so at hundreds of links the refresh is a few
// messages a second, not one per link per interval. An exit never writes on
// this stream, so a reader watches for the one thing it can say: an exit older
// than pool control closes the stream at once (its serveStream has no kindPool
// case). If that happens while the link is still up, refused is called — the
// exit keeps its own fixed count, so the edge must not close links to shrink
// it (they would be redialed).
func openPoolCtl(ctx context.Context, l Link, src poolCtlSource, logf func(string, ...any), refused func()) {
	ro, ok := l.(rawStreamOpener)
	if !ok {
		return
	}
	st, err := ro.OpenRawStream()
	if err != nil {
		return
	}
	st.SetAutoWindowBackground() // the servers' own traffic: no light neighbour (HS2_SMUX_AUTOWIN)
	defer st.Close()
	if _, err := st.Write([]byte{kindPool}); err != nil {
		return
	}
	defer src.poolCtlLive(l, false)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var b [1]byte
		for {
			if _, err := st.Read(b[:]); err != nil {
				// io.EOF is the exit's FIN; a local close or a dying session
				// reads differently, and a link lost at the same moment is
				// told apart by whether it is still up a moment later.
				if errors.Is(err, io.EOF) && ctx.Err() == nil && refused != nil {
					time.Sleep(200 * time.Millisecond)
					if l.Alive() {
						refused()
					}
				}
				return
			}
		}
	}()
	buf := make([]byte, poolCtlLen)
	last, force := -1, true
	for {
		// Take the change channel before reading the target, so a change
		// made right after the read still wakes this loop.
		changed := src.targetChanged()
		// Nothing is sent until the edge has a real target (> 0).
		if n := src.ctlTarget(); n > 0 && (force || n != last) {
			binary.BigEndian.PutUint16(buf, uint16(min(n, 0xffff)))
			st.SetWriteDeadline(time.Now().Add(poolCtlInterval))
			if _, err := st.Write(buf); err != nil {
				return
			}
			last = n
		}
		src.poolCtlLive(l, true)
		force = false
		fast := src.poolCtlFast(l)
		every := poolCtlSlow
		if fast {
			every = poolCtlInterval
		}
		t := time.NewTimer(jitterAround(every))
		select {
		case <-ctx.Done():
			t.Stop()
			return
		case <-done:
			t.Stop()
			return
		case <-changed:
			if !fast { // the fast links carry it at once; the rest follow spread out
				t.Reset(time.Duration(rand.Int64N(int64(poolCtlSpread))))
				select {
				case <-ctx.Done():
					t.Stop()
					return
				case <-done:
					t.Stop()
					return
				case <-t.C:
				}
			}
		case <-t.C:
			force = true
		}
		t.Stop()
	}
}

// jitterAround returns d ±20%, so periodic per-link messages do not beat in
// step across the pool.
func jitterAround(d time.Duration) time.Duration {
	return d*4/5 + time.Duration(rand.Int64N(int64(d*2/5)+1))
}

// servePoolCtl runs the EXIT side: it reads desired counts from the edge and
// applies them to the pool until the stream ends.
// The link's own stream goes through servePoolCtlFrom (zdu_exit.go), which
// adds the HS2_ZDU instance filter; this is it without a link.
func servePoolCtl(ctx context.Context, st io.ReadWriteCloser, pool *exitPool) {
	servePoolCtlFrom(ctx, st, pool, nil)
}

// addSpares makes sure n spare slots are pending: started beyond the edge's
// target for the balancer (lb_spare.go), each dialing once on the path the
// balancer places it on. At most lb2SpareMax slots over the target, none
// during an outage. It returns how many it started.
func (p *exitPool) addSpares(n int) int {
	if zduDraining.Load() { // ZDU B6: a draining old exit dials no spares (zdu_drainmode.go)
		return 0
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pending := 0
	for _, s := range p.slots {
		if s.spare {
			pending++
		}
	}
	started := 0
	limit := p.want + lb2SpareMax
	if lbFillPct > 0 { // lb_fill17.go: slots of links the edge holds retiring do not block spares
		limit = fillLimit(p.want)
		n = min(n, max(lb2SpareMax, lbSparePerRound)) // at most lb2SpareMax (or HS2_LB_SPARE_PER_ROUND) pending at once
	}
	leg := p.zduLegacyLocked() // HS2_ZDU legacy slots do not count
	for pending < n && len(p.slots)-leg < limit && !p.outage && p.want > 0 {
		p.startSlotLocked()
		p.slots[len(p.slots)-1].spare = true
		pending++
		started++
	}
	return started
}

// target is the pool's current target: the edge's serving count, as it last
// asked (HS2_LB_SPARE_EDGE, lb_spare176.go).
func (p *exitPool) target() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.want
}
