package tou

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/mmsg"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tun"
	"golang.org/x/sys/unix"
)

const (
	sockBuf    = 8 << 20
	reportGap  = time.Second // of the status file
	helloAfter = 1500 * time.Millisecond
)

// group runs a changing set of paths. Paths on one local ip:port share a socket.
type group struct {
	ctx    context.Context
	shared []byte
	dir    string
	logf   func(string, ...any)
	run    map[string]*running // by TUN name
	socks  map[netip.AddrPort]*usock
	failed chan *running
	mem    *qmem
	ups    *upSocks
	rx     map[netip.Addr]*sync.Mutex // ports_linux.go
	known  map[netip.Addr]map[netip.AddrPort]*runner
}

type running struct {
	*runner
	conf PathConfig
	stop context.CancelFunc
	err  error
}

func newGroup(ctx context.Context, shared []byte, dir string, logf func(string, ...any)) (*group, error) {
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return nil, err
	}
	return &group{ctx: ctx, shared: shared, dir: dir, logf: logf, run: map[string]*running{}, socks: map[netip.AddrPort]*usock{}, failed: make(chan *running, 16), mem: newQmem(), ups: &upSocks{dir: dir, m: map[From]upWay{}, retry: map[From]time.Time{}}, rx: map[netip.Addr]*sync.Mutex{}}, nil
}

func (g *group) start(p PathConfig) error {
	ctx, cancel := context.WithCancel(g.ctx)
	r, err := g.startPath(ctx, &p)
	if err != nil {
		cancel()
		return fmt.Errorf("path %s: %w", p.Name, err)
	}
	x := &running{runner: r, conf: p, stop: cancel}
	g.run[p.Tun] = x
	go func() {
		if x.err = r.wait(ctx); x.err != nil {
			g.failed <- x
		}
	}()
	return nil
}

// end stops one path and removes its interface and status file.
func (g *group) end(x *running) {
	x.stop()
	<-x.done
	x.sock.drop(x.runner)
	g.closePorts(x.runner)
	x.closeSplit()
	if len(*x.sock.rs.Load()) == 0 {
		delete(g.socks, x.p.local)
	}
	delete(g.run, x.conf.Tun)
	exec.Command("ip", "link", "del", x.conf.Tun).Run() // ends its blocked reader too
	x.dev.Close()
	os.Remove(filepath.Join(g.dir, x.conf.Name+".json"))
}

// Run serves every path of c until ctx ends or one cannot start.
func Run(ctx context.Context, c *Config, shared []byte, logf func(string, ...any)) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	g, err := newGroup(ctx, shared, c.StatusDir, logf)
	if err != nil {
		return err
	}
	for _, p := range c.Paths {
		if err = g.start(p); err != nil {
			break
		}
	}
	if err == nil {
		select {
		case <-ctx.Done():
		case x := <-g.failed:
			err = fmt.Errorf("path %s: %w", x.conf.Name, x.err)
		}
	}
	cancel()
	for _, x := range g.run {
		<-x.done
	}
	return err
}

// Watch serves the paths of file and follows its changes: hs2 writes it (the
// load balancer's paths set to udp or auto). An unchanged path is not touched;
// a missing file means no paths, a broken one keeps what runs.
func Watch(ctx context.Context, file string, logf func(string, ...any)) error {
	var g *group
	var cur *Config
	var last, lastErr string
	var key []byte
	retry := map[string]time.Time{}
	say := func(err error) {
		if err != nil && err.Error() != lastErr {
			lastErr = err.Error()
			logf("tou: %v", err)
		}
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	var want []PathConfig
	for {
		b, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			b, err = nil, nil
		}
		if err != nil {
			say(err)
		} else if string(b) != last || g == nil || cur.newKey(file, key) {
			c, k, err := &Config{StatusDir: defStatusDir}, key, error(nil)
			if len(b) > 0 {
				c, k, err = LoadConfig(file)
			}
			if err != nil {
				say(err)
			} else {
				last, lastErr = string(b), ""
				if g == nil || g.dir != c.StatusDir || len(k) > 0 && !bytes.Equal(k, g.shared) {
					if g != nil {
						if len(g.run) > 0 {
							logf("tou: the shared key or the status directory changed: every path starts again")
						}
						for _, x := range g.run {
							g.end(x)
						}
					}
					if g, err = newGroup(ctx, k, c.StatusDir, logf); err != nil {
						return err
					}
				}
				cur, key, want = c, k, c.Paths
				keep := map[string]bool{}
				for _, p := range want {
					x := g.run[p.Tun]
					if x == nil {
						continue
					}
					if c := x.conf; !reflect.DeepEqual(c, p) && p.Proto == protoGRE { // other addresses to send from change nothing else
						c.UpVia, c.upVia, c.UpTo, c.upTo = p.UpVia, p.upVia, p.UpTo, p.upTo
						if reflect.DeepEqual(c, p) {
							if err := x.setSplit(p.upVia, p.upTo); err != nil {
								logf("tou %s: up_via: %v", p.Name, err)
							} else {
								logf("tou %s: up_via: %d other addresses", p.Name, len(p.upVia))
							}
							x.conf = c
						}
					}
					if c := x.conf; !reflect.DeepEqual(c, p) && g.samePath(x, p) {
						x.conf = p
					}
					if reflect.DeepEqual(x.conf, p) {
						keep[p.Tun] = true
					}
				}
				for _, x := range g.run {
					if !keep[x.conf.Tun] {
						logf("tou %s: ended (not in the config, or changed)", x.conf.Name)
						g.end(x)
					}
				}
				clear(retry)
				if os.Getenv("GOMAXPROCS") == "" { // see touCmd
					runtime.GOMAXPROCS(min(runtime.NumCPU(), len(want)+1))
				}
			}
		}
		if g != nil {
			g.openPorts(time.Now())
			for _, p := range want {
				if g.run[p.Tun] != nil || time.Now().Before(retry[p.Tun]) {
					continue
				}
				if err := g.start(p); err != nil {
					say(err)
					retry[p.Tun] = time.Now().Add(5 * time.Second)
				}
			}
			select {
			case x := <-g.failed:
				say(fmt.Errorf("path %s: %w (started again)", x.conf.Name, x.err))
				if g.run[x.conf.Tun] == x {
					g.end(x)
				}
				retry[x.conf.Tun] = time.Now().Add(2 * time.Second)
				continue
			default:
			}
		}
		select {
		case <-ctx.Done():
			if g != nil {
				for _, x := range g.run {
					<-x.done
				}
			}
			return nil
		case <-t.C:
		}
	}
}

// usock is one outer socket and the paths on it.
type usock struct {
	u     net.Conn     // *net.UDPConn or *greConn
	udp   *net.UDPConn // u, nil: gre
	rx    *sync.Mutex  // one receiver at a time over all ports of an address
	gre   bool
	v4    bool
	rc    syscall.RawConn
	mu    sync.Mutex // changes of rs
	rs    atomic.Pointer[[]*runner]
	known map[netip.AddrPort]*runner // under rx, one for all ports of an address; without rx: receive goroutine only
	logf  func(string, ...any)
	gso   atomic.Bool // merge equal datagrams (HS2_TOU_GSO, on unless 0)
}

func (g *group) sock(p *PathConfig) (*usock, error) {
	if s := g.socks[p.local]; s != nil && p.local.Port() != 0 {
		return s, nil
	}
	var u interface {
		net.Conn
		syscall.Conn
	}
	var err error
	if p.Proto == protoGRE {
		u, err = listenGRE(p.local.Addr(), p.remote.Addr())
	} else {
		u, err = net.ListenUDP(map[bool]string{true: "udp4", false: "udp6"}[p.remote.Addr().Is4()], net.UDPAddrFromAddrPort(p.local))
	}
	if err != nil {
		return nil, err
	}
	rc, err := u.SyscallConn()
	if err == nil {
		err = setSock(rc, p.remote.Addr().Is4())
	}
	if err != nil {
		u.Close()
		return nil, err
	}
	s := &usock{u: u, gre: p.Proto == protoGRE, v4: p.remote.Addr().Is4(), rc: rc, known: map[netip.AddrPort]*runner{}, logf: g.logf}
	s.udp, _ = s.u.(*net.UDPConn)
	if s.udp != nil && p.local.Port() != 0 {
		s.rx, s.known = g.rxOf(p.local.Addr()), g.knownOf(p.local.Addr())
	}
	s.rs.Store(&[]*runner{})
	s.gso.Store(!s.gre && os.Getenv("HS2_TOU_GSO") != "0" && mmsg.HasUDPSegment(rc))
	if p.local.Port() != 0 {
		g.socks[p.local] = s
	}
	go s.recvLoop()
	return s, nil
}

func (s *usock) add(r *runner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := append(slices.Clone(*s.rs.Load()), r)
	s.rs.Store(&n)
}

// drop removes r; the last one closes the socket.
func (s *usock) drop(r *runner) {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := slices.DeleteFunc(slices.Clone(*s.rs.Load()), func(x *runner) bool { return x == r })
	s.rs.Store(&n)
	if len(n) == 0 {
		s.u.Close()
	}
}

// route finds the path of a datagram. Several paths may have the same remote
// address: the port tells them apart once one path has proven it with a small
// packet (its keys open it), so a bigger one from an unknown port waits. Only
// a packet a live session accepted proves it: a recorded one can come from any
// port. Paths may swap ports, so a small packet the known one cannot open is
// tried on the others. What one port of a local address learned holds for its
// other ports (ports_linux.go): a path sends to all of them from one port.
func (s *usock) route(b []byte, src netip.AddrPort, now time.Time, probe *[helloMax]byte) (r *runner, inner, reply []byte) {
	rs := *s.rs.Load()
	if len(rs) == 1 {
		inner, reply = rs[0].handle(b, src, now)
		return rs[0], inner, reply
	}
	was := s.known[src]
	if was != nil && slices.Contains(rs, was) {
		n := was.valid
		c := b
		if len(b) <= helloMax { // a failed open wipes it
			c = probe[:copy(probe[:], b)]
		}
		if inner, reply = was.handle(c, src, now); was.valid != n || len(b) > helloMax {
			return was, inner, reply
		}
	}
	if len(b) > helloMax {
		// where the address has one path only there is no doubt whose it is
		var one *runner
		for _, r := range rs {
			if r.p.remote.Addr() == src.Addr().Unmap().WithZone("") {
				if one != nil {
					return nil, nil, nil
				}
				one = r
			}
		}
		if one == nil {
			return nil, nil, nil
		}
		good := one.good
		if inner, reply = one.handle(b, src, now); one.good != good {
			s.learn(src, one)
		}
		return one, inner, reply
	}
	for _, r := range rs {
		if r == was || r.p.remote.Addr() != src.Addr().Unmap().WithZone("") {
			continue
		}
		n, good := r.valid, r.good
		c := probe[:copy(probe[:], b)]
		if inner, reply = r.handle(c, src, now); r.valid != n {
			if r.good != good {
				s.learn(src, r)
			}
			return r, inner, reply
		}
	}
	return nil, nil, nil
}

func (s *usock) learn(src netip.AddrPort, r *runner) {
	if len(s.known) > 1024 {
		clear(s.known)
	}
	s.known[src] = r
}

type runner struct {
	*link
	dev   *tun.Device
	sock  *usock
	u     *net.UDPConn // nil: gre
	gre   *greConn     // nil: UDP
	wrap  [][]byte     // gre: room of the send loop
	rc    syscall.RawConn
	ups   *upSocks
	up    atomic.Pointer[upWay] // the way in use, nil: the pair's own (split.go)
	raw   atomic.Pointer[rawWay]
	to2   atomic.Pointer[netip.Addr] // up_to
	rxMu  sync.Mutex                 // one receiver at a time: the pair's own socket, rx2, the relay
	rx2   *usock                     // up_to's socket (the side that takes)
	rx2To netip.Addr
	relay io.Closer // takes what hs2 received over TCP
	// ports_linux.go
	extra     map[uint16]*usock // the other ports' sockets (watch goroutine only)
	wantPorts []uint16
	portRetry time.Time
	out       atomic.Pointer[usock] // the one to send from, nil: sock
	seen      uint64                // link.fresh at the last look (under usock.rx)

	q    *fairQ
	dir  string
	logf func(string, ...any)
	fail chan error
	done chan struct{} // the last status is written
}

func (g *group) startPath(ctx context.Context, p *PathConfig) (*runner, error) {
	dir, logf := g.dir, g.logf
	l, err := newLink(p, g.shared)
	if err != nil {
		return nil, err
	}
	sock, err := g.sock(p)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*runner, error) {
		if len(*sock.rs.Load()) == 0 {
			sock.u.Close()
			delete(g.socks, p.local)
		}
		return nil, err
	}
	dev, err := tun.OpenWith(p.Tun, p.inLoc.String()+"/32", p.inPeer.String(), p.innerMTU, tun.Options{Offload: true})
	if err != nil {
		return fail(err)
	}
	// no IPv6 on it: router solicitations and the like would only be refused
	os.WriteFile("/proc/sys/net/ipv6/conf/"+p.Tun+"/disable_ipv6", []byte("1"), 0)
	// No cap: what one path can seal (~1.3 Gbit/s) is the bottleneck, and BBR
	// keeps up to a round trip queued there. 2 MB dropped 8-9% of it; pausing
	// the TUN reader instead drops none but every flow then waits in the
	// kernel's one ring (light p99 42 -> 100 ms). Here light flows go first.
	limit := 16 << 20
	if p.RateMbit > 0 {
		limit = max(64<<10, p.RateMbit*125*p.QueueMs)
	}
	r := &runner{link: l, dev: dev, sock: sock, rc: sock.rc, q: newFairQ(limit), dir: dir, logf: logf, fail: make(chan error, 4), done: make(chan struct{})}
	r.u, _ = sock.u.(*net.UDPConn)
	r.gre, _ = sock.u.(*greConn)
	r.q.mem, r.ups = g.mem, g.ups
	l.again = func(ps []*pkt) { r.q.push(ps...) }
	l.later = func(b []byte, in time.Duration) {
		up := r.up.Load() // the copy of a ping says something of the way of the ping
		time.AfterFunc(in, func() {
			if ctx.Err() == nil {
				l.c.FecBytes.Add(uint64(len(b) + p.outerIPUDPSize))
				r.sendBy(up, b, r.dst.Load())
			}
		})
	}
	if len(p.upVia) > 0 {
		if err := r.setSplit(p.upVia, p.upTo); err != nil {
			logf("tou %s: up_via: %v", p.Name, err)
		}
	}
	logf("tou %s: %s > %s, inner %s > %s on %s, mtu %d (outer %d), cap %d Mbit/s (0: none), queue %d KB, offload %v, udp gso %v",
		p.Name, p.local, p.remote, p.inLoc, p.inPeer, p.Tun, p.innerMTU, p.OuterMTU, p.RateMbit, limit>>10, dev.Offloaded(), sock.gso.Load())
	if r.gre != nil {
		logf("tou %s: over GRE (IP protocol 47), no ports", p.Name)
	}
	g.setPorts(r, p.AltPorts, true)
	sock.add(r)
	g.openPorts(time.Now(), r)
	go r.readTun()
	go r.sendLoop(ctx)
	go func() { defer close(r.done); r.pingLoop(ctx) }()
	return r, nil
}

// setSock: never fragment (and ignore path-MTU ICMP, which anyone can forge:
// the full-size pings tell what really passes), and large buffers.
func setSock(rc syscall.RawConn, v4 bool) error {
	var err error
	cerr := rc.Control(func(fd uintptr) {
		s := int(fd)
		if v4 {
			err = unix.SetsockoptInt(s, unix.IPPROTO_IP, unix.IP_MTU_DISCOVER, unix.IP_PMTUDISC_PROBE)
		} else {
			err = unix.SetsockoptInt(s, unix.IPPROTO_IPV6, unix.IPV6_MTU_DISCOVER, unix.IPV6_PMTUDISC_PROBE)
		}
		for _, o := range [2][2]int{{unix.SO_RCVBUFFORCE, unix.SO_RCVBUF}, {unix.SO_SNDBUFFORCE, unix.SO_SNDBUF}} {
			if unix.SetsockoptInt(s, unix.SOL_SOCKET, o[0], sockBuf) != nil {
				unix.SetsockoptInt(s, unix.SOL_SOCKET, o[1], sockBuf)
			}
		}
	})
	return errors.Join(cerr, err)
}

func (r *runner) wait(ctx context.Context) error {
	var err error
	select {
	case <-ctx.Done():
		<-r.done
	case err = <-r.fail:
	}
	// The TUN goes with the process or in end: closing it here would wait for
	// its blocked reader.
	return err
}

// readTun moves packets from the kernel to the queue; the segments of one
// kernel read together.
func (r *runner) readTun() {
	burst := os.Getenv("HS2_TOU_BURST") != "0"
	in := make([]*pkt, 0, batchN)
	for {
		if len(in) > 0 && (!burst || len(in) == batchN || !r.dev.Buffered()) {
			r.q.push(in...)
			in = in[:0]
		}
		p := pktPool.Get().(*pkt)
		n, err := r.dev.Read(p.buf[nonceLen+hdrLen:][:r.p.innerMTU])
		if err != nil {
			r.fail <- fmt.Errorf("tun read: %w", err)
			return
		}
		p.n = n
		switch {
		case !innerOK(p.inner(), r.p.inLoc, r.p.inPeer, r.p.Ports, !r.p.Serve):
			r.c.TxRefuse.Add(1)
		case r.cur.Load() == nil:
			r.c.TxNoPeer.Add(1)
		default:
			in = append(in, p)
			continue
		}
		pktPool.Put(p)
	}
}

func (r *runner) sendLoop(ctx context.Context) {
	own, raw, pace, room := newPacer(r.p.RateMbit), newPacer(rawCap), (*pacer)(nil), r.q.maxBytes
	pace = own
	var nap napper
	b := mmsg.NewBatch(batchN)
	out := make([]*pkt, 0, batchN)
	bufs := make([][]byte, 0, batchN)
	nonces := make([]byte, 4*batchN*nonceLen) // random bytes, each used once
	used := len(nonces)
	var to netip.AddrPort
	var sa *mmsg.Sockaddr
	fec := fecTx{l: r.link}
	fecOn := false
	var fecTimer *time.Timer
	for {
		var till <-chan time.Time
		if fecOn {
			if at := fec.next(); !at.IsZero() {
				if d := max(0, time.Until(at)); fecTimer == nil {
					fecTimer = time.NewTimer(d)
				} else {
					fecTimer.Reset(d)
				}
				till = fecTimer.C
			}
		}
		out = r.q.popUntil(out[:0], batchN, pace.batchBytes(), ctx.Done(), till)
		if out == nil {
			r.q.close()
			return
		}
		now := time.Now()
		if fecOn = fec.turn(now); fecOn || len(out) == 0 {
			fec.due(now)
		}
		if p := own; r.p.RateMbit == 0 || r.p.RateMbit > rawCap { // the raw way has its cap
			if r.byRaw() {
				p = raw
			}
			if p != pace {
				if pace = p; p == raw {
					r.q.bound(min(room, max(64<<10, rawCap*125*rawQueueMs)))
				} else {
					r.q.bound(room)
				}
			}
		}
		e, dst := r.cur.Load(), r.dst.Load()
		if sa == nil || *dst != to {
			to, sa = *dst, mmsg.SockaddrOf(*dst)
		}
		if used+len(out)*nonceLen > len(nonces) {
			crand.Read(nonces)
			used = 0
		}
		bufs = bufs[:0]
		total := 0
		rev := r.rev.on.Load()
		for _, p := range out {
			if rev {
				r.rev.note(p.inner(), now)
			}
			ctr := r.ctr.Add(1)
			if fecOn {
				fec.note(p.inner(), ctr, now)
			}
			d := r.sealAs(p, e, nonces[used:][:nonceLen], r.ms(now), ctr)
			used += nonceLen
			bufs = append(bufs, d)
			total += len(d) + r.p.outerIPUDPSize
		}
		sent, bytes := r.send(b, bufs, sa)
		if fecOn && len(fec.out) > 0 {
			for _, d := range fec.out {
				total += len(d) + r.p.outerIPUDPSize
			}
			for x := fec.out; len(x) > 0; x = x[min(batchN, len(x)):] {
				_, n := r.send(b, x[:min(batchN, len(x))], sa)
				bytes += n
				r.c.FecBytes.Add(uint64(n))
			}
			fec.sent()
		}
		r.c.TxCalls.Add(1)
		r.c.TxPkts.Add(uint64(sent))
		r.c.TxBytes.Add(uint64(bytes))
		for _, p := range out {
			pktPool.Put(p)
		}
		w := pace.after(now, total)
		if r.p.RateMbit == 0 && pace == own { // with a cap its own pauses gather enough, and a rest while behind would lose rate
			nap.rest(nap.after(now, len(out)))
		} else if w > 0 {
			time.Sleep(w)
		}
	}
}

// send hands datagrams to the kernel; one it refuses is dropped, not the rest.
// With GSO, a merged run the kernel refuses is sent again one by one.
func (r *runner) send(b *mmsg.Batch, bufs [][]byte, sa *mmsg.Sockaddr) (sent, bytes int) {
	s := r.outSock()
	for len(bufs) > 1 && s.gso.Load() {
		n, failed, err := b.SendGSO(s.rc, bufs, sa)
		for _, x := range bufs[:n] {
			bytes += len(x) + r.p.outerIPUDPSize
		}
		sent += n
		bufs = bufs[n:]
		r.c.TxMerged.Add(uint64(b.Merged()))
		if err == nil {
			continue
		}
		if errors.Is(err, net.ErrClosed) || failed == 0 {
			return
		}
		k, m := r.sendEach(b, bufs[:failed], sa)
		sent, bytes, bufs = sent+k, bytes+m, bufs[failed:]
		if failed > 1 && k == failed && (errors.Is(err, unix.EIO) || errors.Is(err, unix.EINVAL)) && s.gso.Swap(false) {
			r.logf("tou %s: the kernel does not take merged datagrams (%v): udp gso off", r.p.Name, err)
		}
	}
	n, m := r.sendEach(b, bufs, sa)
	return sent + n, bytes + m
}

func (r *runner) sendEach(b *mmsg.Batch, bufs [][]byte, sa *mmsg.Sockaddr) (sent, bytes int) {
	out := bufs
	if r.gre != nil {
		r.wrap = greWrap(r.wrap, bufs)
		out = r.wrap[:len(bufs)]
	}
	for len(bufs) > 0 {
		var n int
		var err error
		if u := r.up.Load(); u != nil {
			n, err = (*u).send(r, b, bufs)
		} else {
			n, err = b.SendTo(r.outSock().rc, out, sa)
		}
		for _, x := range bufs[:n] {
			bytes += len(x) + r.p.outerIPUDPSize
		}
		sent += n
		bufs, out = bufs[n:], out[n:]
		if err != nil {
			if errors.Is(err, net.ErrClosed) || len(bufs) == 0 {
				return
			}
			r.c.TxErr.Add(1)
			bufs, out = bufs[1:], out[1:]
		}
	}
	return
}

// napExact sleeps d and the kernel's timer slack (about 50 us), in the thread.
func napExact(d time.Duration) {
	t := unix.NsecToTimespec(int64(d))
	unix.Nanosleep(&t, nil)
}

func (r *runner) sendOne(b []byte, dst *netip.AddrPort) { r.sendBy(r.up.Load(), b, dst) }

// sendBy: u is the way, nil the pair's own.
func (r *runner) sendBy(u *upWay, b []byte, dst *netip.AddrPort) {
	if b == nil || dst == nil {
		return
	}
	var err error
	if u != nil {
		_, err = (*u).send(r, nil, [][]byte{b})
	} else if r.gre != nil {
		err = r.gre.send(b)
	} else {
		_, err = r.outSock().udp.WriteToUDPAddrPort(b, *dst)
	}
	if err != nil {
		r.c.TxErr.Add(1)
		return
	}
	r.c.TxBytes.Add(uint64(len(b) + r.p.outerIPUDPSize))
}

func (s *usock) recvLoop() {
	b := mmsg.NewBatch(batchN)
	bufs := make([][]byte, batchN)
	for i := range bufs {
		bufs[i] = make([]byte, 2048)
	}
	sizes, from := make([]int, batchN), make([]mmsg.Sockaddr, batchN)
	in := make([][]byte, 0, batchN)
	var small [helloMax]byte
	var nap napper
	flush := func(r *runner) {
		if len(in) == 0 {
			return
		}
		k, err := r.deliver(in)
		r.c.RxPkts.Add(uint64(k))
		if err != nil {
			r.c.TunErr.Add(uint64(len(in) - k))
		}
		in = in[:0]
	}
	for {
		n, err := b.RecvFrom(s.rc, bufs, sizes, from)
		if err != nil {
			if errors.Is(err, net.ErrClosed) {
				return
			}
			s.logf("tou: receive on %s: %v", s.u.LocalAddr(), err)
			time.Sleep(100 * time.Millisecond)
			continue
		}
		if rs := *s.rs.Load(); len(rs) > 0 {
			rs[0].c.RxCalls.Add(1)
		}
		now := time.Now()
		var cur *runner
		lock := s.rx
		if lock != nil {
			lock.Lock()
		}
		if rs := *s.rs.Load(); s.gre && len(rs) > 0 {
			lock = &rs[0].rxMu
			lock.Lock()
		}
		for i := 0; i < n; i++ {
			src := from[i].AddrPort()
			d := bufs[i][:sizes[i]]
			if s.gre {
				if d = greStrip(d, s.v4); d == nil {
					continue
				}
			}
			r, inner, reply := s.route(d, src, now, &small)
			if s.rx != nil && r != nil {
				r.follow(s)
			}
			if inner != nil {
				if r != cur {
					if cur != nil {
						flush(cur)
					}
					cur = r
				}
				// a small packet was opened in the shared scratch buffer
				if len(inner) <= helloMax {
					inner = bufs[i][:copy(bufs[i], inner)]
				}
				in = append(in, inner)
			} else if reply != nil && s.rx != nil {
				r.answerFrom(s, reply, &src)
			} else if reply != nil {
				r.answer(reply, &src, now)
			}
			if r != nil && len(r.rep.out) > 0 {
				if r != cur {
					if cur != nil {
						flush(cur)
					}
					cur = r
				}
				in = r.takeFixed(in)
			}
		}
		if cur != nil {
			flush(cur)
		}
		if lock != nil {
			lock.Unlock()
		}
		nap.rest(nap.after(now, n))
	}
}

// deliver hands inner packets to the TUN.
func (r *runner) deliver(in [][]byte) (int, error) {
	if r.rev.watch.Load() {
		r.h.mu.Lock()
		rtt := r.h.rtt
		r.h.mu.Unlock()
		r.rev.echo(in, time.Now(), rtt)
	}
	return r.dev.WriteBatch(in)
}

// pingLoop sends hellos while the peer is silent (the initiating side, or the
// one that gave the session up) and pings while there is a session, both at
// uneven times (pingGap), and writes the status file.
func (r *runner) pingLoop(ctx context.Context) {
	fast := time.NewTimer(fastGap())
	defer fast.Stop()
	state, since := "", time.Now()
	reports, lastSkew := 0, time.Time{}
	report := func(now time.Time, stopped bool) {
		s := r.status(now)
		if stopped {
			s.State, s.Usable = "stopped", false
		}
		if s.State != state {
			r.logf("tou %s: %s (peer %s, rtt %.1f ms, sessions %d)", r.p.Name, s.State, s.Remote, s.RTTMs, s.Counters["sessions"])
			state, since = s.State, now
		}
		if s.ClockOff != 0 && (lastSkew.IsZero() || now.Sub(lastSkew) > 10*time.Minute) {
			lastSkew = now
			r.logf("tou %s: the peer's clock differs by %d s (over %v): its hellos are refused, set the time on both servers", r.p.Name, s.ClockOff, r.p.maxSkew)
		}
		s.SinceMs = since.UnixMilli()
		s.UDPPort = r.portNow()
		r.q.mu.Lock()
		s.Counters["drop"], s.Counters["queued_bytes"] = r.q.drops, uint64(r.q.bytes)
		s.Counters["drop_mem"], s.Counters["queued"] = r.q.memDrops, uint64(r.q.n)
		r.q.mu.Unlock()
		if r.q.mem != nil {
			s.Counters["queued_all"] = uint64(max(0, r.q.mem.held.Load()))
		}
		o := r.dev.OffloadStats()
		s.Counters["tun_reads"], s.Counters["tun_writes"] = o.Reads, o.Writes
		if err := writeStatus(r.dir, s); err != nil && reports%60 == 0 {
			r.logf("tou %s: status file: %v", r.p.Name, err)
		}
		reports++
	}
	var next, nextFull, nextReport, fullSent, nextLook time.Time // at once
	var renewed uint64
	tries, backedOff := 0, false
	for now := time.Now(); ; {
		silent := r.h.silent(now, r.start)
		if silent < pingMax && backedOff { // the peer is back
			next, backedOff = now, false
		}
		if n := r.c.Renewed.Load(); n != renewed {
			next, renewed = now, n
		}
		due := r.lookRevive(now)
		if !now.Before(next) {
			e := r.cur.Load()
			if renew := r.renew.Load(); renew || r.p.Initiate && (e == nil || silent > helloAfter) {
				h := func() []byte {
					switch {
					case e == nil:
						return r.hello(0, now)
					case renew:
						return r.hello(e.peer, now)
					}
					return r.helloIn(e, now)
				}
				if w := r.ways.Load(); w != nil { // which one is open now?
					for i := range w.count() {
						r.sendWay(h(), i, now)
					}
				} else {
					r.sendOne(h(), r.dst.Load())
					if w := r.ports.Load(); w != nil && silent > 3*helloAfter {
						if n := w.helloTo(); n != 0 { // the port in use may be shut
							a := netip.AddrPortFrom(r.p.remote.Addr(), n)
							r.sendOne(h(), &a)
						}
					}
				}
			}
			if e != nil {
				if tries > 0 && r.h.fullAfter(fullSent) { // answered
					tries, nextFull = 0, now.Add(fullGap(0))
				}
				full := !now.Before(nextFull)
				if full {
					tries++
					nextFull, fullSent = now.Add(fullGap(tries)), now
				}
				r.sendOne(r.pingSized(full, r.pingPad(), now), r.dst.Load())
			}
			next, backedOff = now.Add(pingGap(silent)), silent > quietAfter
		} else if hurry, _ := r.hurry(now); hurry { // see FastDown
			r.sendOne(r.ping(false, now), r.dst.Load())
		} else if due || !now.Before(nextLook) && r.fec.look(now) {
			r.sendOne(r.ping(false, now), r.dst.Load())
			nextLook = now.Add(between(fecLookLo, fecLookHi))
		}
		if r.tendWays(now) {
			tries, nextFull = 0, now // does it take full-size packets?
			next = now
		}
		if r.tendPorts(now) {
			tries, nextFull = 0, now
			next = now
		}
		r.sendOne(r.probeMove(now))
		r.sendOne(r.rekey(now), r.dst.Load())
		_, down := r.hurry(now)
		if !now.Before(nextReport) || down && state == "up" || state == "down" && r.h.pongAfter(since) {
			report(now, false)
			nextReport = now.Add(reportGap)
		}
		select {
		case <-ctx.Done():
			report(time.Now(), true)
			return
		case now = <-fast.C:
			now = time.Now()
			fast.Reset(fastGap())
		}
	}
}
