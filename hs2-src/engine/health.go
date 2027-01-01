package engine

import (
	"net"
	"sync/atomic"
	"time"
)

// Per-link health: the edge pool watches each link's real throughput and error
// rate so it can (a) route new users onto healthy links with headroom, and (b)
// spot a link that has gone soft-bad — alive but slow or stalling — and heal it
// by dialing a replacement first, then draining the bad one, without dropping
// the users already on it. All of this is LOCAL to the dialing side, so it needs
// no protocol change and works against an un-upgraded peer.

const (
	// healthTick is how often the pool samples per-link stats and re-evaluates.
	healthTick = 2 * time.Second
	// gpAlpha is the EWMA weight for per-link goodput (higher = more reactive).
	// Goodput is used for logging/diagnostics, not for the degrade decision.
	gpAlpha = 0.4
	// A link is judged only when it moved at least activeBytes in the sample, so
	// idle links (whose low throughput is not the link's fault) are never
	// condemned. This is what keeps a healthy link with idle users safe.
	activeBytes = 96 << 10
	// mss approximates bytes per packet, to turn a byte delta into a packet count
	// for the loss fraction.
	mss = 1400
	// lossFrac: a link retransmitting more than this fraction of its packets while
	// active is treated as degraded (real path loss, not idle users).
	lossFrac = 0.12
	// degradeStreak: consecutive bad samples before a link is declared degraded,
	// so a brief loss burst is not enough.
	degradeStreak = 3
	// flowTau / flowingRate / flowRecent: a user stream is "flowing" (real
	// traffic, counted for sizing) while its rate EWMA with time constant
	// flowTau is at least flowingRate and it moved a byte within flowRecent,
	// or while it moves data steadily (flowSteadyRate).
	// Handshakes and keepalives stay far below the rate; the recency cut ends
	// a finished burst (a page load) at once instead of along the EWMA's tail.
	flowTau     = 10 * time.Second
	flowingRate = 2 << 10 // bytes/s (16 kbit/s)
	flowRecent  = 6 * time.Second
	// flowSteadyRate: a stream that moved at least this much in each of the
	// last 3 samples is flowing whatever its average — many flows sharing a
	// severely throttled link each get very little, but they never pause,
	// unlike a handshake (one sample) or a keepalive (one every half minute).
	flowSteadyRate = 256 // bytes/s
	// heavyRate: a user stream whose rate EWMA is at least this while it is
	// still moving data is "heavy" — a download, a video stream — for link
	// placement (HS2_PICK_CLASS). Interactive traffic (a game, a call's audio,
	// browsing between page loads) stays well below it.
	heavyRate = 128 << 10 // bytes/s (1 Mbit/s)
	// With HS2_HEAVY_BACKLOG=1 "heavy" means queue-building instead of fast
	// (heavyBacklog, mtcpLink.flowStats): a stream is heavy while at least
	// backlogShare of what it moves, and at least backlogFloorRate, goes in
	// backlog chunks — single reads/writes of backlogChunk or more. Both
	// relay copiers read their source with a 32 KiB buffer and write what
	// they got as one stream Write, so a chunk that large only forms when
	// that much was already waiting at the sender: its previous Write sat on
	// a full smux window or a busy link writer. Upload chunks are the edge's
	// own Writes; download chunks are the edge's Reads, one smux frame each,
	// as large as the exit's Write was (up to SmuxFrameSize). A 3 Mbit/s call
	// on a link with room gathers ~4 KB between two reads; a download that
	// fills the link writes full buffers.
	backlogChunk     = 16 << 10 // bytes (capped at SmuxFrameSize)
	backlogFloorRate = 32 << 10 // bytes/s (256 kbit/s): a small stream that waited is not heavy
	backlogShare     = 0.5
	// blockedMin: a Write shorter than this is CPU work (copying/encrypting a
	// 16 KiB frame takes microseconds), not a wait for the network; only longer
	// waits count as the link being path-limited. Without this filter a writer
	// that always has data reads as ~90% "blocked" even on an unlimited path.
	blockedMin = time.Millisecond
	// A degraded link takes no new users and is replaced at once
	// (make-before-break); its own users are moved off it in steps:
	//   - after maxDrain, its connections that moved no data for drainStall
	//     are closed (FIN; the app reconnects onto a healthy link): idle ones,
	//     and on a link that is really stuck every one, 15 s after its data
	//     stopped — the link goes with them. A connection whose data still
	//     passes stays, however little moves (an SSH session being typed in,
	//     a game's beat, a pause shorter than drainStall);
	//   - it keeps them only while the pool can refill without its slot: a
	//     draining link does not count against max (all links stay within
	//     max + drainHeadroom), the reverse exit is asked for its replacement
	//     at once, and when the pool is at its ceiling and short of serving
	//     links the oldest draining links close as before (slotsBackLocked);
	//   - after maxDrainActive the link is closed with whatever is left: in the
	//     load test, users kept on a link losing 20% had p90 1.6-2.7 s for as
	//     long as they stayed (5 min then), against 0.2-0.4 s a minute after a
	//     reconnect — 45 s more lets a page, a video segment or a short
	//     download finish, and no longer;
	// (Closing every user after maxDrain cut 60-90 active connections per
	// degraded link in the load test.)
	maxDrain       = 45 * time.Second
	drainStall     = 15 * time.Second
	maxDrainActive = 90 * time.Second

	// warmStartLinks: the pool comes up at this size (clamped to the envelope)
	// rather than at min, so a burst of connections arriving right after start
	// spreads across enough links to beat per-connection throttling immediately —
	// user connections pin to a link for life, so links that appear only later
	// cannot rescue a flow that already landed on a crowded one. The autopilot
	// then shrinks toward min when the tunnel turns out to be idle, or grows
	// toward max under sustained load: sized right at the start, adjusted after.
	warmStartLinks = 8
	// retireAfterDrop: after the reverse edge lowers its target it waits this
	// long before closing an idle link, so the exit has already learned the lower
	// target (pool-control sends within ~1s) and retires that slot rather than
	// redialing it.
	retireAfterDrop = 4 * time.Second

	// Control channel (phase 3): the edge opens one control stream per link and
	// exchanges a tiny ping/pong with the exit every controlInterval to learn the
	// download-direction retransmits and the round-trip time.
	controlInterval = 3 * time.Second
)

// linkMeter holds the raw counters for one link. It is deliberately dumb: it
// sums bytes (split by direction) and stalls; the manager turns deltas into an
// EWMA goodput on its own cadence. peerRetrans and rttMicros are filled by the
// per-link control channel (phase 3) with the far side's download-path
// retransmits and the measured round-trip time.
type linkMeter struct {
	// path is the link's path key (connPathKey: "local>remote" IPs), set
	// once in newSession before the link is used (HS2_DUP_PATHS).
	path string
	// direct (l689): the edge dialed this link (set with path).
	direct bool
	// dirLeft: its path went to the other direction in an emergency (Iran, lb_dirfall.go).
	dirLeft atomic.Bool
	split   bool // one connection each way (lb_split.go)
	// halfDead: one of a split link's halves carries nothing any more (lb_splithalf.go).
	halfDead atomic.Bool
	// udp: the link runs inside a TCP-over-UDP carrier (lb_tou.go, set with path).
	udp bool
	gre bool   // ... and that carrier is GRE
	in  string // ... and this is its inner address on this side
	// touDead: that carrier is down now (Iran, lb_touwarm.go).
	touDead atomic.Bool
	// touLast: take this link after every other one (lb_toulast.go).
	touLast atomic.Bool
	// touLastAt: ctrlNow when the mark came on (lb_toumove.go).
	touLastAt atomic.Int64
	// touDeadAt: ctrlNow when its carrier was last seen down (touStands; one goroutine).
	touDeadAt int64
	// touLossy: a marked plain link loses packets (touLossTick); the counts it
	// was last judged from (that goroutine only).
	touLossy        atomic.Bool
	touSegs, touBad uint64
	// touSlow: a plain link standing in an RTO while a carrier is down.
	touSlow atomic.Bool
	// touLate: ... or with an ack overdue (touOverdue).
	touLate atomic.Bool
	// touFall: a plain link of a path whose carrier died lately.
	touFall atomic.Bool
	// touOut: ... nothing we send gets through (touMute).
	touOut atomic.Bool
	// tcp is the link's kernel socket on the exit (set before it is shared;
	// nil elsewhere): the per-path status view reads its TCP_INFO (lbview.go).
	tcp     *net.TCPConn
	rdBytes atomic.Uint64 // payload bytes read (download, from the peer)
	wrBytes atomic.Uint64 // payload bytes written (upload, to the peer)
	// er92 (HS2_MCONN_RESCUE): ctrlNow of the last read / write with bytes,
	// kept only while the key is on (mconn_rescue_watch.go).
	lastRd atomic.Int64
	lastWr atomic.Int64
	// pendSince: ctrlNow of the first write after the last read (bytes sent
	// that nothing has answered since).
	pendSince atomic.Int64
	// wrStart: ctrlNow when the Write now in progress began (0: none), l613.
	wrStart atomic.Int64
	// l664At: HS2_L664_TXMARK: the path's sends are unanswered since then (0: no), lm_l664_txstall.go.
	l664At atomic.Int64
	// p32Ack: HS2_P32_ACKPROOF: the last look at which the peer is known to have acked (mconn_p32_ackproof.go).
	p32Ack p32AckMark
	// l676 (exit, mconn_l676_txdark.go): the last look with ACK progress or nothing in flight (0: not tracked); no progress for a while
	l676At  atomic.Int64
	l676Sus atomic.Bool
	// l488 FRESHBACK (mconn_l488_freshback.go): ctrlNow of the read that
	// ended a pending silence (0: not recovering), and the edge link's socket.
	l488Rec atomic.Int64
	l655Tx  atomic.Bool  // HS2_L655_TXSTUCK (lm_l655_txstuck.go)
	l627Ack atomic.Int64 // HS2_L627_ACKDST: bytes_acked پس از این لحظه پیش رفته است (mconn_l627_iran.go)
	l488Tcp *net.TCPConn
	stalls  atomic.Uint64 // write errors / timeouts
	l607    l607Bucket    // l607: resend bytes put on this link in the window
	// users: user connections riding this link on the exit; the LB
	// rebalance retires only a link with none (lb_auto.go, lbRetirable).
	users atomic.Int32
	// usersZeroAt: ctrlNow when users last fell to 0 (l508g, lb_l508g_retiresafe.go).
	usersZeroAt atomic.Int64
	// l78Born: ctrlNow when the exit's link came up (zdu_l78_halfborn.go).
	l78Born atomic.Int64
	// l3s: L3 (TUN) streams on this link. Not users: the TUN rides every
	// link (l3mtcp), and a retired link only moves its flows to another
	// (l3Set), so they do not hold a link against the rebalance.
	l3s atomic.Int32
	// wrBlocked is the cumulative time the link's single smux writer spent
	// waiting for the socket to accept data (only waits > blockedMin count).
	// Divided by elapsed time it is the fraction of time the PATH, not the
	// application, was the limit: with TCP_NOTSENT_LOWAT set, sendmsg waits once
	// ~32 KiB is queued unsent, so a link whose network is not taking data
	// shows ~100%, and one with spare capacity ~0% however busy it is. Measured
	// on the loopback: unlimited path 0%, a 2 MB/s bottleneck 99.8%.
	wrBlocked atomic.Int64 // nanoseconds

	// heavyN is how many of the link's user streams ran at a download's rate
	// (heavyRate) at the last sample: the edge's sampleHealth and the exit's
	// exitTraffic.sample store it, the TUN side channel's lane (HS2_L3_LANE)
	// reads it with one atomic load.
	heavyN atomic.Int32
	// stQUs / stQAt: the socket's queueing delay (srtt − minrtt, µs) and
	// when it was read (unix ns), cached for the stripe's scavenger gate
	// (exit, HS2_MCONN_STRIPE, mconn_stripe_scav.go).
	stQUs atomic.Int64
	stQAt atomic.Int64
	// stripeN: stripe subs riding this link (exit) or holds on it (Iran),
	// HS2_MCONN_STRIPE: the TUN lane counts the link heavy while there is
	// one, used or not, and leaves it at once.
	stripeN atomic.Int32
	// steerCut: the link's path is cut by the steering (HS2_LB_STRIPE_STEER,
	// Iran; set each steer tick): the stripe sender puts nothing new on it
	// while a stripe sub on a path not cut can take the chunk.
	steerCut atomic.Bool
	// laneAt: the TUN lane (HS2_L3_LANE) last sent an interactive packet
	// (ping, game, call) over this link (ctrlNow ns); a shared stripe sub
	// (HS2_MCONN_STRIPE_SHARE) keeps off such a link.
	laneAt atomic.Int64

	// Exit-side download stats (edge only; see stats.go). statsPoll carries the
	// sampler's "poll now" (cap 1); statsState is statsPending/OK/Unsupported;
	// peer holds the latest record received from the exit.
	statsPoll  chan struct{}
	l587       l587Link // HS2_L587_IDLECLOSE (mconn_l587_idleclose.go)
	statsState atomic.Int32
	statsSeq   atomic.Uint32
	peer       atomic.Pointer[statsRec]

	// peerMax is the exit's link-pool ceiling as it told us over kindInfo
	// (peerinfo.go); 0 = not known (older exit, or not exchanged yet).
	peerMax atomic.Uint32
	// peerInfo is the other server's whole kindInfo message (nil = none yet,
	// or an older hs2). Edge only: infoDone — the first exchange attempt is
	// over, so the link may carry user connections (until then it carries
	// none: it must know whether to tag them, routes.go); infoRefused — the
	// exit closed the exchange (an older hs2: definitive, never tag).
	peerInfo    atomic.Pointer[peerInfo]
	infoDone    atomic.Bool
	infoRefused atomic.Bool
	// zduOld: the link is peerOld in its LinkManager (zdu_counts.go, set
	// only with HS2_ZDU on); the L3 picker keeps new packets off it (zdu_l3.go).
	zduOld atomic.Bool
	// zduL3At: ctrlNow of the last TUN packet over the link either way (HS2_ZDU
	// on only; review M3: zduBootClose never closes a link carrying TUN flows).
	zduL3At atomic.Int64

	// guard watches the link's smux session for a reader stuck on a full
	// receive buffer (wedge.go); set once by newSession, before any stream.
	guard *sessGuard
	// quiet is the link's HS2_QUIET_IDLE state (quiet.go); nil without the
	// key. Set once by newSession, before any stream.
	quiet *quietState

	peerRetrans atomic.Uint64 // exit-side cumulative TCP retransmits (download loss)
	// peerPmtu / peerMss: the peer's path MTU and send MSS for this link's
	// socket as its control messages carried them (0: none yet, or an older
	// peer); mt135, lb_pmtu135.go.
	peerPmtu, peerMss atomic.Uint32
	// peerLoss is what the last pong said and what this side had received
	// when it came: the download loss rule judges the window between two
	// pongs, its retransmits against the segments (or bytes) that came in
	// over that same window. Pongs come every controlInterval (3 s), not on
	// the 2 s health tick: judged per tick, a tick with no pong read as no
	// loss and one with a pong as 3 s (or 6 s) of resends over 2 s of bytes
	// — the verdict followed pong jitter, not loss (30% resent with steady
	// pongs: never; 9% with jittery ones, as on busy links at peak: drained).
	peerLoss  atomic.Pointer[peerLossRec]
	rttMicros atomic.Uint64 // last control round-trip time, microseconds
	peerSeen  atomic.Bool   // a control response has been received at least once
	// ctrlWait is when (ctrlNow) the oldest control ping still unanswered was
	// sent, 0 if none waits (see ctrlWaitOf); ctrlAnsweredSent is when the
	// last ping that got its own answer was sent.
	ctrlWait         atomic.Int64
	ctrlAnsweredSent atomic.Int64
}

// peerLossRec is one pong's download-loss reading (see linkMeter.peerLoss).
type peerLossRec struct {
	n      uint64 // pongs read so far on this link (1 = the first)
	rt     uint64 // the exit's cumulative retransmits, as the pong said
	segsIn uint32 // data segments this side had received (0: kernel lacks it)
	rd     uint64 // payload bytes this side had read (fallback denominator)
	at     int64  // ctrlNow when the pong was read
}

// meteredConn counts the bytes a link carries, by direction. It sits above the
// length shaper so it measures real payload, not padding.
type meteredConn struct {
	net.Conn
	m *linkMeter
}

func (c *meteredConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.m.rdBytes.Add(uint64(n))
		if rescueOn.Load() {
			now := ctrlNow()
			l488OnRead(c.m, now)
			c.m.lastRd.Store(now)
		}
	}
	return n, err
}

func (c *meteredConn) Write(p []byte) (int, error) {
	t0 := time.Now()
	wp := l613WrPend.Load()
	if wp {
		c.m.wrStart.Store(ctrlNow()) // l613 HS2_L613_WRPEND (mconn_l613_wrpend.go)
	}
	n, err := c.Conn.Write(p)
	if d := time.Since(t0); d > blockedMin {
		c.m.wrBlocked.Add(int64(d))
	}
	if n > 0 {
		c.m.wrBytes.Add(uint64(n))
		if rescueOn.Load() {
			now := ctrlNow()
			if c.m.lastWr.Load() <= c.m.lastRd.Load() {
				c.m.pendSince.Store(now) // first write since the last read
			}
			c.m.lastWr.Store(now)
		}
	}
	if wp {
		c.m.wrStart.Store(0)
	}
	if err != nil {
		c.m.stalls.Add(1)
	}
	return n, err
}

// tcpStat is one TCP_INFO snapshot of a link socket (see tcpStats).
type tcpStat struct {
	retrans      uint64 // cumulative retransmitted segments
	busyUs       uint64 // time with data in flight or queued (chrono)
	rwndUs       uint64 // part of busy limited by the peer's receive window
	sndbufUs     uint64 // part of busy limited by our send buffer
	deliveryRate uint64 // kernel delivery-rate estimate, bytes/s
	notsent      uint32 // bytes queued but not yet sent
	chronoValid  bool   // the kernel reports chrono counters (busy > 0)
	// Data segments sent (retransmits included) and received (Linux ≥ 4.6;
	// 0 on older kernels): the loss fraction's denominator, counted the way
	// retrans is — per segment on the wire, whatever the frame sizes and
	// padding (payload bytes / mss misread a link of small frames, up to 10×).
	segsOut, segsIn uint32
	oooIn           uint32 // segments received out of order (Linux ≥ 5.4)
	// Smoothed and lowest round trip (µs) and bytes the peer acknowledged:
	// the queue controller's view of the path (queuectl.go).
	rttUs, minRttUs uint32
	bytesAcked      uint64
	// For the post-release watch (wedge_watch.go): bytes received from the
	// peer, the retransmission backoff and congestion state, and the rto (µs).
	bytesRcvd        uint64
	backoff, caState uint8
	// unacked: segments in flight not yet acknowledged (b278 l3_b278.go,
	// ul268 mconn_ul268.go).
	unacked uint32
	cwnd    uint32 // segments (l79)
	rtoUs   uint32
	// lastAck: how long ago the kernel last took an ack (any packet of a live
	// peer carries one); lastAckOK: it was read (l589).
	lastAck   time.Duration
	lastAckOK bool
	// split: what the peer sends comes on another socket (lb_split.go), rxAge
	// is its lastAck: see heardAge.
	split bool
	rxAge time.Duration
	// The effective path MTU of this socket's sends (effMtu: the kernel's
	// PMTU, or less when MTU probing lowered the send MSS after a blackhole),
	// the kernel's PMTU itself, the send MSS and the MSS this side advertised
	// (mt135, lb_pmtu135.go).
	pmtu, kpmtu, sndMss, advMss uint32
}

// heardAge is how long ago anything came on the socket the peer's data comes
// on. An ack of our own writes proves that only when it is the same socket: the
// half of a split link we read can be dead while the other one is acked.
func (s tcpStat) heardAge() time.Duration {
	if s.split {
		return s.rxAge
	}
	return s.lastAck
}

// metered is implemented by a link that carries a linkMeter and can read its
// socket's TCP_INFO. Links that do not implement it never soft-degrade and never
// count as pressed (they still reap on hard death).
type metered interface {
	meter() *linkMeter
	tcpStats() (tcpStat, bool)
}

// linkMeterOf returns the meter of a Link, or nil if it has none.
func linkMeterOf(l Link) *linkMeter {
	if m, ok := l.(metered); ok {
		return m.meter()
	}
	return nil
}

// linkTCPStatsOf returns a Link's TCP_INFO snapshot, or (zero,false).
func linkTCPStatsOf(l Link) (tcpStat, bool) {
	if m, ok := l.(metered); ok {
		return m.tcpStats()
	}
	return tcpStat{}, false
}

// WarmSize is the link count a pool comes up at with no history: the exit's
// first dial count in reverse matches the edge's first target (no churn).
func WarmSize(min, max int) int { return warmSize(min, max) }
