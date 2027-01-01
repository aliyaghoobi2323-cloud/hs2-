package main

import (
	"bufio"
	"context"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// Split GRE (tou/split.go) on the side of hs2: which ways the carrier process
// gets, and the two TCP relays among them. Kharej dials those, over two paths
// that take a TCP connection, with a key of their own; Iran's carrier writes
// its sealed datagrams to one of two unix sockets, hs2 sends them over the
// connection, and Kharej's hs2 hands them to its carrier. Both relays stay
// connected, so a route that shuts everything but TCP out costs no dial.
// HS2_GRE_SPLIT=0 on either side: GRE as before.
var splitOn = tou.SplitOn

const relayFrame = 0x75 // of the carrier's framing; payload: whole relay frames

const (
	relaySegs  = 20
	relayLossy = 0.12
)

var (
	relayBeat = 3 * time.Second
	relayIdle = 15 * time.Second
)

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// upTo: Kharej's addresses that take Iran's packets, the lowest of each kind
// among the paths'. gone: paths ("iran>kharej") a reload removed; an address
// with no other path may leave the server any time.
func upTo(ps []engine.TouPair, paths map[string]string, gone []string) []string {
	var as []netip.Addr
	add := func(s string) {
		if a, err := netip.ParseAddr(s); err == nil {
			as = append(as, a)
		}
	}
	live := func(k, i string) bool {
		i, _, _ = strings.Cut(i, "#")
		return !slices.Contains(gone, i+">"+k)
	}
	for _, p := range ps {
		if live(p.K, p.I) {
			add(p.K)
		}
	}
	for k := range paths {
		if k, i, _ := strings.Cut(k, ">"); live(k, i) {
			add(k)
		}
	}
	slices.SortFunc(as, netip.Addr.Compare)
	var out []string
	for _, v6 := range []bool{false, true} {
		if i := slices.IndexFunc(as, func(a netip.Addr) bool { return a.Is6() == v6 }); i >= 0 {
			out = append(out, as[i].String())
		}
	}
	return out
}

// splitWays fills up_via and up_to of a GRE path, for a carrier that knows them.
func (m *touMgr) splitWays(st touState, cfg fileConfig) func(*tou.PathConfig) {
	var iran []netip.Addr
	add := func(s string) {
		if a, err := netip.ParseAddr(s); err == nil && !slices.Contains(iran, a.Unmap()) {
			iran = append(iran, a.Unmap())
		}
	}
	if m.edge {
		if cfg.LB != nil {
			for _, e := range cfg.LB.Iran {
				add(e.IP)
			}
		}
	} else {
		for _, p := range m.lb.Paths() {
			if !p.Gone {
				add(p.Remote)
			}
		}
	}
	slices.SortFunc(iran, netip.Addr.Compare)
	rest := m.rawResting()
	return func(p *tou.PathConfig) {
		own := p.Remote
		if m.edge {
			own = p.Local
		}
		h, _, _ := net.SplitHostPort(own)
		me, err := netip.ParseAddr(h)
		if err != nil || !m.canSplit[b2i(me.Is6())].Load() {
			return
		}
		for _, s := range st.UpTo {
			if a, err := netip.ParseAddr(s); err == nil && a.Is4() != me.Is4() && viaGRE6 {
				p.UpTo = s
			}
		}
		for _, a := range iran {
			if a != me && (a.Is4() == me.Is4() || p.UpTo != "") && len(p.UpVia) < 24 {
				p.UpVia = append(p.UpVia, a.String())
			}
		}
		p.UpVia = append(p.UpVia, "tcp0", "tcp1")
		if !m.edge || !rest[p.Tun] {
			p.UpVia = append(p.UpVia, "rawtcp")
		}
	}
}

// upRelay is one of the two TCP ways.
type upRelay struct {
	mu   sync.Mutex
	car  *tlscarrier.Carrier
	ln   net.Listener // Iran: the carrier process writes here
	run  bool         // Kharej: its loop is there
	stop context.CancelFunc
	to   string // the path's Iran address
}

func (m *touMgr) splitUsed() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return splitOn && m.st.Split && slices.ContainsFunc(m.st.Pairs, func(p engine.TouPair) bool { return p.Proto == "gre" })
}

func (m *touMgr) relaysEnd() {
	for i := range m.relays {
		r := &m.relays[i]
		r.mu.Lock()
		if r.ln != nil {
			r.ln.(*net.UnixListener).SetUnlinkOnClose(false) // the next process has its own there
			r.ln.Close()
			r.ln = nil
		}
		if r.stop != nil {
			r.stop()
			r.stop = nil
		}
		if r.car != nil {
			r.car.Close()
			r.car = nil
		}
		r.mu.Unlock()
	}
}

// ---- Iran

func (m *touMgr) relaysEdge() {
	use := m.splitUsed()
	tlscarrier.AcceptUps.Store(use)
	if !use {
		m.relaysEnd()
		return
	}
	f := m.takeRelay
	engine.LBUpRelay.Store(&f)
	for i := range m.relays {
		r := &m.relays[i]
		r.mu.Lock()
		if r.ln == nil {
			path := tou.RelaySocket(touStatusDir, i)
			os.MkdirAll(touStatusDir, 0o750)
			os.Remove(path)
			if ln, err := net.Listen("unix", path); err == nil {
				os.Chmod(path, 0o600)
				r.ln = ln
				go m.relayServe(r, ln)
			}
		}
		r.mu.Unlock()
	}
}

// relayServe sends what the carrier processes write over the relay's
// connection. Without one the carrier is cut off, so it sees the way is shut.
func (m *touMgr) relayServe(r *upRelay, ln net.Listener) {
	for {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			br := bufio.NewReaderSize(c, 64<<10)
			var buf [2054]byte
			var out []byte
			for {
				out = out[:0]
				for len(out) < 14<<10 {
					_, f, err := tou.ReadRelay(br, buf[:])
					if err != nil {
						return
					}
					if out = append(out, f...); br.Buffered() < 2054 {
						break
					}
				}
				r.mu.Lock()
				car := r.car
				r.mu.Unlock()
				if car == nil || car.WriteRaw(tlscarrier.AppendFrame(nil, relayFrame, out)) != nil {
					return
				}
			}
		}()
	}
}

// takeRelay runs Kharej's relay connection.
func (m *touMgr) takeRelay(car *tlscarrier.Carrier) {
	car.SetReadDeadline(time.Now().Add(relayIdle))
	t, p, err := car.ReadFrame()
	if err != nil || t != relayFrame || len(p) != 1 || int(p[0]) >= len(m.relays) || !m.splitUsed() {
		return
	}
	r := &m.relays[p[0]]
	r.mu.Lock()
	if r.car != nil {
		r.car.Close()
	}
	r.car, r.to = car, peerIP(car)
	r.mu.Unlock()
	done := make(chan struct{})
	defer close(done)
	go m.beat(r, car, done)
	for {
		car.SetReadDeadline(time.Now().Add(relayIdle))
		if _, _, err := car.ReadFrameReuse(); err != nil {
			break
		}
	}
	r.mu.Lock()
	if r.car == car {
		r.car = nil
	}
	r.mu.Unlock()
}

// beat keeps the connection in use and shows each end that the other is there.
// A connection that loses much is ended: Kharej then takes another path.
func (m *touMgr) beat(r *upRelay, car *tlscarrier.Carrier, done chan struct{}) {
	tc := car.TCPConn()
	seg0, bad0 := engine.ConnSegs(tc)
	for {
		select {
		case <-done:
			return
		case <-time.After(relayBeat/2 + rand.N(relayBeat)):
			if car.SendFramePadded(relayFrame, nil, make([]byte, 20+rand.IntN(200))) != nil {
				car.Close()
				return
			}
			if s, b := engine.ConnSegs(tc); s-seg0 >= relaySegs {
				if float64(b-bad0) > relayLossy*float64(s-seg0) {
					m.logf("lb via: up relay over %s: %d of %d segments sent again, another path", r.to, b-bad0, s-seg0)
					car.Close()
					return
				}
				seg0, bad0 = s, b
			}
		}
	}
}

func peerIP(car *tlscarrier.Carrier) string {
	if tc := car.TCPConn(); tc != nil {
		h, _, _ := net.SplitHostPort(tc.LocalAddr().String())
		return h
	}
	return ""
}

// ---- Kharej

func (m *touMgr) relaysExit(ctx context.Context, cfg fileConfig, paths []engine.LBPath) {
	if !m.splitUsed() {
		m.relaysEnd()
		return
	}
	for i := range m.relays {
		r := &m.relays[i]
		r.mu.Lock()
		if !r.run {
			r.run = true
			c, stop := context.WithCancel(ctx)
			r.stop = stop
			go m.relayDial(c, r, i)
		}
		r.mu.Unlock()
	}
}

func (m *touMgr) relayDial(ctx context.Context, r *upRelay, slot int) {
	defer func() { r.mu.Lock(); r.run = false; r.mu.Unlock() }()
	select { // Iran takes them once it has our word, an exchange later
	case <-ctx.Done():
		return
	case <-time.After(5 * time.Second):
	}
	n := slot
	rest := relayRest{}
	for fails := 0; ctx.Err() == nil; {
		o := &m.relays[1-slot]
		o.mu.Lock()
		other := o.to
		o.mu.Unlock()
		ps := slices.DeleteFunc(m.lb.Paths(), func(p engine.LBPath) bool { return p.Gone })
		if k := slices.DeleteFunc(slices.Clone(ps), func(p engine.LBPath) bool { return p.Remote == other }); len(k) > 0 {
			ps = k
		}
		ps = rest.pick(ps, m.lb.Paths(), time.Now())
		if len(ps) > 0 {
			p := ps[n%len(ps)]
			r.mu.Lock()
			r.to = p.Remote
			r.mu.Unlock()
			start := time.Now()
			car, err := tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: p.Addr, SNI: lbSNIFor(lbCur(m.fc), p.Remote), BindIP: p.Local,
				Key: tlscarrier.UpKey(m.key), Connect: 3 * time.Second, Profile: pathFront(m.fc, p.Front), PeerTargetNames: lbPeerTargetNames})
			if err == nil {
				m.relayTake(ctx, r, car, byte(slot))
			}
			m.logf("lb via: up relay %d over %s > %s ended after %v (%v)", slot, p.Local, p.Remote, time.Since(start).Round(time.Second), err)
			rest.ended(p.Name(), start, time.Now())
			if time.Since(start) > time.Minute {
				fails = 0
			} else {
				fails++
			}
			n++ // another path next time
		}
		select {
		case <-ctx.Done():
		case <-time.After(min(10*time.Second, time.Duration(200+300*fails)*time.Millisecond)):
		}
	}
}

// relayTake hands what comes over car to this host's carrier process.
func (m *touMgr) relayTake(ctx context.Context, r *upRelay, car *tlscarrier.Carrier, slot byte) {
	defer car.Close()
	r.mu.Lock()
	r.car = car
	r.mu.Unlock()
	if ctx.Err() != nil || car.SendFrame(relayFrame, []byte{slot}) != nil {
		return
	}
	done := make(chan struct{})
	defer close(done)
	go m.beat(r, car, done)
	type in struct {
		c    net.Conn
		w    *bufio.Writer
		rest time.Time
	}
	to := map[uint32]*in{}
	defer func() {
		for _, x := range to {
			if x.c != nil {
				x.c.Close()
			}
		}
	}()
	var buf [2054]byte
	for {
		car.SetReadDeadline(time.Now().Add(relayIdle))
		t, p, err := car.ReadFrameReuse()
		if err != nil || t != relayFrame {
			return
		}
		rd := strings.NewReader(string(p))
		var used []*in
		for rd.Len() > 0 {
			id, f, err := tou.ReadRelay(rd, buf[:])
			if err != nil {
				return
			}
			x := to[id]
			if x == nil {
				if len(to) > 256 {
					return
				}
				x = &in{}
				to[id] = x
			}
			if x.c == nil {
				if time.Now().Before(x.rest) {
					continue
				}
				if x.c, err = net.DialTimeout("unix", tou.RelayInSocket(touStatusDir, id), 100*time.Millisecond); err != nil {
					x.c, x.rest = nil, time.Now().Add(300*time.Millisecond)
					continue
				}
				x.w = bufio.NewWriterSize(x.c, 16<<10)
			}
			if !slices.Contains(used, x) {
				used = append(used, x)
				x.c.SetWriteDeadline(time.Now().Add(150 * time.Millisecond))
			}
			if _, err := x.w.Write(f); err != nil {
				x.c.Close()
				x.c, x.rest = nil, time.Now().Add(100*time.Millisecond)
			}
		}
		for _, x := range used {
			if x.c != nil && x.w.Flush() != nil {
				x.c.Close()
				x.c, x.rest = nil, time.Now().Add(100*time.Millisecond)
			}
		}
	}
}

// upWord names a way for people.
func upWord(v string) string {
	if strings.HasPrefix(v, "tcp") {
		return tr("TCP (encrypted relay)", "TCP (رلهٔ رمزشده)")
	}
	return v
}
