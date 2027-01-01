package engine

// l559 (HS2_L559_PROBE, the light user's latency measured on purpose).
//
// The l532 line is passive: its full/req tails mix the tunnel with the users'
// own traffic (pre-connected sockets that send late, long-poll and push
// answers, slow targets), so its p90 swings 0.3..13 s while the tunnel is fine.
// l559 adds two things, log only:
//
//  1. An active probe (Iran): every HS2_L559_PROBE_MS (default 2000) one tiny
//     light connection through the real user path (serveUserMConn: pick,
//     open, hedge, the exit's dial) to a responder inside the exit's hs2
//     (127.0.0.1, ephemeral port; port tag l559Port). Its first-byte time is
//     the tunnel's own light-user latency, with no target and no app in it:
//
//     l559 probe 60s n=N ok=K fail=F skip=S p50/p90/p99/max ms | <200 <500 <1s <3s %
//
//  2. The exit's responder (kharej): only a kindMConn first sub tagged
//     l559Port, when the route table has no own entry for that port. The exit
//     announces capExtL559Probe (ext bit 19) and Iran probes only when the
//     exit info carries it, so an older exit (ZDU: the exit goes first) never
//     gets a probe in steady state. No new frame or record: a probe is an
//     ordinary mConn with a 32-byte request and a 16-byte answer.
//
// No DPI trace: the probe rides inside existing links (no new outer flow).
// Cost: 30 conns a minute (~1.4 KB each way per minute), one goroutine each
// for <= l559Timeout; the responder one goroutine per probe.
import (
	"context"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var (
	l559On       = envBoolDefault("HS2_L559_PROBE", true)     // Iran prober
	l559ExitOn   = envBoolDefault("HS2_L559_RESPONDER", true) // exit responder + bit
	l559Every    = time.Duration(envIntDefault("HS2_L559_PROBE_MS", 2000)) * time.Millisecond
	l559Timeout  = 10 * time.Second
	l559LogEvery = 60 * time.Second // the line's interval (var for tests)
	l559Port     = 65535            // the probe's port tag (never a mapped exit port: checked)
	l559ReqBytes = []byte("l559 probe request 0123456789abc")
	l559Answer   = []byte("l559 probe ok   ")
)

// capExtL559Probe: ext bit 19 (owner table: caps_ext.go).
var capExtL559Probe uint32 = 1 << 19

func l559InfoExt() uint32 {
	if l559ExitOn {
		return capExtL559Probe
	}
	return 0
}

// --- exit side ---

var l559Resp struct {
	once sync.Once
	addr string
	n    atomic.Uint64
}

// l559ExitTarget is routeTable().Target(port), except a probe tag without an
// own route entry goes to the in-process responder.
// l559ExitProbe: the exit's target is the responder (the conn is a probe,
// kept out of the user counters).
func l559ExitProbe(port int, target string) bool {
	return port == l559Port && target != "" && target == l559Resp.addr
}

func l559ExitTarget(t RouteTable, port int) (string, bool) {
	if l559ExitOn && port == l559Port {
		if _, own := t.Ports[port]; !own {
			if a := l559Responder(); a != "" {
				return a, true
			}
		}
	}
	return t.Target(port)
}

func l559Responder() string {
	l559Resp.once.Do(func() {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			log.Printf("l559 responder: %v", err)
			return
		}
		l559Resp.addr = ln.Addr().String()
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					time.Sleep(100 * time.Millisecond)
					continue
				}
				go l559Serve(c)
			}
		}()
	})
	return l559Resp.addr
}

// l559Serve answers the first request bytes at once, then drains until EOF.
func l559Serve(c net.Conn) {
	defer c.Close()
	l559Resp.n.Add(1)
	c.SetDeadline(time.Now().Add(2 * l559Timeout))
	b := make([]byte, 64)
	if _, err := c.Read(b); err != nil {
		return
	}
	ans, look := l80Answer(c.RemoteAddr()) // HS2_L80_SLOWPROBE
	stop := look()
	defer stop()
	if _, err := c.Write(ans); err != nil {
		return
	}
	io.Copy(io.Discard, c)
}

// --- Iran side ---

var l559Stat struct {
	h                    l532Hist // µs, first answer byte after the request
	max                  atomic.Uint64
	ok, fail, skip, inFl atomic.Uint64
	nobit                atomic.Uint64 // rounds skipped: no link whose own peer announced capExtL559Probe
	rej                  atomic.Uint64 // picks refused at the last check (a link without the bit; must stay 0)
}

// The probe's placement (rc15p14): a probe conn and every sub of it (join,
// hedge, rescue, stripe, end notice) goes only to a link whose OWN peer info
// carries capExtL559Probe. The pool's answer (exitInfo) is not enough: in a
// ZDU window the pool holds links to the old exit and the new one, and an old
// exit routes the 65535 tag to Default (xray reads 32 bad bytes). The rule
// travels as a mark in the avoid list (like the ZDU pin, zdu_pin.go): avoided()
// skips a link without the bit, and the pick functions' last check (zduPickOK)
// and both open loops refuse one (l559Stat.rej). A round with no such link (in
// the ZDU generation new conns go to) is skipped (l559Stat.nobit).
var (
	l559Active atomic.Bool  // the prober runs (65535 is no user port): edges on l559Port are probes
	l559Live   atomic.Int64 // probe conns alive (the avoid scan runs only then)
)

// l559OnlyMark in an avoid list: place the sub only on a link with the bit.
type l559OnlyMark struct{}

// linkL559 reports whether l's own peer announced the probe responder.
func linkL559(l Link) bool {
	mtr := linkMeterOf(l)
	if mtr == nil {
		return false
	}
	pi := mtr.peerInfo.Load()
	return pi != nil && pi.Ext&capExtL559Probe != 0
}

func l559Marked(avoid []any) bool {
	for _, a := range avoid {
		if _, ok := a.(l559OnlyMark); ok {
			return true
		}
	}
	return false
}

// l559MarkAvoids (avoided()): avoid carries the mark and l has no bit.
func l559MarkAvoids(l Link, avoid []any) bool {
	return l559Live.Load() > 0 && l559Marked(avoid) && !linkL559(l)
}

// l559PickOK is the last check after a pick: false (counted, rel run) for a
// marked pick on a link without the bit.
func l559PickOK(l Link, rel func(), avoid []any) bool {
	if l559Live.Load() == 0 || !l559Marked(avoid) || linkL559(l) {
		return true
	}
	l559Stat.rej.Add(1)
	if rel != nil {
		rel()
	}
	return false
}

// l559Probe reports whether the edge is a probe conn.
func (e *mconnEdge) l559Probe() bool { return e.port == l559Port && l559Active.Load() }

// l559Avoid adds the mark to a probe edge's avoid list (a copy).
func (e *mconnEdge) l559Avoid(avoid []any) []any {
	if !e.l559Probe() || l559Marked(avoid) {
		return avoid
	}
	return append(avoid[:len(avoid):len(avoid)], l559OnlyMark{})
}

// l559HasLink: a live link with the bit, of the ZDU generation new conns go
// to when that is known (a probe's first sub is pinned there).
func (m *LinkManager) l559HasLink() bool {
	cur := zduInst{}
	if zduOn.Load() {
		cur = m.zduCurrent()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	for _, ml := range m.links {
		if linkL559(ml.link) && (!cur.known() || linkZDUInst(ml.link) == cur) {
			return true
		}
	}
	return false
}

// l559Start runs the prober next to the edge's listeners (RunIran).
func l559Start(ctx context.Context, lm *LinkManager, ports []string) {
	if !l559On || l559Every <= 0 {
		return
	}
	for _, p := range ports {
		if n, _ := strconv.Atoi(p); n == l559Port {
			log.Printf("l559 probe: off (port %d is a user port)", l559Port)
			return
		}
	}
	l559Active.Store(true)
	go l559Loop(ctx, func() bool {
		pi := lm.exitInfo.Load()
		if !mconnOn.Load() || !pi.mconn() || pi.Ext&capExtL559Probe == 0 {
			return false
		}
		if !lm.l559HasLink() {
			l559Stat.nobit.Add(1)
			return false
		}
		return true
	}, func(user io.ReadWriteCloser) bool {
		l559Live.Add(1)
		defer l559Live.Add(-1)
		done, _ := serveUserMConn(ctx, user, lm, l559Port)
		return done
	})
}

// l559Loop: ready tells whether the exit reads probes; serve carries one
// probe conn (serveUserMConn; false: nothing could be opened).
func l559Loop(ctx context.Context, ready func() bool, serve func(io.ReadWriteCloser) bool) {
	tk := time.NewTicker(l559Every)
	defer tk.Stop()
	lg := time.NewTicker(l559LogEvery)
	defer lg.Stop()
	var last l532Snap
	var lastC [3]uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-lg.C:
			if s := l559Line(&last, &lastC); s != "" {
				log.Print(s)
			}
			if s := l80Line(); s != "" {
				log.Print(s)
			}
		case <-tk.C:
			if !ready() || l559Stat.inFl.Load() >= 8 {
				l559Stat.skip.Add(1)
				continue
			}
			l559Stat.inFl.Add(1)
			go func() {
				defer l559Stat.inFl.Add(^uint64(0))
				l559Once(serve)
			}()
		}
	}
}

// l559Once sends one probe and records its first-byte time.
func l559Once(serve func(io.ReadWriteCloser) bool) {
	a, pb := net.Pipe()
	b := &p33User{Conn: pb} // p33_seen.go: the probe's carrier comes back in it
	if l80On {
		b.l80 = &l80Rec{}
	}
	defer a.Close()
	go func() {
		if !serve(b) {
			b.Close()
		}
	}()
	a.SetDeadline(time.Now().Add(l559Timeout))
	t0 := time.Now()
	failed := func() {
		l559Stat.fail.Add(1)
		l80Done(b.l80, l532Us(monoNano(time.Now())-monoNano(t0)), nil)
	}
	if b.l80 != nil {
		b.l80.arm()
	}
	if _, err := a.Write(l559ReqBytes); err != nil {
		failed()
		return
	}
	ans := make([]byte, len(l559Answer))
	if _, err := io.ReadFull(a, ans[:1]); err != nil {
		failed()
		return
	}
	us := l532Us(monoNano(time.Now()) - monoNano(t0))
	l559Stat.h.observe(us)
	p33ObsVia(p33TunTCP, b.via.Load(), us)
	for {
		o := l559Stat.max.Load()
		if us <= o || l559Stat.max.CompareAndSwap(o, us) {
			break
		}
	}
	l559Stat.ok.Add(1)
	io.ReadFull(a, ans[1:]) // the rest, then close
	l80Done(b.l80, us, ans)
}

func l559Line(last *l532Snap, lastC *[3]uint64) string {
	s := l559Stat.h.snapshot()
	d := s.Sub(*last)
	*last = s
	mx := l559Stat.max.Swap(0)
	c := [3]uint64{l559Stat.ok.Load(), l559Stat.fail.Load(), l559Stat.skip.Load()}
	ok, fail, skip := c[0]-lastC[0], c[1]-lastC[1], c[2]-lastC[2]
	*lastC = c
	if ok+fail+skip == 0 {
		return ""
	}
	ms := func(q float64) string {
		v, has := d.Quantile(q)
		if !has {
			return "-"
		}
		if mx != 0 && v > mx {
			v = mx
		}
		return fmt.Sprintf("%.1f", float64(v)/1000)
	}
	nb, rj := l559Stat.nobit.Swap(0), l559Stat.rej.Swap(0)
	return fmt.Sprintf("l559 probe %ds n=%d ok=%d fail=%d skip=%d nobit=%d rej=%d p50/p90/p99/max %s/%s/%s/%.1f | <200 %s <500 %s <1s %s <3s %s (ms, %%)",
		int(l559LogEvery/time.Second), ok+fail, ok, fail, skip, nb, rj, ms(.5), ms(.9), ms(.99), float64(mx)/1000,
		l559Share(d, 200e3, fail), l559Share(d, 500e3, fail), l559Share(d, 1e6, fail), l559Share(d, 3e6, fail))
}

// l559Share: the share (%) of conns answered under us µs; extra counts as
// over (failed probes, or nothing).
func l559Share(d l532Snap, us uint64, extra uint64) string {
	n := d.Count() + extra
	if n == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f", 100*float64(d.Below(us))/float64(n))
}

// Below counts the samples under us (whole buckets under it, the bucket
// holding it interpolated).
func (s l532Snap) Below(us uint64) uint64 {
	var acc float64
	for i, c := range s {
		if c == 0 {
			continue
		}
		lo, w := l532Lo(i)
		switch {
		case lo+w <= us:
			acc += float64(c)
		case lo < us:
			acc += float64(c) * float64(us-lo) / float64(w)
		}
	}
	return uint64(acc + 0.5)
}
