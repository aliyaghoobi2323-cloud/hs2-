package engine

import (
	"context"
	"math"
	"math/rand/v2"
	"net"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/obfs"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/xtaci/smux"
)

// mtcpLink is one parallel TLS link carrying many user streams via smux. Each
// link is a full real-TLS session (Chrome fingerprint, real cert, in-stream
// auth) — the same DPI-resistant carrier as the single-link path, just N of
// them. smux multiplexes user connections onto the one TLS session so a link
// with many users still looks like a single HTTPS connection on the wire.
type mtcpLink struct {
	tls      *tlscarrier.Carrier
	sess     *smux.Session
	active   atomic.Int32
	dead     atomic.Bool
	r39Drain atomic.Bool // r39: فرسوده یا در تخلیه (LinkManager.r39MarkLocked)
	sampler  *obfs.LengthSampler
	mtr      *linkMeter
	why      func() string // why the underlying connection failed, "" if it has not

	flowMu sync.Mutex
	flows  map[*countedStream]struct{} // open user streams, for activity sampling
	copies atomic.Int32                // b302: streams in flows with copyOnly (flowMu writes)

	aid atomic.Uint64 // avoid identity (mconn_avoidkey.go), 0 until first used
}

func (l *mtcpLink) meter() *linkMeter { return l.mtr }

// downReason says why the link is no longer usable, for the log.
func (l *mtcpLink) downReason() string {
	if l.why != nil {
		if r := l.why(); r != "" {
			return r
		}
	}
	if l.dead.Load() {
		return "marked dead"
	}
	return "session ended (keepalive timeout or closed by the other server)"
}

// tcpStats reads the link socket's TCP_INFO (retransmits for loss-based health,
// chrono counters for upload pressure). Linux only; (zero,false) elsewhere.
func (l *mtcpLink) tcpStats() (tcpStat, bool) {
	if l.tls == nil { // a bare session (tests)
		return tcpStat{}, false
	}
	return tcpStats(l.tls.TCPConn())
}

func (l *mtcpLink) OpenStream() (stream, error) {
	s, err := l.sess.OpenStream()
	if err != nil {
		return nil, err
	}
	l.active.Add(1)
	cs := &countedStream{Stream: s, link: l, lastActive: time.Now()}
	l.flowMu.Lock()
	if l.flows == nil {
		l.flows = map[*countedStream]struct{}{}
	}
	l.flows[cs] = struct{}{}
	l.flowMu.Unlock()
	return cs, nil
}

// flowSnap summarises a link's user streams for one sampler tick.
type flowSnap struct {
	open    int       // user streams open on the link
	flowing int       // streams whose rate EWMA is >= flowingRate (real traffic)
	heavy   int       // ... of which at a download's rate (heavyRate; HS2_HEAVY_BACKLOG: queue-building)
	recent  int       // streams that moved a byte within the recent window
	last    time.Time // most recent byte on any stream
}

// flowSource is implemented by links that can report per-stream activity (the
// real mtcpLink; test fakes too). A link without it reports open = Active() and
// no flowing streams.
type flowSource interface {
	flowStats(now time.Time, dt, recent time.Duration) flowSnap
}

// flowStats updates each open user stream's rate EWMA (τ = flowTau) from the
// bytes it moved since the last call and reports how many are "flowing". A
// stream counts as flowing at >= flowingRate while it is still moving data
// (within flowRecent): a reconnect handshake (~4 KiB once) peaks well below
// the rate and keepalives never reach it, while any real transfer — even one
// of eight flows sharing a 400 kbit/s throttled link — does. Only the pool's sampler goroutine calls this, so the per-stream
// bookkeeping needs no atomics; the data path only does one atomic add.
func (l *mtcpLink) flowStats(now time.Time, dt, recent time.Duration) flowSnap {
	var fs flowSnap
	alpha := flowAlpha(dt)
	l.flowMu.Lock()
	defer l.flowMu.Unlock()
	for cs := range l.flows {
		b := cs.bytes.Load()
		if cs.copyOnly.Load() {
			if cs224CopyIdle.Load() && b != cs.prevBytes {
				cs.lastActive = now // cs224: a copy sub moving bytes is not idle (idleStreams)
			}
			cs.prevBytes = b
			fs.open++
			continue
		}
		steady := false
		if b != cs.prevBytes {
			if dt > 0 {
				rate := float64(b-cs.prevBytes) / dt.Seconds()
				cs.ewma += float32(alpha * (rate - float64(cs.ewma)))
				steady = rate >= flowSteadyRate
			}
			cs.prevBytes, cs.lastActive = b, now
		} else if dt > 0 {
			cs.ewma -= float32(alpha * float64(cs.ewma))
		}
		cs.steady = (cs.steady<<1 | b2u(steady)) & 7
		if heavyBacklog {
			bl := cs.backlog.Load()
			if dt > 0 {
				rate := float64(bl-cs.prevBacklog) / dt.Seconds()
				cs.backlogEwma += float32(alpha * (rate - float64(cs.backlogEwma)))
			}
			cs.prevBacklog = bl
		}
		fs.open++
		if float64(cs.ewma) >= flowingRate && now.Sub(cs.lastActive) <= flowRecent || cs.steady == 7 {
			fs.flowing++
		}
		if cs.heavy(now) {
			fs.heavy++
		}
		if now.Sub(cs.lastActive) <= recent {
			fs.recent++
		}
		if cs.lastActive.After(fs.last) {
			fs.last = cs.lastActive
		}
	}
	return fs
}

// heavy reports whether the stream counts as heavy at this sample: still
// moving data and fast (heavyRate), or with HS2_HEAVY_BACKLOG queue-building
// (backlogChunk): most of what it moves, and backlogFloorRate at least, went
// in backlog chunks. Sampler only, after the stream's EWMAs were updated.
func (cs *countedStream) heavy(now time.Time) bool {
	if now.Sub(cs.lastActive) > flowRecent {
		return false
	}
	if !heavyBacklog {
		return float64(cs.ewma) >= heavyRate
	}
	return float64(cs.backlogEwma) >= backlogFloorRate && cs.backlogEwma >= backlogShare*cs.ewma
}

// idleCand is a user stream that has been silent for the reclaim window,
// with its byte counter at the time it was chosen.
type idleCand struct {
	cs   *countedStream
	snap uint64
}

// idleStreams returns up to max user streams that have not moved a byte for at
// least idle. The caller closes them outside the lock, and only if their byte
// counter is still unchanged (a stream that woke up in between is spared).
func (l *mtcpLink) idleStreams(now time.Time, idle time.Duration, max int) []idleCand {
	l.flowMu.Lock()
	defer l.flowMu.Unlock()
	var out []idleCand
	for cs := range l.flows {
		if len(out) >= max {
			break
		}
		if b := cs.bytes.Load(); b == cs.prevBytes && now.Sub(cs.lastActive) >= idle {
			out = append(out, idleCand{cs: cs, snap: b})
		}
	}
	return out
}

// slowStreams returns up to max user streams that are not flowing (rate EWMA
// below flowingRate and not steady), with their byte counters — what holds a
// link long after its real traffic left: app keepalives and idle sessions
// that still trickle.
func (l *mtcpLink) slowStreams(max int) []idleCand {
	l.flowMu.Lock()
	defer l.flowMu.Unlock()
	var out []idleCand
	for cs := range l.flows {
		if len(out) >= max {
			break
		}
		if slowSkipCopy && cs.copyOnly.Load() { // HS2_LB_SLOW_SKIP_COPY (lb_copyslow81.go)
			continue
		}
		if float64(cs.ewma) < flowingRate && cs.steady != 7 {
			out = append(out, idleCand{cs: cs, snap: cs.bytes.Load()})
		}
	}
	return out
}

// flowAlpha is the EWMA weight for a sample dt apart with time constant flowTau.
func flowAlpha(dt time.Duration) float64 {
	if dt <= 0 {
		return 0
	}
	return 1 - math.Exp(-dt.Seconds()/flowTau.Seconds())
}

// OpenRawStream opens a stream that is not counted as a user.
func (l *mtcpLink) OpenRawStream() (*smux.Stream, error) { return l.sess.OpenStream() }

func (l *mtcpLink) Active() int32 { return l.active.Load() }

// Alive reports usability: the smux session is open and the link was not
// marked dead. (A link that stops receiving is caught by the pool's suspect
// check and the session's keepalive; there is no separate per-link probe.)
func (l *mtcpLink) Alive() bool {
	if l.sess == nil || l.sess.IsClosed() || l.dead.Load() {
		return false
	}
	return true
}
func (l *mtcpLink) Close() error {
	if l.sess != nil {
		l.sess.Close()
	}
	if l.tls == nil { // a bare session (tests)
		return nil
	}
	return l.tls.Close()
}

// countedStream decrements the link's active count when a user stream closes,
// so load-based assignment stays accurate.
type countedStream struct {
	*smux.Stream
	link  *mtcpLink
	done  atomic.Bool
	bytes atomic.Uint64 // payload bytes moved either way (data path: atomic add only)
	// backlog: the part of bytes moved in backlog chunks (backlogChunk),
	// either way; read only with HS2_HEAVY_BACKLOG.
	backlog atomic.Uint64
	// copyOnly: an mconn's second light sub (HS2_MCONN). It carries copies
	// of what the connection's first sub carries, so it is not counted as
	// demand (flowing/heavy/recent): counting it doubled the users the
	// autopilot saw and the links it built (42 → 80 in the lab).
	copyOnly atomic.Bool
	r39Sub   atomic.Pointer[msub] // r39: زیراتصال mconn روی این جریان (lm_r39_holdlone.go)

	// sampler-only bookkeeping (see mtcpLink.flowStats)
	prevBytes  uint64
	lastActive time.Time
	ewma       float32 // bytes/s, time constant flowTau
	steady     uint8   // last 3 samples: moved at least flowSteadyRate
	// HS2_HEAVY_BACKLOG: the backlog counter at the last sample and its rate
	// EWMA (bytes/s, flowTau)
	prevBacklog uint64
	backlogEwma float32
}

// moved counts n payload bytes of one Read or Write. A chunk of backlogChunk
// or more (one smux frame at most when read) was waiting at its sender: the
// data path's only extra cost is that compare and, for such a chunk, one
// atomic add.
func (c *countedStream) moved(n int) {
	if n <= 0 {
		return
	}
	c.bytes.Add(uint64(n))
	if n >= backlogChunk || n >= SmuxFrameSize {
		c.backlog.Add(uint64(n))
	}
}

func (c *countedStream) Read(p []byte) (int, error) {
	n, err := c.Stream.Read(p)
	c.moved(n)
	return n, err
}

func (c *countedStream) Write(p []byte) (int, error) {
	n, err := c.Stream.Write(p)
	c.moved(n)
	return n, err
}

func (c *countedStream) Close() error {
	if c.done.CompareAndSwap(false, true) {
		c.link.active.Add(-1)
		c.link.flowMu.Lock()
		if _, in := c.link.flows[c]; in && c.copyOnly.Load() {
			c.link.copies.Add(-1) // b302 (mconn_b302.go)
		}
		delete(c.link.flows, c)
		c.link.flowMu.Unlock()
	}
	return c.Stream.Close()
}

// mtcpDialer opens mtcp links: dial the TLS carrier, then start a smux client
// session over it.
type mtcpDialer struct {
	addr, sni string
	sharedKey []byte
	bindIP    string // optional local source IP
	sampler   *obfs.LengthSampler
	// front: the dial side of the link front (tlscarrier/front.go) and this
	// path's profile (nil: tls, today's front).
	front   tlscarrier.Dialer
	profile *tlscarrier.FrontProfile
	// peerNames (rel47, optional): tlscarrier.DialPath.PeerTargetNames.
	peerNames func() []string
}

// smux tuning, shared by both ends of a link.
var (
	// SmuxFrameSize is the largest data frame. Streams take turns frame by
	// frame, so this bounds how long a small reply waits behind a bulk
	// transfer sharing the link.
	SmuxFrameSize = 16 << 10
	// SmuxStreamBuffer is the per-stream receive window: how far one stream
	// may run ahead of its reader. Flow control keeps a slow reader from
	// piling data into the link.
	SmuxStreamBuffer = 2 << 20
	// SmuxSessionBuffer bounds all streams of one link together.
	SmuxSessionBuffer = 8 << 20
)

func newSmuxConfig() *smux.Config {
	c := smux.DefaultConfig()
	c.Version = 2
	// Randomize the keepalive cadence per session so idle links across the pool
	// (and across servers) do not all emit the same fixed ~5s beat — a
	// cross-session timing fingerprint. The NOP frame itself is already
	// size-disguised by the length shaper (shape.go). smux sends the NOP on
	// every beat, busy or idle (one small frame per 4–8 s per side); the
	// edge's suspect check relies on it reaching an idle link. Timeout stays
	// well above the largest interval so a couple of missed beats never
	// falsely kill a link.
	c.KeepAliveInterval = time.Duration(4000+rand.IntN(4000)) * time.Millisecond // 4–8s
	c.KeepAliveTimeout = 24 * time.Second
	if quietIdle {
		// The session watchdog (quiet.go) times the link out instead: 24 s as
		// here while it is busy, longer only while it is quiet-idle.
		c.KeepAliveTimeout = quietSmuxBackstop
	}
	c.MaxFrameSize = SmuxFrameSize
	c.MaxReceiveBuffer = SmuxSessionBuffer
	c.MaxStreamBuffer = SmuxStreamBuffer
	c.AutoWindow = smuxAutoWin        // HS2_SMUX_AUTOWIN (smux_autowin.go); nil: off
	c.SmallFirst = smuxSmallFirst     // HS2_SMUX_SMALL_FIRST (smux_smallfirst.go); 0: off
	c.StallTimeout = smuxStallTimeout // HS2_SMUX_STALL_S (smux_stall.go)
	c.SendBatch = smuxSendBatch       // HS2_SMUX_SENDBATCH (smux_sendbatch.go); 0: off
	return c
}

func (d *mtcpDialer) DialLink(ctx context.Context) (Link, error) {
	car, err := d.front.DialFront(ctx, tlscarrier.DialPath{Addr: d.addr, SNI: d.sni, BindIP: d.bindIP, Key: d.sharedKey, Profile: d.profile, PeerTargetNames: d.peerNames})
	if err != nil {
		return nil, err
	}
	return newEdgeLink(car, d.sampler)
}

// newEdgeLink wraps an authenticated TLS carrier as an edge-side mtcp link: a
// smux CLIENT that opens one stream per user connection. It is shared by the
// direct edge (which DIALS the carrier) and the reverse edge (which ACCEPTS it),
// because the edge's smux role is the same either way — only who established the
// TLS connection differs.
func newEdgeLink(car *tlscarrier.Carrier, sampler *obfs.LengthSampler) (*mtcpLink, error) {
	mtr := &linkMeter{statsPoll: make(chan struct{}, 1), l488Tcp: car.TCPConn()}
	sess, why, err := newSession(car.RawConn(), false, sampler, mtr)
	if err != nil {
		car.Close()
		return nil, err
	}
	l := &mtcpLink{tls: car, sess: sess, sampler: sampler, mtr: mtr, why: why}
	memTrack(l, &memObjLinks)
	if mtr.quiet != nil {
		mtr.quiet.setUsers(func() bool { return l.Active() > 0 })
	}
	trackEdgeLinkUp(l) // HS2_MCONN_STRIPE_UP's gate (mconn_stripe_up.go); nothing when off
	return l, nil
}

// closed reports when the link's smux session ends, so a reverse-edge accept
// handler can hold the carrier open for the link's lifetime.
func (l *mtcpLink) closed() <-chan struct{} { return l.sess.CloseChan() }

// NewMTCPDialer builds a link dialer for the manager. bindIP (optional) is the
// local source address links are dialled from.
func NewMTCPDialer(addr, sni string, sharedKey []byte, bindIP string) LinkDialer {
	return &mtcpDialer{addr: addr, sni: sni, sharedKey: sharedKey, bindIP: bindIP, sampler: obfs.NewHTTPSLengthSampler(), front: tlscarrier.TLSFront{}}
}

// NewMTCPDialerFront is NewMTCPDialer over the front its profile names (nil:
// tls, exactly NewMTCPDialer). An unsupported front fails at construction.
func NewMTCPDialerFront(addr, sni string, sharedKey []byte, bindIP string, prof *tlscarrier.FrontProfile) (LinkDialer, error) {
	f, err := tlscarrier.DialerFor(prof)
	if err != nil {
		return nil, err
	}
	return &mtcpDialer{addr: addr, sni: sni, sharedKey: sharedKey, bindIP: bindIP, sampler: obfs.NewHTTPSLengthSampler(), front: f, profile: prof}, nil
}

var _ net.Conn = (*net.TCPConn)(nil)

// FailingDialer is a LinkDialer whose every dial fails with err (a path whose
// front this build does not support).
func FailingDialer(err error) LinkDialer { return failingDialer{err} }

type failingDialer struct{ err error }

func (f failingDialer) DialLink(context.Context) (Link, error) { return nil, f.err }

// WithPeerTargetNames gives an mtcp link dialer the peer's reality server_names
// (tlscarrier.DialPath.PeerTargetNames, rel47); other dialers are returned as
// they are.
func WithPeerTargetNames(d LinkDialer, names func() []string) LinkDialer {
	if m, ok := d.(*mtcpDialer); ok {
		m.peerNames = names
	}
	return d
}
