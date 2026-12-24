package smux

// hs2 addition to smux v1.5.24: an adaptive per-stream receive window
// (Config.AutoWindow, protocol version 2 only). With AutoWindow nil every
// line below is skipped and the session is upstream smux, byte for byte.
//
// Why: the receiver advertises its window in every UPD frame (cmdUPD carries
// consumed + window), and upstream always advertises MaxStreamBuffer and sends
// the UPD only after MaxStreamBuffer/2 was read. One stream therefore moves at
// most about MaxStreamBuffer/2 per round trip: 2 MiB at 80 ms is ~100-150
// Mbit/s, whatever the link could carry.
//
// What: each stream's window starts at MaxStreamBuffer (light streams stay
// exactly where they were) and grows (x2 up to 4x the base, then +25%), up
// to AutoWindow.Max, each time the stream proves that the window — not the
// link, not the reader — held it back:
//
//   - Loop RTT probe. When a UPD moves the limit the sender may write up to,
//     the old limit and the time are remembered (one probe at a time). The
//     sender cannot write past the old limit before this UPD reached it, so
//     the time until the first byte past the old limit arrives is at least the
//     loop round trip (UPD out, data back, both links' queues included), and
//     equal to it when the sender sat at the limit waiting: window-bound.
//     The path's minimum is a windowed minimum over two rttFresh periods,
//     the smaller of the session's and the process's (minFilter).
//   - Grow when a probe of the CURRENT window (the old limit was advertised
//     with the window the stream has now) comes back within qLow of the
//     minimum while the reader keeps up (at most a quarter window unread);
//     shrink by a quarter when the last awRecent probes all exceed qHigh
//     (its data queues where other users' packets wait), and down to
//     NeighborMax while a light stream receives on the same session. A link-bound stream's probes come back late (its data
//     waits in the link's queues), an app-bound one never reaches the limit,
//     and a slow reader leaves data unread: none of them grows.
//   - The window may only grow by what the process-wide WindowBudget grants,
//     and the same amount is added to the session's token bucket, so a grown
//     stream can never starve the link's other streams of the bucket
//     (MaxReceiveBuffer keeps protecting them exactly as before).
//   - Decay: a sweeper (one goroutine per budget, only while some stream is
//     grown) halves a stream's window once it went holdFor without proving
//     window-bound and without using half its window per round trip; under
//     budget pressure faster, and the largest windows down to a fair share.
//     The shrunken window is sent to the peer at once. Closing a stream (or
//     its session) returns everything.
//   - UPD cadence: with AutoWindow a UPD goes out every window/UpdateDiv
//     read (upstream: /2), so a window-bound sender waits less per round trip.
//
// Wire: nothing new. An older peer's sender honours whatever window a UPD
// carries (that is upstream's own rule), so either side may run this alone:
// an Iran side with it speeds up downloads, a kharej side uploads.
//
// Memory: the window is credit, not allocation. What a stream can hold
// unread is bounded by its window, so the process-wide worst case beyond
// upstream's is the budget's limit (plus the allocator's rounding), reached
// only when grown streams' readers all stall.

import (
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// AutoWindow switches on the adaptive per-stream window (see above). One
// value is shared by every session of a process.
type AutoWindow struct {
	// Max is the largest window one stream may grow to (bytes).
	Max int
	// UpdateDiv: a UPD is sent every window/UpdateDiv bytes read (min 2).
	UpdateDiv int
	// Budget bounds the growth of all streams together (required).
	Budget *WindowBudget
	// NeighborMax caps a stream's window while another user stream on the
	// same session is receiving (0: no cap).
	NeighborMax int
	// QueueScale scales the queue thresholds (qLow / qHigh; 0: 1).
	QueueScale float64
	// Rel (HS2_SMUX_AUTOWIN_REL): the queue rules judge only the excess over
	// the path's own standing jitter (relBase: the lower decile of the
	// probes' excess over the minimum in the last relSpan, at most
	// relBaseCap), and a light neighbour caps a stream only while its own
	// probes show that excess (two in a row over qLow: the window halves),
	// not merely because a light user is active on the link.
	Rel bool
	// NeighborOne (HS2_SMUX_AUTOWIN_NB1, with Rel): one probe over qLow
	// (not two in a row) is enough for the light-neighbour brake.
	NeighborOne bool
	// Share (HS2_SMUX_AUTOWIN_SHARE_MB; 0: off) is the total window the
	// concurrently heavy streams of the process share: each may grow to at
	// most max(base, Share/n), n the streams holding a grown window that are
	// receiving at a heavy rate now (itself counted). One heavy stream alone
	// keeps Max; eight together hold about Share between them (≈ one BDP of
	// the path) instead of eight times Max, which only queues on the path.
	Share int
}

// relative gate (AutoWindow.Rel)
const (
	relSpan    = 30 * time.Second
	relBaseCap = 4 * time.Millisecond
	relN       = 512
)

// Timings (variables only so tests can shorten them).
var (
	rttFresh      = 10 * time.Second       // a min-RTT period (the minimum spans two)
	holdFor       = 2 * time.Second        // a grown window idle this long halves
	holdPressured = 300 * time.Millisecond // ... while the budget is under pressure
	sweepEvery    = 250 * time.Millisecond
	rttDefault    = 100 * time.Millisecond // until a session has a sample
	neighbourFor  = time.Second            // a stream that received within this is a live neighbour
)

// rateEpoch / lightEpochBytes: a neighbour is light while it received less
// than lightEpochBytes in its last rateEpoch (8 Mbit/s); a faster one is
// another heavy stream, which caps nobody.
const (
	rateEpoch       = 250 * time.Millisecond
	lightEpochBytes = 256 << 10
)

// awRecent: probe samples the queue rule looks at.
const awRecent = 2

// WindowBudget is the process-wide allowance for window growth beyond each
// stream's base window, in bytes.
type WindowBudget struct {
	limit int64
	used  atomic.Int64
	peak  atomic.Int64

	grows, denied, shrinks  atomic.Uint64
	queueCuts, neighborCuts atomic.Uint64
	shareCuts               atomic.Uint64 // shrinks to the AutoWindow.Share cap
	strictCuts              atomic.Uint64 // neighbour cuts of SetAutoWindowStrictNeighbor streams
	// queueAt: unix ns of the last slow probe of a grown stream (any
	// session); queueN counts those within the current queueHold
	queueAt  atomic.Int64
	queueN   atomic.Int32
	queueWin atomic.Int64 // start of queueN's window (unix ns)
	// ceil: the process-wide allowance for growth (AIMD, ceiling below);
	// 0 until the first queue event (the whole limit)
	ceil     atomic.Int64
	ceilAt   atomic.Int64 // unix ns of the last cut or regrowth step
	ceilCuts atomic.Uint64

	mu      sync.Mutex
	streams map[*Stream]struct{}
	running bool

	// timings, from the package defaults (tests set them before use)
	hold, holdP, every time.Duration

	rmu sync.Mutex
	rtt minFilter // the process-wide loop-RTT minimum

	// AutoWindow.Rel: recent probe excesses over the minimum (ring) and
	// their lower decile (relBase)
	xmu    sync.Mutex
	xs     [relN]relSample
	xn     int
	xbase  time.Duration
	xbAt   time.Time
	xbaseN atomic.Int64 // the last base (ns), for the status

	// AutoWindow.Share: grown streams receiving at a heavy rate (the
	// sweeper's count, raised at once when a stream first grows)
	heavyN atomic.Int32
}

// shareCap: the window a stream may hold under AutoWindow.Share (0: no cap).
func (a *streamAW) shareCap() uint32 {
	if a.cfg.Share <= 0 {
		return 0
	}
	n := a.cfg.Budget.heavyN.Load()
	if !a.grown.Load() {
		n++
	}
	if n < 1 {
		n = 1
	}
	return max(uint32(a.cfg.Share)/uint32(n), a.base)
}

// HeavyN: the heavy grown streams counted for AutoWindow.Share.
func (b *WindowBudget) HeavyN() int { return int(b.heavyN.Load()) }

type relSample struct {
	d  time.Duration
	at time.Time
}

// relBase records one probe's excess over the minimum and returns the
// path's standing jitter: the lower decile of the excesses of the last
// relSpan (recomputed at most once a second), at most relBaseCap.
func (b *WindowBudget) relBase(exc time.Duration, now time.Time) time.Duration {
	if exc < 0 {
		exc = 0
	}
	b.xmu.Lock()
	defer b.xmu.Unlock()
	b.xs[b.xn%relN] = relSample{exc, now}
	b.xn++
	if !b.xbAt.IsZero() && now.Sub(b.xbAt) < time.Second {
		return b.xbase
	}
	b.xbAt = now
	v := make([]time.Duration, 0, relN)
	for i := 0; i < relN && i < b.xn; i++ {
		if now.Sub(b.xs[i].at) <= relSpan {
			v = append(v, b.xs[i].d)
		}
	}
	if len(v) < 8 {
		b.xbase = 0
	} else {
		sort.Slice(v, func(i, j int) bool { return v[i] < v[j] })
		b.xbase = minDur(v[len(v)/10], relBaseCap)
	}
	b.xbaseN.Store(int64(b.xbase))
	return b.xbase
}

// relLossGap: a probe this much over the base is a loss recovery (Rel).
func relLossGap(min time.Duration) time.Duration {
	return max(10*time.Millisecond, min/4)
}

// RelBase: the relative gate's current base (0 without AutoWindow.Rel).
func (b *WindowBudget) RelBase() time.Duration { return time.Duration(b.xbaseN.Load()) }

// NewWindowBudget makes a budget of limit bytes.
func NewWindowBudget(limit int64) *WindowBudget {
	return &WindowBudget{limit: limit, streams: make(map[*Stream]struct{}),
		hold: holdFor, holdP: holdPressured, every: sweepEvery}
}

// WindowBudgetStats is a snapshot of a budget.
type WindowBudgetStats struct {
	Limit, Used, Peak       int64
	Streams                 int // streams holding grown windows
	Grows, Denied, Shrinks  uint64
	QueueCuts, NeighborCuts uint64 // shrinks by the queue rule / for a light neighbour
	Ceil                    int64  // the process-wide growth allowance now (AIMD)
	CeilCuts                uint64 // its cuts by a path queue
	ShareCuts               uint64 // shrinks to the AutoWindow.Share cap
	StrictCuts              uint64 // neighbour cuts of SetAutoWindowStrictNeighbor streams
	HeavyN                  int    // heavy grown streams (AutoWindow.Share)
}

// Stats returns the budget's figures now.
func (b *WindowBudget) Stats() WindowBudgetStats {
	b.mu.Lock()
	n := len(b.streams)
	b.mu.Unlock()
	return WindowBudgetStats{Limit: b.limit, Used: b.used.Load(), Peak: b.peak.Load(), Streams: n,
		Grows: b.grows.Load(), Denied: b.denied.Load(), Shrinks: b.shrinks.Load(),
		QueueCuts: b.queueCuts.Load(), NeighborCuts: b.neighborCuts.Load(),
		Ceil: b.ceiling(time.Now()), CeilCuts: b.ceilCuts.Load(),
		ShareCuts: b.shareCuts.Load(), StrictCuts: b.strictCuts.Load(), HeavyN: int(b.heavyN.Load())}
}

func (b *WindowBudget) take(n int64) bool {
	lim := b.ceiling(time.Now())
	for {
		u := b.used.Load()
		if u+n > lim {
			b.denied.Add(1)
			return false
		}
		if b.used.CompareAndSwap(u, u+n) {
			for {
				p := b.peak.Load()
				if u+n <= p || b.peak.CompareAndSwap(p, u+n) {
					break
				}
			}
			return true
		}
	}
}

func (b *WindowBudget) give(n int64) { b.used.Add(-n) }

// pressured: at least 7/8 of the budget is out.
func (b *WindowBudget) pressured() bool { return b.used.Load()*8 >= b.ceiling(time.Now())*7 }

func (b *WindowBudget) track(s *Stream) {
	b.mu.Lock()
	b.streams[s] = struct{}{}
	s.aw.tracked.Store(true)
	if !b.running {
		b.running = true
		go b.sweep()
	}
	b.mu.Unlock()
}

// untrack: b450: a stream that never grew (most: light users) was never
// tracked and skips the process-wide b.mu. A mass close (thousands of user
// streams at once) took b.mu once per stream, a convoy every session's
// streamLock and so its recvLoop (the TUN's L3 link too) queued behind.
// tracked is set under b.mu by track, which runs under the stream's
// bufferLock before awRelease marks it closed (also under bufferLock), so a
// tracked stream's untrack always sees it.
func (b *WindowBudget) untrack(s *Stream) {
	if s.aw != nil && !s.aw.tracked.Load() {
		return
	}
	b.mu.Lock()
	delete(b.streams, s)
	if s.aw != nil {
		s.aw.tracked.Store(false)
	}
	b.mu.Unlock()
}

// sweep runs while some stream holds a grown window.
func (b *WindowBudget) sweep() {
	t := time.NewTicker(b.every)
	defer t.Stop()
	var list []*Stream
	for range t.C {
		b.mu.Lock()
		if len(b.streams) == 0 {
			b.running = false
			b.heavyN.Store(0)
			b.mu.Unlock()
			return
		}
		list = list[:0]
		for s := range b.streams {
			list = append(list, s)
		}
		b.mu.Unlock()
		b.sweepOnce(list, time.Now())
	}
}

func (b *WindowBudget) sweepOnce(list []*Stream, now time.Time) {
	pressured := b.pressured()
	var fair uint32
	if pressured && len(list) > 0 {
		fair = uint32(b.ceiling(now) / int64(len(list)))
	}
	// AutoWindow.Share: count the grown streams receiving at a heavy rate
	since := now.Add(-neighbourFor).UnixNano()
	var heavy int32
	for _, s := range list {
		if a := s.aw; a != nil && a.grown.Load() && a.lastRecv.Load() >= since && a.epochRate.Load() >= lightEpochBytes {
			heavy++
		}
	}
	b.heavyN.Store(heavy)
	for _, s := range list {
		if s.awTick(now, pressured, fair) {
			b.untrack(s)
		}
	}
}

// streamAW is one stream's adaptive window state, guarded by its bufferLock.
type streamAW struct {
	tracked atomic.Bool // b450: in cfg.Budget.streams (set and cleared under its mu)

	cfg   *AutoWindow
	base  uint32 // MaxStreamBuffer
	win   uint32 // the window advertised now
	extra uint32 // win - base: taken from the budget and added to the bucket
	div   uint32

	numRecv  uint32 // bytes received (pushBytes)
	limit    uint32 // the last UPD's consumed + window (the sender's newest limit)
	limitWin uint32 // the window that UPD carried

	probeOn    bool
	probeLimit uint32
	probeWin   uint32
	probeAt    time.Time

	pendingUPD     bool      // the window changed: send a UPD at the next read
	limitedAt      time.Time // last proof of being window-bound (or last change)
	usedAt         time.Time // last sweep that saw the stream use half its window per RTT
	tickRead       uint32
	tickAt         time.Time
	closed         bool
	off            bool   // SetAutoWindowOff: upstream rules
	offWin         uint32 // SetOffWindow: the fixed window while off (0: MaxStreamBuffer)
	offDiv         uint32 // SetOffWindow: an update every offWin/offDiv read while off (0: 2)
	strictNb       bool   // SetAutoWindowStrictNeighbor: the neighbour cap without Rel's queue proof
	floorWant      uint32 // SetHeavyFloor: the base this stream takes once it receives at a heavy rate
	floorBase      uint32 // the base before the floor (0: never raised)
	floorGate      bool   // SetHeavyFloorGated: a queued probe drops the floor
	floorNeed      uint8  // queued probes in a row that drop it
	floorQ         uint8  // queued probes in a row so far
	floorQE        bool   // a queued probe in this rate epoch
	floorSoft      bool   // SetHeavyFloorSoft
	floorAt        int64  // unix ns of the last raise
	floorHold      time.Duration
	floorHoldUntil int64 // unix ns: no raise before (gated)

	recent  [awRecent]time.Duration // the last probe samples (queue rule)
	nRecent int
	// read by other streams' neighbour checks
	bg         atomic.Bool  // the servers' own control traffic
	grown      atomic.Bool  // extra > 0
	lastRecv   atomic.Int64 // unix ns of the last data received
	epochAt    int64        // receive-rate epoch start (unix ns), own bufferLock
	epochBytes uint32
	epochRate  atomic.Uint32 // bytes received in the last whole epoch
}

func newStreamAW(cfg *AutoWindow, base int) *streamAW {
	div := uint32(cfg.UpdateDiv)
	if div < 2 {
		div = 2
	}
	now := time.Now()
	return &streamAW{cfg: cfg, base: uint32(base), win: uint32(base), div: div,
		limit: initialPeerWindow, limitWin: initialPeerWindow,
		limitedAt: now, usedAt: now, tickAt: now}
}

// awConsumed is the AutoWindow version of the read side's UPD rule, called
// with bufferLock held after numRead/incr were advanced by n. It returns the
// consumed count and window to send (consumed 0: no UPD now) and the UPD's
// sequence number (sendWindowUpdateSeq).
func (s *Stream) awConsumed(n uint32) (uint32, uint32, uint32) {
	a := s.aw
	if a.off { // upstream, byte for byte
		if a.offWin > 0 || a.offDiv > 2 {
			// SetOffWindow: the same rule with its fixed window and cadence
			w := a.offWin
			if w == 0 {
				w = uint32(s.sess.config.MaxStreamBuffer)
			}
			d := max(a.offDiv, 2)
			if s.incr >= w/d || s.numRead == n || (a.pendingUPD && n > 0) {
				s.incr, a.pendingUPD = 0, false
				return s.numRead, w, s.nextUPDSeqLocked()
			}
			return 0, 0, 0
		}
		if s.incr >= uint32(s.sess.config.MaxStreamBuffer/2) || s.numRead == n {
			s.incr = 0
			return s.numRead, 0, s.nextUPDSeqLocked()
		}
		return 0, 0, 0
	}
	if !(s.incr >= a.win/a.div || s.numRead == n || (a.pendingUPD && n > 0)) {
		return 0, 0, 0
	}
	s.incr = 0
	if s.numRead == 0 {
		return 0, 0, 0
	}
	a.pendingUPD = false
	if !a.probeOn && a.limit != s.numRead+a.win {
		a.probeOn, a.probeLimit, a.probeWin, a.probeAt = true, a.limit, a.limitWin, time.Now()
	}
	a.limit, a.limitWin = s.numRead+a.win, a.win
	return s.numRead, a.win, s.nextUPDSeqLocked()
}

// awPushed accounts n received bytes (recvLoop: streamLock and bufferLock
// held) and, when they complete a probe, applies the window rules:
//
//   - queue: once the last awRecent probes of a grown window all came back
//     more than qHigh over the path's minimum, the stream's data is
//     queueing somewhere on its links (the sender's socket, the path) — data
//     other users' packets wait behind. The window loses a quarter
//     (Vegas-like). One slow probe (a loss recovery) does not count.
//   - neighbours: while another user stream on the same session (link)
//     received data in the last neighbourFor, the window is capped at
//     AutoWindow.NeighborMax, so what it queues on the shared link stays small.
//   - growth: a probe of the current window that came back within qLow of
//     the minimum, with the reader keeping up, grows the window (x2 up to 4x
//     the base, then +25%; up to the cap, if the budget grants it).
func (s *Stream) awPushed(n uint32) {
	a := s.aw
	a.numRecv += n
	nowNs := time.Now()
	ns := nowNs.UnixNano()
	a.lastRecv.Store(ns)
	if ns-a.epochAt >= int64(rateEpoch) {
		a.epochRate.Store(a.epochBytes)
		if a.floorWant > a.base && a.epochBytes >= heavyFloorEpochBytes && a.awFloorMayRaiseLocked(ns) {
			if f := a.awFloorTargetLocked(); f > a.base {
				s.awRaiseBaseLocked(f)
			}
		}
		a.floorQE = false
		a.epochAt, a.epochBytes = ns, 0
	}
	a.epochBytes += n
	if a.off {
		return
	}
	if !a.probeOn || int32(a.numRecv-a.probeLimit) <= 0 {
		return
	}
	a.probeOn = false
	now := nowNs
	sample := now.Sub(a.probeAt)
	min, ok := s.sess.awRTT(sample, now)
	if !ok || a.closed {
		return
	}
	a.recent[a.nRecent%awRecent] = sample
	a.nRecent++
	b := a.cfg.Budget
	rawMin := min
	if a.cfg.Rel {
		min += b.relBase(sample-min, now) // judge only the excess over the path's jitter
		if sample-min > relLossGap(rawMin) {
			// a loss recovery on the link (a retransmission adds a round
			// trip at once), not a queue, which builds up through the
			// smaller excesses first and is cut there: no verdict
			a.nRecent--
			return
		}
	}
	if a.floorGate && a.floorBase != 0 && a.base > a.floorBase {
		if !a.awFloorQueued(sample, min, rawMin) {
			a.floorQ = 0
		} else if a.floorQ, a.floorQE = a.floorQ+1, true; a.floorQ >= a.floorNeed {
			s.awDropFloorLocked(now) // dl77: the floor is queueing, not filling an idle link
			return
		}
	}
	if a.extra > 0 {
		// The queue rule, process-wide: every link of the tunnel crosses the
		// same path, so a queue one grown stream sees is the others' too (8
		// streams each keeping "its" few ms would stack up). A grown stream's
		// slow probe marks the path queued; while it is (queueHold), no stream
		// grows, and a grown stream whose own probe is slow too shrinks at
		// once — alone it needs awRecent slow probes in a row.
		slow := sample > min+a.cfg.qHigh(rawMin)
		if slow {
			b.queueAt.Store(now.UnixNano())
		}
		low := sample
		if a.nRecent >= awRecent {
			for _, r := range a.recent {
				low = minDur(low, r)
			}
		}
		corroborated := slow && b.queuedSince(now, rawMin) > 1
		if corroborated {
			b.cutCeiling(now, rawMin)
		}
		if (a.nRecent >= awRecent && low > min+a.cfg.qHigh(rawMin)) || corroborated {
			b.queueCuts.Add(1)
			s.awShrinkLocked(max(a.base, a.win*3/4), now)
			return
		}
	}
	limit := uint32(a.cfg.Max)
	if sc := a.shareCap(); sc > 0 && sc < limit {
		limit = sc
		if a.win > limit {
			// more heavy streams came: give way to the share at once
			b.shareCuts.Add(1)
			s.awShrinkLocked(limit, now)
			return
		}
	}
	if nb := uint32(a.cfg.NeighborMax); a.cfg.Rel && !a.strictNb && nb > 0 && a.win > max(nb, a.base) && (a.nRecent >= awRecent || a.cfg.NeighborOne) {
		// a light neighbour is capped against only while this stream's own
		// probes (its link) show a queue beyond the jitter: two in a row
		// (NeighborOne: this one) over qLow halve the window; no growth
		// then either
		low := sample
		if !a.cfg.NeighborOne {
			for _, r := range a.recent {
				low = minDur(low, r)
			}
		}
		if low > min+a.cfg.qLow(rawMin) && s.sess.awNeighborsLocked(s, now) {
			b.neighborCuts.Add(1)
			s.awShrinkLocked(max(nb, a.base, a.win/2), now)
			return
		}
	} else if nb := uint32(a.cfg.NeighborMax); (!a.cfg.Rel || a.strictNb) && nb > 0 && nb < limit && s.sess.awNeighborsLocked(s, now) {
		limit = max(nb, a.base)
		if a.win > limit {
			b.neighborCuts.Add(1)
			if a.strictNb {
				b.strictCuts.Add(1)
			}
			s.awShrinkLocked(limit, now)
			return
		}
	}
	if a.probeWin < a.win || sample > min+a.cfg.qLow(rawMin) {
		return
	}
	if q := b.queueAt.Load(); q != 0 && now.UnixNano()-q < int64(queueHold(rawMin)) {
		return // a grown stream saw the path queued a moment ago
	}
	if unread := a.numRecv - s.numRead; unread > a.win/4 {
		return // the reader is behind: the window is doing its job
	}
	a.limitedAt = now
	if a.win >= limit {
		return
	}
	// up to 4x the base double per probe (a fast start), then +12.5%: near
	// the path's capacity a small step overshoots into its queue less
	nw := a.win + a.win/8
	if a.win < 4*a.base {
		nw = a.win * 2
	}
	if nw > limit || nw < a.win {
		nw = limit
	}
	d := nw - a.win
	if !b.take(int64(d)) {
		return
	}
	b.grows.Add(1)
	if a.cfg.Share > 0 && !a.grown.Load() {
		b.heavyN.Add(1) // counted before the next sweep, so streams starting together share
	}
	a.win, a.extra, a.pendingUPD = nw, a.extra+d, true
	a.nRecent = 0 // the next verdicts are about the new window
	a.grown.Store(true)
	s.sess.returnTokens(int(d)) // the bucket grows with the window
	b.track(s)
}

// qLow / qHigh: queueing delay over the path's minimum loop RTT under which
// a window may grow, and over which (in each of the last awRecent probes)
// it shrinks by a quarter.
// QueueScale (AutoWindow) scales both: 1 (or 0) as above, 0.5 half as much
// queue, and so on.
func (c *AutoWindow) qLow(min time.Duration) time.Duration {
	return c.scale(time.Millisecond + min/32)
}

func (c *AutoWindow) qHigh(min time.Duration) time.Duration {
	return c.scale(3*time.Millisecond + min/16)
}

func (c *AutoWindow) scale(d time.Duration) time.Duration {
	if c.QueueScale > 0 {
		return time.Duration(float64(d) * c.QueueScale)
	}
	return d
}

func minDur(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

// awShrinkLocked sets the window to nw (< win) at once and tells the peer
// (bufferLock held).
func (s *Stream) awShrinkLocked(nw uint32, now time.Time) {
	a := s.aw
	if nw >= a.win {
		return
	}
	d := a.win - nw
	a.win, a.extra, a.limitedAt, a.usedAt = nw, a.extra-d, now, now
	a.probeOn, a.pendingUPD, a.nRecent = false, false, 0
	a.grown.Store(a.extra > 0)
	consumed := s.numRead
	a.limit, a.limitWin = consumed+nw, nw
	s.incr = 0
	b := a.cfg.Budget
	b.give(int64(d))
	b.shrinks.Add(1)
	atomic.AddInt32(&s.sess.bucket, -int32(d))
	if consumed > 0 {
		// the peer learns the smaller window now, unless a later UPD already
		// told it (aw163: never an older one after a newer)
		go s.sendWindowUpdateSeq(consumed, nw, s.nextUPDSeqLocked())
	}
}

// awNeighborsLocked: another user stream of the session received data in
// the last neighbourFor at a light user's rate (streamLock held). Streams marked background
// (SetAutoWindowBackground: the servers' own control streams) and grown
// ones (other heavy streams) do not count.
func (sess *Session) awNeighborsLocked(self *Stream, now time.Time) bool {
	since := now.Add(-neighbourFor).UnixNano()
	for _, t := range sess.streams {
		if t == self || t.aw == nil || t.aw.bg.Load() || t.aw.grown.Load() {
			continue
		}
		if t.aw.lastRecv.Load() >= since && t.aw.epochRate.Load() < lightEpochBytes {
			return true
		}
	}
	return false
}

// SetAutoWindowBackground marks a stream as the servers' own traffic (a
// control or stats stream): it never caps another stream's window as a
// light neighbour. A no-op without AutoWindow.
func (s *Stream) SetAutoWindowBackground() {
	if s.aw != nil {
		s.aw.bg.Store(true)
	}
}

// awTick is the sweeper's look at one grown stream; true: stop tracking it.
func (s *Stream) awTick(now time.Time, pressured bool, fair uint32) bool {
	select {
	case <-s.die:
		s.awRelease()
		return true
	default:
	}
	if s.sess.IsClosed() {
		s.awRelease()
		return true
	}
	rtt := s.sess.awRTTNow()
	s.sess.streamLock.Lock()
	defer s.sess.streamLock.Unlock()
	s.bufferLock.Lock()
	defer s.bufferLock.Unlock()
	a := s.aw
	if a.closed || a.extra == 0 {
		return true
	}
	// usage: bytes read per round trip over the last tick, doubled (the
	// window a stream needs to keep that pace with room to grow)
	if dt := now.Sub(a.tickAt); dt > 0 {
		perRTT := float64(s.numRead-a.tickRead) * float64(rtt) / float64(dt)
		if 2*perRTT >= float64(a.win/2) {
			a.usedAt = now
		}
	}
	a.tickRead, a.tickAt = s.numRead, now
	b := a.cfg.Budget
	hold := b.hold
	if pressured {
		hold = b.holdP
	}
	nw := max(a.win/2, a.base)
	shrink := now.Sub(a.limitedAt) > hold && now.Sub(a.usedAt) > hold
	if pressured && a.win > a.base+fair && now.Sub(a.limitedAt) > b.holdP {
		shrink = true // the largest windows give way first
	}
	if nb := uint32(a.cfg.NeighborMax); (!a.cfg.Rel || a.strictNb) && nb > 0 && a.win > max(nb, a.base) && s.sess.awNeighborsLocked(s, now) {
		shrink, nw = true, max(nb, a.base) // a light user came to this link: at once
		b.neighborCuts.Add(1)
		if a.strictNb {
			b.strictCuts.Add(1)
		}
	}
	if sc := a.shareCap(); sc > 0 && a.win > sc {
		shrink, nw = true, sc // more heavy streams than when it grew: down to the share
		b.shareCuts.Add(1)
	}
	if !shrink || a.numRecv-s.numRead > nw/2 {
		return false
	}
	s.awShrinkLocked(nw, now)
	return a.extra == 0
}

// awRelease returns a stream's growth (stream or session closing).
func (s *Stream) awRelease() {
	if s.aw == nil {
		return
	}
	s.bufferLock.Lock()
	a := s.aw
	d := a.extra
	a.extra, a.win, a.closed = 0, a.base, true
	s.slowLift() // hs2 l609
	a.grown.Store(false)
	s.bufferLock.Unlock()
	if d > 0 {
		a.cfg.Budget.give(int64(d))
		atomic.AddInt32(&s.sess.bucket, -int32(d))
	}
	a.cfg.Budget.untrack(s)
}

// minFilter is a windowed minimum: the smallest sample of the current and
// the previous rttFresh period, so a minimum is re-learnt within two periods
// when the path changes, but never from one sample taken inside a queue.
type minFilter struct {
	cur, prev time.Duration
	at        time.Time // start of the current period
}

func (f *minFilter) add(d time.Duration, now time.Time) {
	if f.at.IsZero() || now.Sub(f.at) > rttFresh {
		f.prev, f.cur, f.at = f.cur, d, now
		return
	}
	if d < f.cur {
		f.cur = d
	}
}

func (f *minFilter) get() time.Duration {
	if f.prev > 0 && f.prev < f.cur {
		return f.prev
	}
	return f.cur
}

// sessAW is a session's loop-RTT minimum (AutoWindow only).
type sessAW struct {
	mu sync.Mutex
	f  minFilter
	n  int // samples seen
}

// awRTT folds a probe sample into the session's minimum and returns the
// path's: the smaller of the session's and the whole process's (every link
// of a tunnel crosses the same path, so a queue one session sits in from its
// first sample on is still seen against the others' minimum). ok is false
// for a session's first samples (no minimum to judge them by yet).
func (s *Session) awRTT(sample time.Duration, now time.Time) (time.Duration, bool) {
	g := s.config.AutoWindow.Budget.rttMin(sample, now)
	s.aw.mu.Lock()
	defer s.aw.mu.Unlock()
	s.aw.f.add(sample, now)
	s.aw.n++
	m := s.aw.f.get()
	if g > 0 && g < m {
		m = g
	}
	return m, s.aw.n > 2
}

func (s *Session) awRTTNow() time.Duration {
	s.aw.mu.Lock()
	defer s.aw.mu.Unlock()
	if m := s.aw.f.get(); m > 0 {
		return m
	}
	return rttDefault
}

// rttMin folds a sample into the process-wide minimum and returns it.
func (b *WindowBudget) rttMin(d time.Duration, now time.Time) time.Duration {
	b.rmu.Lock()
	defer b.rmu.Unlock()
	b.rtt.add(d, now)
	return b.rtt.get()
}

// SetAutoWindowOff returns a stream to upstream's fixed window and update
// cadence (what it already grew is given back). For streams whose sender
// relies on the window as back-pressure, e.g. hs2's striped mconn subs,
// where a sub that drains faster than its siblings takes every chunk and the
// stripe never widens. Best called before data flows. No-op without
// AutoWindow.
func (s *Stream) SetAutoWindowOff() {
	if s.aw == nil {
		return
	}
	s.bufferLock.Lock()
	a := s.aw
	d := a.extra
	a.extra, a.win, a.off, a.probeOn, a.pendingUPD = 0, a.base, true, false, false
	a.grown.Store(false)
	s.bufferLock.Unlock()
	if d > 0 {
		a.cfg.Budget.give(int64(d))
		atomic.AddInt32(&s.sess.bucket, -int32(d))
	}
	a.cfg.Budget.untrack(s)
}

// queueHold: how long a slow probe of a grown stream holds every stream's
// growth (a few round trips, at least 300 ms).
func queueHold(min time.Duration) time.Duration {
	return max(4*min, 300*time.Millisecond)
}

// queuedSince counts this slow probe with the others of the last
// queueHold (process-wide) and returns how many there were, this one
// included.
func (b *WindowBudget) queuedSince(now time.Time, min time.Duration) int32 {
	ns := now.UnixNano()
	if w := b.queueWin.Load(); ns-w > int64(queueHold(min)) {
		b.queueWin.Store(ns)
		b.queueN.Store(1)
		return 1
	}
	return b.queueN.Add(1)
}

// The growth allowance of the whole process, AIMD (the heavy streams of a
// tunnel share one path, so they are held to it together, not each by its
// own few ms of queue): a queue that two grown streams' probes saw within
// queueHold cuts the allowance to 3/4 of what is out now (at most once per
// queueHold, never below ceilFloor); every clean second gives ceilStep back,
// up to the budget's limit. Above the allowance nothing grows and the
// sweeper shrinks the largest windows to their share of it.
const (
	ceilFloor = 8 << 20
	ceilStep  = 4 << 20
)

func (b *WindowBudget) ceiling(now time.Time) int64 {
	c := b.ceil.Load()
	if c == 0 {
		return b.limit
	}
	at := b.ceilAt.Load()
	if steps := (now.UnixNano() - at) / int64(time.Second); steps > 0 {
		nc := min(b.limit, c+steps*ceilStep)
		if b.ceilAt.CompareAndSwap(at, at+steps*int64(time.Second)) {
			b.ceil.Store(nc)
		}
		return nc
	}
	return c
}

func (b *WindowBudget) cutCeiling(now time.Time, min time.Duration) {
	ns := now.UnixNano()
	if at := b.ceilAt.Load(); b.ceil.Load() != 0 && ns-at < int64(queueHold(min)) {
		return
	}
	nc := max(int64(ceilFloor), b.used.Load()*3/4)
	b.ceil.Store(min64(nc, b.limit))
	b.ceilAt.Store(ns)
	b.ceilCuts.Add(1)
}

func min64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

// SetOffWindow sets the fixed window a stream advertises while its adaptive
// window is off (SetAutoWindowOff), n bytes (0: MaxStreamBuffer, upstream's).
// Used for hs2's striped mconn subs on Iran's side: alone on their links (no
// light user rides them), their in-order delivery stalls a round trip or two
// at every loss, so a 2 MiB window moved ~70-100 Mbit/s per sub at 1% loss.
// The next read sends the new window. The session's receive bucket is not
// raised: n should stay within it. div > 2: a window update every n/div read
// instead of every half (smaller releases at the sender: less burst).
// No-op without AutoWindow.
func (s *Stream) SetOffWindow(n, div int) {
	if s.aw == nil || n < 0 || div < 0 {
		return
	}
	s.bufferLock.Lock()
	a := s.aw
	if uint32(n) != a.offWin || uint32(div) != a.offDiv {
		a.offWin, a.offDiv = uint32(n), uint32(div)
		if a.off {
			a.pendingUPD = true
		}
	}
	s.bufferLock.Unlock()
}

// SetAutoWindowStrictNeighbor: this stream's window is held to
// AutoWindow.NeighborMax whenever a light user receives on the same session,
// at once, even under Rel (which otherwise caps only while the stream's own
// probes show a queue). For hs2's stripe subs and heavy primaries given the
// adaptive window (HS2_STRIPE_AW_HEAVY): they grow only on links that carry
// no light user and give the growth back the moment one appears. No-op
// without AutoWindow.
func (s *Stream) SetAutoWindowStrictNeighbor() {
	if s.aw == nil {
		return
	}
	s.bufferLock.Lock()
	s.aw.strictNb = true
	s.bufferLock.Unlock()
}

// SetAutoWindowOn undoes SetAutoWindowOff: the stream starts over from its
// base window under the adaptive rules. Its first probe starts at the next
// window update, against a limit no lower than the sender's (numRead + base),
// so the loop-RTT bound still holds. No-op without AutoWindow.
func (s *Stream) SetAutoWindowOn() {
	if s.aw == nil {
		return
	}
	s.bufferLock.Lock()
	a := s.aw
	if a.off && !a.closed {
		now := time.Now()
		a.off, a.probeOn, a.nRecent, a.pendingUPD = false, false, 0, true
		a.limit, a.limitWin = s.numRead+a.base, a.base
		a.limitedAt, a.usedAt, a.tickAt, a.tickRead = now, now, now, s.numRead
	}
	s.bufferLock.Unlock()
}
