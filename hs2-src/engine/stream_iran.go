package engine

import (
	"context"
	"net"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/obfs"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// IranConfig configures the Iran (edge) side of stream mode: the side users
// connect to. In the DIRECT direction it dials the link pool to the kharej; in
// the REVERSE direction it instead LISTENS and accepts links the kharej dials
// in (RevServer/RevListener set), while still originating the user streams.
type IranConfig struct {
	Dialer   LinkDialer
	Min, Max int // link pool bounds (tls mode: 1, 1)
	PerLink  int // concurrently active flows per link the pool sizes for
	ListenIP string
	Ports    []string
	UDP      bool      // also forward UDP on Ports
	TUN      tunWriter // non-nil: carry hs0 packets as a side channel
	Log      func(string, ...any)
	// ACME, if set, answers HTTP-01 challenge requests on its ports (acme.go);
	// nil = every user connection is forwarded exactly as before.
	ACME *ACMEResponder
	// Ready, if set, runs once when the local side is up: the TUN pump, the
	// link manager and (reverse) the link accept loop are started and every
	// user port is bound. It does not wait for a link: a peer that is down
	// must not hold a Type=notify unit in "activating" (zdu350 S2). nil = no-op.
	Ready func()

	// Reverse edge: accept links from the kharej instead of dialing. When set,
	// Dialer/Min/Max are ignored and the pool grows/shrinks with what the peer
	// dials in.
	RevServer   tlscarrier.Acceptor // reverse: the listen side of the link front (nil: direct)
	RevListener net.Listener
	RevDirect   *DirectKeeper // l689: paths this side dials itself (nil: none)
	// LB advertises capLB to the exit (lb enabled on this side: it listens on,
	// or dials, extra IPs). A Dialer built by NewLBLinkDialer reports its
	// per-path state in the stats.
	LB bool
	// Advert (lb on): this side's own address list, announced to the exit, and
	// the exit's, taken by the dialing side (lb_advert.go). Sets capLBAdvert.
	Advert *LBAdvert

	// DrainIdle: a connection on a retiring link that has moved nothing for
	// this long is closed so the link can finish. 0 = the default (310 s, above
	// xray's 300 s connIdle); negative = never.
	DrainIdle time.Duration

	// WarmLinks (> 0): come up at this many links instead of warmStartLinks —
	// the target the pool had before a restart (the caller keeps it across
	// restarts), so users reconnecting after a restart under load spread over
	// as many links as they had.
	WarmLinks int

	// OnStart, if set, is called once with a function that returns a live
	// snapshot of the link pattern, so the caller can publish it for monitoring.
	OnStart func(StatsFn)
}

// StatsFn returns a live snapshot of the link pattern.
type StatsFn func() PoolStats

// RunIran brings up the link pool and the user-facing listeners and serves
// until ctx ends. Listeners never depend on a link being up: a user who
// arrives during a reconnect waits briefly for one.
func RunIran(ctx context.Context, cfg IranConfig) error {
	logf := cfg.Log
	if logf == nil {
		logf = func(string, ...any) {}
	}
	setGuardLog(cfg.Log)
	l675Up.Store(true) // the "rc15p27 keys" line (mconn_l666_earlylane.go)
	reverse := cfg.RevServer != nil
	var lm *LinkManager
	if reverse {
		// The reverse edge cannot dial, but it still runs the full autopilot over
		// the same [min,max] envelope: it decides the link count from the users
		// and throughput it sees and sends it to the exit (which dials) over the
		// pool-control channel.
		lm = NewLinkManager(nil, cfg.Min, cfg.Max, cfg.PerLink, logf)
		lm.accept = true
	} else {
		lm = NewLinkManager(cfg.Dialer, cfg.Min, cfg.Max, cfg.PerLink, logf)
	}
	if cfg.DrainIdle != 0 {
		lm.SetDrainIdle(cfg.DrainIdle)
	}
	lm.SetWarm(cfg.WarmLinks)
	if cfg.LB || lbOf(cfg.Dialer) != nil {
		lm.EnableSteer() // HS2_LB_STEER (lb_auto2.go); off: nothing changes
	}
	if cfg.Advert != nil {
		cfg.Advert.OnReport(lm.SteerReport)     // the dialing side's path report (lb_report.go)
		cfg.Advert.SetZDUCurrent(lm.zduCurrent) // b436: the report from the current Kharej (zdu_report436.go)
		if b331SparePath && lbAuto2 {
			cfg.Advert.SetServing(lm.edgePathCounts) // b331: per-path serving counts (lb_sparepath331.go)
		}
	}
	// A link carries user connections only once its kindInfo exchange is over,
	// so each one knows whether the exit routes port tags (routes.go).
	lm.gateInfo = true
	mine := peerInfo{MaxLinks: lm.max, Caps: capPortTags | capL3Quiet | l3DupCap() | mconnCap() | quietCap(), Ext: infoExt(), Inst: zduInfoInst()}
	if cfg.LB {
		mine.Caps |= capLB
	}
	if cfg.Advert != nil {
		mine.Caps |= capLBAdvert
		go cfg.Advert.runEdge(ctx)
	}
	if lb := lbOf(cfg.Dialer); lb != nil && !reverse {
		lb.setPeerState(func() (bool, bool) {
			if pi := lm.exitInfo.Load(); pi != nil && pi.V2 {
				return true, pi.Caps&capLB != 0
			}
			return false, false
		})
		go lb.Run(ctx)
		lm.pathCooled = func(l Link) bool { return lb.cooledLink(l) }
		lm.shrinkShares = func(ms []*managedLink) ([]string, map[string]int) {
			ls := make([]Link, len(ms))
			for i, ml := range ms {
				ls[i] = ml.link
			}
			return lb.shrinkKeys(ls)
		}
	}
	if reverse && cfg.Advert != nil {
		// The reverse edge listens on the lb addresses but holds no balancer:
		// a shrink keeps the shares of this side's own addresses (each
		// remote% is that address's share of the links, whatever the exit's
		// sources), keyed by the address a link arrived on.
		lm.shrinkShares = func(ms []*managedLink) ([]string, map[string]int) {
			// HS2_LB_AUTO2: the shares the dialing side uses now (its report),
			// not the configured ones — with lossy addresses cut, the good
			// ones are over their configured share on purpose, and keeping
			// to it here retired exactly the links the exit had moved there.
			if lbAuto2 {
				if rep, ok := cfg.Advert.PeerReport(); ok && time.Since(rep.At) <= lbReportFresh && rep.Auto {
					return revShrinkKeys(ms, reportShares(rep))
				}
			}
			return revShrinkKeys(ms, cfg.Advert.Mine())
		}
		if lbAuto2 && lbCutDrain { // lb_cutdrain.go
			lm.cutPaths = func() map[string]int {
				rep, ok := cfg.Advert.PeerReport()
				if !ok || time.Since(rep.At) > lbReportFresh || !rep.Auto {
					return nil
				}
				return cutPathsFromReport(rep)
			}
		}
	}
	for _, p := range cfg.Ports {
		if n, err := strconv.Atoi(p); err == nil && n > 0 && n <= 65535 {
			mine.Ports = append(mine.Ports, n)
		}
	}
	if cfg.UDP {
		mine.Flags |= flagUDP
	}
	var l3 *l3Set
	if cfg.TUN != nil {
		l3 = newL3Set()
		lm.setL3Cut(&l3.cut) // HS2_LB_RESCUE_CUT_L3: this tunnel's cut paths (l3_cutavoid.go)
		go l3.pumpTun(ctx, cfg.TUN)
		go l3.logDrops(ctx, logf)
	}
	// Every new link gets a control channel (health feedback) and a stats
	// channel (the exit's download-side pressure), each in its own goroutine,
	// and, in TUN mode, its L3 side-channel stream. On the reverse edge each
	// link also carries the pool-control stream that tells the exit the desired
	// link count.
	lm.OnLink = func(l Link) {
		trackEdgeLink(ctx, l, reverse) // the reverse edge accepted it (m4f251); HS2_QUEUE_CTL_UP (a no-op without it)
		go openControl(ctx, l, logf)
		go openStats(ctx, l, logf)
		// HS2_L90_ADVRETRY (lb_l90_advretry.go)
		cfg.Advert.early(l)
		go func() { // tell the exit our ceiling and user ports, learn its own
			mtr := linkMeterOf(l)
			for i := 0; ; i++ {
				if i > 0 && !sleepCtx(ctx, infoSlowRetry) {
					return
				}
				openInfo(ctx, l, mine)
				if mtr == nil || mtr.infoRefused.Load() || !l.Alive() || ctx.Err() != nil {
					return
				}
				if v := mtr.peerInfo.Load(); v != nil {
					lm.exitInfo.Store(v) // what links whose own answer is late go by
					lm.zduNoteInfo(v)    // ZDU: a new peer instance may be current (zdu_pin.go)
					if cfg.Advert != nil && v.V2 && v.Caps&capLBAdvert != 0 {
						cfg.Advert.addLink(l)
					}
					lm.l592WaitGo(ctx, l, mine) // HS2_L592_GOSIGNAL: a new exit before GO (zdu_l592.go)
					return
				}
				// No answer in all of openInfo's tries (a congested link): the
				// link goes by the pool's answer meanwhile; keep asking, slowly,
				// so it never stays without one for its whole life.
			}
		}()
		if reverse {
			go openPoolCtl(ctx, l, lm, logf, func() { lm.markPoolRefused(l) })
		}
		if l3 != nil {
			openL3(ctx, l, l3, cfg.TUN, logf)
		}
	}
	if cfg.OnStart != nil {
		if lb := lbOf(cfg.Dialer); lb != nil && !reverse {
			view := newPathView(false)
			view.logf = logf
			keyOf := func(ml *managedLink) string { return lb.pathOf(ml.link) }
			cfg.OnStart(func() PoolStats {
				st := lm.Stats()
				st.LB = lb.Stats()
				st.Paths, st.PathTotal = view.build(lb.viewDefs(), lm.viewLinks(keyOf))
				st.PathSide = "dial"
				st.Verdicts = lb.Verdicts()
				markLossSrc(st.Paths, false)
				return st
			})
		} else if reverse && cfg.LB {
			// The reverse edge holds no balancer: a row per address it is
			// reached on, its share from this side's announced list.
			view := newPathView(false)
			view.logf = logf
			pairView := newPathView(false)
			keyOf := func(ml *managedLink) string {
				if ml.mtr == nil {
					return ""
				}
				return listenKey(ml.mtr.path)
			}
			cfg.OnStart(func() PoolStats {
				st := lm.Stats()
				links := lm.viewLinks(keyOf)
				var mine []LBAdvertIP
				if cfg.Advert != nil {
					mine = cfg.Advert.Mine()
				}
				st.Paths, st.PathTotal = view.build(listenDefs(mine, len(links)), links)
				st.PathSide = "listen"
				// Pairs: one row per (Iran IP, kharej IP) path.
				pl := make([]pathLink, len(links))
				for i, l := range links {
					pl[i] = l
					if l.local != "" && l.remote != "" {
						pl[i].path = l.local + ">" + l.remote
					}
				}
				st.Pairs, _ = pairView.build(nil, pl)
				if rep, ok := cfg.Advert.PeerReport(); ok && time.Since(rep.At) <= lbReportFresh {
					applyReport(st.Paths, rep, func(p LBPeerPath) string { return p.Remote })
					applyReport(st.Pairs, rep, func(p LBPeerPath) string {
						if p.Local == "" {
							return ""
						}
						return p.Remote + ">" + p.Local
					})
					st.Report, st.Verdicts = &rep, rep.Verdicts
				} else if f, r, v := lm.steerRows(); f != nil {
					applySteer(st.Paths, f, r, listenKey)
					applySteer(st.Pairs, f, r, func(p string) string { return p })
					st.Verdicts = v
				}
				markLossSrc(st.Paths, false)
				markLossSrc(st.Pairs, false)
				return st
			})
		} else {
			cfg.OnStart(lm.Stats)
		}
	}
	if edgeQueue.on {
		go edgeQueue.run(ctx, logf)
	}
	if reverse && cfg.RevDirect != nil {
		lm.wantTurn, lm.splitTurn = cfg.RevDirect.WantTurn, cfg.RevDirect.SplitTurn
	}
	go lm.Run(ctx)
	l559Start(ctx, lm, cfg.Ports) // HS2_L559_PROBE (l559_probe.go)
	if reverse {
		go acceptReverseLinks(ctx, cfg.RevListener, cfg.RevServer, lm, logf)
		if k := cfg.RevDirect; k != nil {
			sampler := obfs.NewHTTPSLengthSampler()
			go k.run(ctx, func(car *tlscarrier.Carrier, from string) { serveEdgeCarrier(ctx, car, from, lm, sampler, logf) })
		}
	}

	for _, p := range cfg.Ports {
		bind := net.JoinHostPort(cfg.ListenIP, p)
		port, _ := strconv.Atoi(p) // the tag the exit routes by (0: none)
		// b428: EADDRINUSE waits in the background (listen_retry.go).
		tw, err := listenUserRetry(ctx, p+"/tcp", logf, func() (net.Listener, error) { return ListenReuse(bind) }, func(ln net.Listener) {
			go func() { <-ctx.Done(); ln.Close() }()
			go serveUserPort(ctx, ln, &cfg, lm, p, port, logf)
		})
		if err != nil {
			return err
		}
		msg := "tcp"
		if cfg.UDP {
			uw, err := listenUserRetry(ctx, p+"/udp", logf, func() (net.PacketConn, error) { return listenPacketUDP(bind) }, func(pc net.PacketConn) {
				go func() { <-ctx.Done(); pc.Close() }()
				go serveUserUDP(ctx, pc, lm, port, logf)
			})
			if err != nil {
				return err
			}
			tw = tw || uw
			msg = "tcp+udp"
		}
		if tw {
			logf("user port %s waiting for its address (%s), carried over the link pool once bound", p, msg)
			continue
		}
		logf("user port %s open (%s), carried over the link pool", p, msg)
	}
	if cfg.Ready != nil {
		cfg.Ready()
	}
	<-ctx.Done()
	return nil
}

// serveUserPort is a user port's accept loop (b428: split out so a bind that
// waited on EADDRINUSE starts it later).
func serveUserPort(ctx context.Context, ln net.Listener, cfg *IranConfig, lm *LinkManager, p string, port int, logf func(string, ...any)) {
	// A user port must not die on a transient accept error (out of
	// file descriptors under a connection flood): back off and retry.
	var bo acceptBackoff
	for {
		c, err := ln.Accept()
		if err != nil {
			if !bo.wait(ctx, err, logf, "user port "+p) {
				return
			}
			continue
		}
		bo.ok()
		if cfg.ACME.On(port) {
			go acmeServeUser(cfg.ACME, c, port, func(c net.Conn) { serveUserTCP(ctx, c, lm, port) })
			continue
		}
		go serveUserTCP(ctx, c, lm, port)
	}
}

// pickWait returns a link, waiting up to a few seconds for one to come up.
// hold: the connection may also wait in the refill hold (refill.go) for a link
// with room while the pool refills after a start or a total loss — at most
// refillHoldMax, and the hold never refuses it. UDP flows pass false (their
// port's read loop is shared).
func pickWait(ctx context.Context, lm *LinkManager, hold bool) (Link, func(), bool) {
	for i := 0; i < 40; i++ {
		if !hold {
			if l, rel, ok := lm.Pick(); ok {
				return l, rel, true
			}
		} else if l, rel, ok, w := lm.pickHeld(); ok {
			return l, rel, true
		} else if w != nil {
			ml, ok := lm.waitHeld(ctx, w) // HS2_REFILL_WAIT_MS (refill_wait.go)
			if !ok {
				return nil, nil, false
			}
			if ml != nil {
				return ml.link, lm.releaseFor(ml), true
			}
			continue // the hold ended with no link up: the ordinary wait
		}
		select {
		case <-ctx.Done():
			return nil, nil, false
		case <-time.After(150 * time.Millisecond):
		}
	}
	return nil, nil, false
}

// userStreamHeader is what opens a user stream on link l: the kind tagged with
// the user port whenever the exit routes tags — it then decides with the table
// it has now (2 bytes once per stream, inside TLS) — else the untagged kind
// every exit understands. What the exit said on THIS link decides; a link
// whose exchange has not been answered yet (slow, still retrying) goes by what
// the pool's other links learned from the exit (pool, may be nil). An exit
// that refused the exchange is never tagged.
func userStreamHeader(l Link, udp bool, port int, pool *peerInfo) []byte {
	if mtr := linkMeterOf(l); mtr != nil && port > 0 && port <= 65535 {
		pi := mtr.peerInfo.Load()
		if pi == nil && !mtr.infoRefused.Load() {
			pi = pool
		}
		if pi.tags() {
			k := kindTCPPort
			if udp {
				k = kindUDPPort
			}
			return []byte{k, byte(port >> 8), byte(port)}
		}
	}
	if udp {
		return []byte{kindUDP}
	}
	return []byte{kindTCP}
}

// openStream opens a user stream for a connection that came in on the user
// port `port` (0: unknown — never tagged).
func openStream(ctx context.Context, lm *LinkManager, udp bool, port int) (stream, func(), bool) {
	st, release, _, ok := openStreamOn(ctx, lm, udp, port)
	return st, release, ok
}

// openStreamSkip is openStream leaving out the links in skip while another
// link can take the stream (b449h: serveUserTCP's fallback after a failed
// mconn open).
func openStreamSkip(ctx context.Context, lm *LinkManager, port int, skip []Link) (stream, func(), bool) {
	st, release, _, ok := openStreamOnSkip(ctx, lm, false, port, skip)
	return st, release, ok
}

// openStreamOn is openStream, also returning the link the stream is on (UDP
// flows keep it for the ZDU move, zdu_udpmove.go).
func openStreamOn(ctx context.Context, lm *LinkManager, udp bool, port int) (stream, func(), Link, bool) {
	return openStreamOnSkip(ctx, lm, udp, port, nil)
}

// openStreamOnSkip is openStreamOn starting with the links in skip left out;
// each try's failed link joins them (b449h, mconn_b449h_openskip.go).
func openStreamOnSkip(ctx context.Context, lm *LinkManager, udp bool, port int, skip []Link) (stream, func(), Link, bool) {
	// A link can die between Pick and OpenStream; try another one.
	t0 := time.Now()
	skip = slices.Clip(skip)
	for try := 0; try < 3; try++ {
		link, release, ok := pickWaitSkip(ctx, lm, !udp, skip)
		if !ok {
			obs.openErr.Add(1)
			return nil, nil, nil, false
		}
		st, err := link.OpenStream()
		if err == nil {
			if _, err = st.Write(userStreamHeader(link, udp, port, lm.exitInfo.Load())); err == nil {
				obs.openLat.observe(uint64(time.Since(t0).Microseconds()))
				return st, release, link, true
			}
			st.Close()
		}
		skip = append(skip, link) // b449h: the next try leaves it out
		release()
	}
	obs.openErr.Add(1)
	return nil, nil, nil, false
}

func serveUserTCP(ctx context.Context, user net.Conn, lm *LinkManager, port int) {
	// HS2_MCONN: one connection over several links (mconn_link.go), when the
	// exit reads it; otherwise, or when no sub could be opened, the one stream.
	fb := false
	var skip []Link
	if mconnOn.Load() && lm.exitInfo.Load().mconn() {
		done, failed := serveUserMConn(ctx, user, lm, port)
		if done {
			return
		}
		fb, skip = true, failed
	}
	st, release, ok := openStreamSkip(ctx, lm, port, skip)
	if !ok {
		if fb {
			b449gOpen.fbFail.Add(1) // b449g diagnostic
		}
		user.Close()
		return
	}
	defer release()
	if relayStreamHC(user, st, guardOf(st), hcIf(halfCloseStream(st), hcEdge)) { // hc183
		streamLocalRst.Add(1) // fx170: the download was cut; the user got an RST
	}
}

// udpFlow is one client address on a UDP user port: its datagrams wait in q
// for the flow's own writer, so the port's one read loop never waits on a
// link — before, it wrote each datagram itself, and a user whose link was
// throttled or busy (a DPI-slowed link, or an upload faster than the link)
// held up every other user of the port: in a test one user uploading 4.8
// Mbit/s over a 2 Mbit/s link left the others 34% of their datagrams, 430 ms
// late. A full queue drops the datagram, as a full UDP socket would.
type udpFlow struct {
	q     chan []byte
	qb    atomic.Int64 // bytes waiting in q
	last  time.Time    // under the port's mu
	st    stream       // nil until the flow's stream is open (under mu)
	mtr   *linkMeter   // the meter of st's link (under mu; nil: none): the ZDU move (zdu_udpmove.go)
	stop  chan struct{}
	ended bool // stop is closed (under mu)
}

const (
	udpFlowQueue = 256       // datagrams waiting for a flow's link
	udpFlowBytes = 512 << 10 // ... and their bytes at most
)

// end stops the flow (idle, or its stream failed). Caller holds the port's mu.
func (f *udpFlow) end() {
	if !f.ended {
		f.ended = true
		close(f.stop)
		if f.st != nil {
			f.st.Close()
		}
	}
}

// serveUserUDP gives each client address its own stream (so one flow's loss
// or backlog never stalls another) and closes flows after udpIdle.
func serveUserUDP(ctx context.Context, pc net.PacketConn, lm *LinkManager, port int, logf func(string, ...any)) {
	var mu sync.Mutex
	flows := map[string]*udpFlow{}
	go func() {
		t := time.NewTicker(udpSweepEvery())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			mu.Lock()
			sweepUDPFlows(flows, time.Now())
			mu.Unlock()
		}
	}()
	// run is one flow: it opens the flow's stream (the read loop does not
	// wait for a link), then writes what the client sends while a reader
	// returns what comes back.
	run := func(key string, addr net.Addr, f *udpFlow) {
		gone := func() {
			mu.Lock()
			f.end()
			if flows[key] == f {
				delete(flows, key)
			}
			mu.Unlock()
		}
		st, release, link, ok := openStreamOn(ctx, lm, true, port)
		if !ok {
			gone()
			return
		}
		defer release()
		mu.Lock()
		if f.ended {
			mu.Unlock()
			st.Close()
			return
		}
		f.st, f.mtr = st, linkMeterOf(link)
		mu.Unlock()
		done := make(chan struct{})
		go func() {
			defer close(done)
			rb := make([]byte, maxDatagram)
			for {
				p, err := readDatagram(st, rb)
				if err != nil {
					break
				}
				pc.WriteTo(p, addr)
				mu.Lock()
				f.last = time.Now()
				mu.Unlock()
			}
			gone()
		}()
		for {
			select {
			case p := <-f.q:
				f.qb.Add(-int64(len(p)))
				if writeDatagram(st, p) != nil {
					gone()
				}
				continue
			case <-f.stop:
			case <-ctx.Done():
				gone()
			}
			break
		}
		<-done // the stream is closed: the reader ends, then the slot is released
	}
	buf := make([]byte, maxDatagram)
	for {
		n, addr, err := pc.ReadFrom(buf)
		if err != nil {
			mu.Lock()
			for k, f := range flows {
				f.end()
				delete(flows, k)
			}
			mu.Unlock()
			return
		}
		key := addr.String()
		mu.Lock()
		f := flows[key]
		if f == nil {
			f = &udpFlow{q: make(chan []byte, udpFlowQueue), stop: make(chan struct{})}
			flows[key] = f
			go run(key, addr, f)
		}
		f.last = time.Now()
		mu.Unlock()
		if f.qb.Load()+int64(n) > udpFlowBytes {
			obs.udpDrops.Add(1)
			continue // the flow's link is behind: drop
		}
		p := append([]byte(nil), buf[:n]...)
		select {
		case f.q <- p:
			obs.udpQueued.observe(uint64(f.qb.Add(int64(n))))
		default: // drop
			obs.udpDrops.Add(1)
		}
	}
}

// openL3 opens the TUN side-channel stream on a fresh link.
func openL3(ctx context.Context, l Link, set *l3Set, dev tunWriter, logf func(string, ...any)) {
	ro, ok := l.(rawStreamOpener)
	if !ok {
		return
	}
	st, err := ro.OpenRawStream()
	if err != nil {
		return
	}
	if _, err := st.Write([]byte{kindL3}); err != nil {
		st.Close()
		return
	}
	pl := newStreamL3LinkQ(st, peerL3Quiet(linkMeterOf(l)), sessReadsOf(linkMeterOf(l)), quietOf(linkMeterOf(l)))
	pl.heavy = heavyOf(linkMeterOf(l))
	pl.stripe = stripeNOf(linkMeterOf(l)) // HS2_MCONN_STRIPE (l3_lane.go)
	pl.lane = laneOf(linkMeterOf(l))      // HS2_MCONN_STRIPE_SHARE
	pl.dupOK = peerL3Dup(linkMeterOf(l))
	if mtr := linkMeterOf(l); mtr != nil {
		pl.path = mtr.path
		pl.touLast = &mtr.touLast
		pl.zduOld = &mtr.zduOld // ZDU peerOld mark (zdu_l3.go)
		pl.peer = &mtr.peerInfo // d421: dup dedup and second link per peer process
		pl.zduL3 = &mtr.zduL3At // ZDU review M3 (zdu_gate.go)
	}
	if _, ok := l.(metered); ok {
		pl.txStat = func() (tcpStat, bool) { return linkTCPStatsOf(l) } // HS2_B278_L3STALL
	}
	set.add(pl)
	go func() {
		set.serveLink(ctx, pl, dev)
		set.remove(pl)
	}()
}
