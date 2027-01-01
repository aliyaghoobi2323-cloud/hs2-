package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/obfs"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/touaddr"
)

// Reverse direction for the stream carriers (mtcp/tls).
//
// The data path and the smux roles are unchanged from direct: the iran EDGE is
// the smux client that originates one stream per user connection, and the
// kharej EXIT is the smux server that delivers streams to the panel. Only WHO
// DIALS the TLS carrier flips: in reverse the kharej dials the iran edge, so the
// first SYN originates abroad. This is what helps when outbound-from-iran is
// filtered but inbound-to-iran is not, or when the kharej is behind NAT.
//
//	direct : iran = TLS client (dials) + smux client ; kharej = TLS server + smux server
//	reverse: iran = TLS server (listens) + smux client ; kharej = TLS client (dials) + smux server

// The reverse edge's accept cap: this server's ceiling holds in reverse too,
// so an exit dialing far more (its min_links above our max, an old exit that
// redials whatever is closed) cannot make a small edge hold hundreds of
// sessions. The cap is twice max plus a little: after the Kharej server
// restarts or its path changes, this side still counts the old links until
// it notices they are dead (TCP_USER_TIMEOUT 20 s), and the new links must
// fit next to them. A refused link is held reverseRefuseHold before it is
// closed, so an exit that redials at once (an older hs2) loops at most once
// per hold per slot rather than as fast as handshakes go.
const (
	reverseAcceptSlack = 8
	reverseRefuseHold  = 5 * time.Second
)

// reverseAcceptCap is the most links the reverse edge holds.
func reverseAcceptCap(max int) int { return 2*max + reverseAcceptSlack }

// acceptReverseLinks runs on the iran edge in reverse: it accepts the TLS
// carriers the kharej dials in, wraps each as an edge (smux-client) link, and
// feeds it to the pool. Each accepted link is held open for its lifetime so the
// user-stream pool keeps it.
func acceptReverseLinks(ctx context.Context, ln net.Listener, srv tlscarrier.Acceptor, lm *LinkManager, logf func(string, ...any)) {
	sampler := obfs.NewHTTPSLengthSampler()
	go func() { <-ctx.Done(); ln.Close() }()
	var bo acceptBackoff
	for {
		conn, err := ln.Accept()
		if err != nil {
			if !bo.wait(ctx, err, logf, "reverse link listener") {
				return
			}
			continue
		}
		bo.ok()
		from := touaddr.Of(conn.RemoteAddr()).String()
		if h, _, err := net.SplitHostPort(from); err == nil {
			from = h
		}
		go guardAccept(ctx, srv, conn, logf, func(car *tlscarrier.Carrier) {
			if car.SplitID() != nil { // tlscarrier/split.go
				tlscarrier.OfferSplit(car)
				return
			}
			if car.IsUp() {
				if f := LBUpRelay.Load(); f != nil {
					(*f)(car)
				}
				car.Close()
				return
			}
			if car.IsProbe() {
				servePathProbe(car) // lb_tou.go
				return
			}
			serveEdgeCarrier(ctx, car, from, lm, sampler, logf)
		})
	}
}

// serveEdgeCarrier runs one authenticated link of a reverse edge until it
// ends: accepted from the exit, or dialed by this side and started by the
// exit (l689, lb_direct.go).
func serveEdgeCarrier(ctx context.Context, car *tlscarrier.Carrier, from string, lm *LinkManager, sampler *obfs.LengthSampler, logf func(string, ...any)) {
	// This server's ceiling holds in reverse too: an exit that dials
	// far more (an older one, or its min_links above our max) would
	// otherwise make a small edge hold hundreds of sessions.
	if n := lm.alive(); n >= reverseAcceptCap(lm.max) { // live links: dead ones are on their way out
		if k, since := lm.noteOverCap(); k > 0 {
			when := ""
			if since > 0 {
				when = " in the last " + fmtDur(since)
			}
			logf("mtcp: refused %d reverse link(s)%s (latest from %s): this server holds at most %d (twice its max_links %d + %d) — check the Kharej server's min_links/max_links",
				k, when, from, reverseAcceptCap(lm.max), lm.max, reverseAcceptSlack)
		}
		select { // see reverseRefuseHold
		case <-ctx.Done():
		case <-time.After(reverseRefuseHold):
		}
		car.Close()
		return
	}
	l, err := newEdgeLink(car, sampler)
	if err != nil {
		car.Close()
		return
	}
	lm.AddLink(l, from)
	// Hold the carrier open until the link's smux session ends, then take
	// it out of the pool at once (and log why) instead of waiting for the
	// next health tick.
	select {
	case <-ctx.Done():
		l.Close()
	case <-l.closed():
		lm.DropLink(l, from)
	}
}

// runKharejReverse runs on the kharej exit in reverse: it maintains a DYNAMIC
// pool of links dialed to the iran edge (exit_pool.go). The edge, which alone
// sees the users and the throughput, drives the count over the pool-control
// channel between RevMin and RevMax; RevLinks is only the size held until the
// edge first speaks (so an older edge with no pool-control still gets a working
// pool).
func runKharejReverse(ctx context.Context, cfg KharejConfig, l3 *l3Set, logf func(string, ...any)) error {
	min, max := cfg.RevMin, cfg.RevMax
	if min < 1 {
		min = 1
	}
	if max < min {
		max = min
	}
	initial := cfg.RevLinks
	if initial < min {
		initial = min
	}
	if initial > max {
		initial = max
	}
	dial := func() (dialedLink, error) { return cfg.RevDial() }
	lb := cfg.RevLB
	if lb != nil {
		lb.setPeerState(func() (bool, bool) { return cfg.peers.capState(capLB) })
		if l3 != nil {
			lb.setL3Cut(&l3.cut) // HS2_LB_RESCUE_CUT_L3: this tunnel's cut paths (l3_cutavoid.go)
		}
		dial = func() (dialedLink, error) { return lbDialCarrier(lb, cfg.RevDialPath, false) }
	}
	pool := newExitPool(ctx, min, max, dial, logf)
	if lb != nil { // b443: a ZDU boot spare dials a proven path (zdu_gate.go)
		pool.bootDial = func() (dialedLink, error) { return lbDialCarrierBoot(lb, cfg.RevDialPath) }
	}
	if zduOn.Load() {
		zduExitPoolRef.Store(pool) // ZDU warm need (zdu_gate.go)
	}
	if lb != nil {
		lb.setSpare(pool.addSpares)       // HS2_LB_AUTO2 spare dials (lb_spare.go); returns the dials started
		lb.setMinDial(pool.addSpareMin)   // HS2_LB_MINPATH (lb_minpath.go)
		lb.setFallDial(pool.addSpareFall) // HS2_L95_FALLFILL (lb_fallfill.go)
		pool.turnKeep = lb.turnKeep       // HS2_L83_TURNFILL (lb_l83_turn.go)
		lb.setSpareWant(pool.target)      // HS2_LB_SPARE_EDGE (lb_spare176.go)
		lb.setPoolOver(pool.overWant)     // rebal329: honest rebalance log (exit_honest329.go)
		if b331SparePath {
			lb.setSparePast(pool.addSparePast) // b331 (lb_sparepath331.go)
			if cfg.Advert != nil {
				cfg.Advert.OnServing(lb.setEdgeCounts)
			}
		}
		go lb.Run(ctx)
	}
	if lb != nil && cfg.Advert != nil { // the path report after each advert answer (lb_report.go)
		cfg.Advert.SetReport(func() []byte { return zduReportOut(func() []byte { return encodeReport(lb.report()) }) }) // b436: none while draining (zdu_report436.go)
	}
	if lb != nil {
		pool.scoutDial = func() (dialedLink, error) { return lbDialCarrier(lb, cfg.RevDialPath, true) }
	} else if cfg.RevDialScout != nil {
		pool.scoutDial = func() (dialedLink, error) { return cfg.RevDialScout() }
	}
	pool.peers = cfg.peers     // the live links; each carries the edge's ceiling (kindInfo)
	pool.traffic = cfg.traffic // this exit's own user connections and throughput
	// serve captures the pool so a link's pool-control stream can resize it; set
	// before any slot starts, then start the pool at its initial size.
	pool.serve = func(ctx context.Context, car dialedLink) string {
		if lb != nil {
			defer lb.release(car)
		}
		return serveReverseLink(ctx, car.(*tlscarrier.Carrier), cfg, l3, pool)
	}
	if cfg.OnStart != nil {
		stats := pool.stats
		if lb != nil {
			view := newPathView(true)
			view.logf = logf
			stats = func() PoolStats {
				st := pool.stats()
				st.LB = lb.Stats()
				st.Paths, st.PathTotal = view.build(lb.viewDefs(), lb.viewLinks())
				st.PathSide = "dial"
				st.Verdicts = lb.Verdicts()
				markLossSrc(st.Paths, true)
				return st
			}
		}
		cfg.OnStart(stats)
	}
	pool.setTarget(initial)
	<-ctx.Done()
	return nil
}

// serveReverseLink runs the smux server over one reverse carrier and delivers
// its streams to the panel, returning when the link dies or ctx ends — with
// why it ended, in operator words (the first socket error if there was one).
// pool (may be nil) lets the link's pool-control stream resize the exit pool.
func serveReverseLink(ctx context.Context, car *tlscarrier.Carrier, cfg KharejConfig, l3 *l3Set, pool *exitPool) string {
	mtr := &linkMeter{tcp: tcpConnOf(car)}                      // download-side counters, reported over kindStats
	sess, why, err := newSession(car.RawConn(), true, nil, mtr) // smux server
	if err != nil {
		return "session setup failed: " + describeNetErr(err)
	}
	cfg.peers.add(mtr)               // the edge's ceiling this link reports counts only while it is up
	l676Track(mtr, sess.CloseChan()) // l676 HS2_L676_TXDARK
	zduExitBind(ctx, mtr)            // HS2_ZDU: the slot learns its link's Iran instance (zdu_exit.go)
	var lbRetired atomic.Bool
	if cfg.RevLB != nil {
		cfg.RevLB.attach(car, lbHooks{
			stats: func() (tcpStat, bool) { return tcpStats(tcpConnOf(car)) },
			mtr:   mtr,
			retire: func() bool {
				if !lbRetirableSafe(mtr) { // l508g HS2_L508_RETIRESAFE (lb_l508g_retiresafe.go)
					return false
				}
				return l587Shut(mtr, func() { // HS2_L587_IDLECLOSE: Iran stops using it first
					lbRetired.Store(true)
					car.Close()
				})
			},
		})
	}
	defer exitQueue.track(car, false)()  // reverse: the exit dialed it (m4f251)
	defer ccExit.track(tcpConnOf(car))() // cc203 (link_ccrefresh.go)
	defer cfg.peers.zduExitMark()        // HS2_ZDU: re-mark older-Iran links (zdu_exitl3.go); runs after remove
	defer cfg.peers.remove(mtr)
	defer stripeTrack(mtr)() // HS2_MCONN_STRIPE's gate (mconn_stripe_scav.go)
	// Close the session when ctx ends, so AcceptStream unblocks and this returns
	// instead of hanging on a link the edge keeps alive with keepalives.
	closed := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			sess.Close()
		case <-closed:
		}
	}()
	var downErr error
	for {
		st, err := sess.AcceptStream()
		if err != nil {
			downErr = err
			break
		}
		go serveStream(ctx, st, cfg, l3, car, pool, mtr)
	}
	close(closed)
	sess.Close()
	if lbRetired.Load() {
		return "retired by the lb rebalance (idle link moved to a path under its share)"
	}
	if w := cfg.RevLB.closeReason(car); w != "" { // b333: its source address is gone (auto6)
		return w
	}
	if ctx.Err() == nil {
		// Nothing here closed this link on purpose, yet it ended without a
		// socket error from the edge: smux's keepalive gave up after
		// KeepAliveTimeout with no byte from the edge and closed the session.
		// Which trace that leaves is a race — the next read hits our own closed
		// socket ("closed locally"), or AcceptStream returns ErrClosedPipe before
		// any read error is recorded (watchConn always records its reason BEFORE
		// it closes anything, so an empty reason rules it out). Both mean a
		// stalled path; say so instead of "closed locally".
		w := why()
		if w == "read: "+reasonLocalClosed || (w == "" && errors.Is(downErr, io.ErrClosedPipe)) {
			return "no data from the edge for " + keepaliveTimeoutWords() + " (keepalive timeout — path stalled)"
		}
	}
	return sessionEndReason(why, downErr)
}

// lbDialCarrier dials one reverse link on the path lb picks.
func lbDialCarrier(lb *LB, dial func(LBPath, bool) (*tlscarrier.Carrier, error), scout bool) (dialedLink, error) {
	v, err := lb.dialVia(func(p LBPath) (any, error) {
		c, err := dial(p, scout)
		if err != nil {
			return nil, err
		}
		return c, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*tlscarrier.Carrier), nil
}

// lbDialCarrierBoot is lbDialCarrier on a proven path (b443 ZDU boot spare).
func lbDialCarrierBoot(lb *LB, dial func(LBPath, bool) (*tlscarrier.Carrier, error)) (dialedLink, error) {
	v, err := lb.dialViaPick(func(p LBPath) (any, error) {
		c, err := dial(p, false)
		if err != nil {
			return nil, err
		}
		return c, nil
	}, true)
	if err != nil {
		return nil, err
	}
	return v.(*tlscarrier.Carrier), nil
}

// lbRetirable: the LB rebalance may close this reverse link — no user
// connection rides it (L3 streams do not count, linkMeter.l3s).
func lbRetirable(mtr *linkMeter) bool { return mtr.users.Load() == 0 }
