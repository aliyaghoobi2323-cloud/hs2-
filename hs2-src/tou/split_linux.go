package tou

import (
	"encoding/binary"
	"errors"
	"net"
	"net/netip"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/mmsg"
	"golang.org/x/sys/unix"
)

// splitFilter is greFilter that also lets the pair's tagged packets from alts
// in. The tag is at the end of the nonce, right behind the GRE header.
func splitFilter(own netip.Addr, alts []netip.Addr, key tagKey) []unix.SockFilter {
	type ins = unix.SockFilter
	const (
		w, ld, ldx = unix.BPF_W, unix.BPF_LD, unix.BPF_LDX
		jeq        = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
		ret        = unix.BPF_RET | unix.BPF_K
		all        = 0xffffffff
		netOff     = 0xfff00000 // SKF_NET_OFF
	)
	v4 := own.Is4()
	at := func(off uint32) ins { // a word behind the IP headers
		if v4 {
			return ins{Code: ld | w | unix.BPF_IND, K: off}
		}
		return ins{Code: ld | w | unix.BPF_ABS, K: off}
	}
	var f []ins
	if v4 {
		f = append(f, ins{Code: ldx | unix.BPF_B | unix.BPF_MSH, K: 0})
	}
	f = append(f, at(0), ins{Code: jeq, K: greType, Jt: 1}, ins{Code: ret})
	src := func(a netip.Addr, then ins) {
		b, from := a.AsSlice(), uint32(netOff+8)
		if v4 {
			from = 12
		}
		n := len(b) / 4
		for i := range n {
			f = append(f, ins{Code: ld | w | unix.BPF_ABS, K: from + uint32(4*i)},
				ins{Code: jeq, K: binary.BigEndian.Uint32(b[4*i:]), Jf: uint8(2*(n-1-i) + 1)})
		}
		f = append(f, then)
	}
	src(own, ins{Code: ret, K: all})
	if len(alts) == 0 {
		return append(f, ins{Code: ret})
	}
	block := len(own.AsSlice())/2 + 1
	for i, a := range alts {
		src(a, ins{Code: unix.BPF_JMP | unix.BPF_JA, K: uint32((len(alts)-1-i)*block + 1)})
	}
	f = append(f, ins{Code: ret})
	// M0-3: the state, M4: scratch, M5-7: the message and the tag
	op := func(c uint16, k uint32) { f = append(f, ins{Code: c, K: k}) }
	store := func(i uint32) { op(unix.BPF_ST, i) }
	load := func(i uint32) { op(ld|w|unix.BPF_MEM, i) }
	two := func(alu uint16, a, b uint32) {
		op(ldx|w|unix.BPF_MEM, b)
		load(a)
		op(unix.BPF_ALU|alu|unix.BPF_X, 0)
		store(a)
	}
	rot := func(a, n uint32) {
		load(a)
		op(unix.BPF_ALU|unix.BPF_LSH|unix.BPF_K, n)
		store(4)
		load(a)
		op(unix.BPF_ALU|unix.BPF_RSH|unix.BPF_K, 32-n)
		op(ldx|w|unix.BPF_MEM, 4)
		op(unix.BPF_ALU|unix.BPF_OR|unix.BPF_X, 0)
		store(a)
	}
	for i, off := range []uint32{greLen, greLen + 4, greLen + nonceLen - 4} {
		f = append(f, at(off))
		store(5 + uint32(i))
	}
	for i, v := range key.start() {
		op(ld|unix.BPF_IMM, v)
		store(uint32(i))
	}
	round := func() {
		two(unix.BPF_ADD, 0, 1)
		rot(1, 5)
		two(unix.BPF_XOR, 1, 0)
		rot(0, 16)
		two(unix.BPF_ADD, 2, 3)
		rot(3, 8)
		two(unix.BPF_XOR, 3, 2)
		two(unix.BPF_ADD, 0, 3)
		rot(3, 7)
		two(unix.BPF_XOR, 3, 0)
		two(unix.BPF_ADD, 2, 1)
		rot(1, 13)
		two(unix.BPF_XOR, 1, 2)
		rot(2, 16)
	}
	for m := uint32(5); m < 7; m++ {
		two(unix.BPF_XOR, 3, m)
		round()
		two(unix.BPF_XOR, 0, m)
	}
	load(2)
	op(unix.BPF_ALU|unix.BPF_XOR|unix.BPF_K, 0xff)
	store(2)
	round()
	round()
	round()
	two(unix.BPF_XOR, 1, 3)
	two(unix.BPF_XOR, 1, 7)
	return append(f, ins{Code: jeq, Jf: 1}, ins{Code: ret, K: all}, ins{Code: ret})
}

func attach(rc syscall.RawConn, f []unix.SockFilter) error {
	var err error
	if e := rc.Control(func(fd uintptr) {
		err = unix.SetsockoptSockFprog(int(fd), unix.SOL_SOCKET, unix.SO_ATTACH_FILTER, &unix.SockFprog{Len: uint16(len(f)), Filter: &f[0]})
	}); e != nil {
		return e
	}
	return err
}

// upWay is one way for Iran's sealed datagrams. send takes the batch of the send
// loop, or (b nil) a single one from elsewhere; it returns how many are done
// with, sent or not.
type upWay interface {
	send(r *runner, b *mmsg.Batch, bufs [][]byte) (int, error)
}

// greWay sends GRE from another address of this host; it receives nothing.
type greWay struct {
	c  *greConn
	rc syscall.RawConn
	v4 bool
}

type upSocks struct {
	dir   string
	mu    sync.Mutex
	m     map[From]upWay
	retry map[From]time.Time
}

func (u *upSocks) get(f From, now time.Time) upWay {
	u.mu.Lock()
	defer u.mu.Unlock()
	if s := u.m[f]; s != nil || now.Before(u.retry[f]) {
		return s
	}
	if f.TCP > 0 {
		u.m[f] = &relayOut{path: RelaySocket(u.dir, f.TCP-1)}
		return u.m[f]
	}
	a := f.A
	c, err := net.ListenIP(map[bool]string{true: "ip4:47", false: "ip6:47"}[a.Is4()], &net.IPAddr{IP: a.AsSlice()})
	if err == nil {
		var rc syscall.RawConn
		if rc, err = c.SyscallConn(); err == nil {
			if err = attach(rc, []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K}}); err == nil {
				err = setSock(rc, a.Is4())
			}
		}
		if err == nil {
			u.m[f] = &greWay{c: &greConn{IPConn: c}, rc: rc, v4: a.Is4()}
			return u.m[f]
		}
		c.Close()
	}
	u.retry[f] = now.Add(10 * time.Second) // not an address of this host now
	return nil
}

// dst is where datagrams from u go: the pair's remote, or up_to.
func (u *greWay) dst(r *runner) netip.Addr {
	if a := r.p.remote.Addr(); u.v4 == a.Is4() {
		return a
	}
	if a := r.to2.Load(); a != nil {
		return *a
	}
	return netip.Addr{}
}

func (u *greWay) send(r *runner, b *mmsg.Batch, bufs [][]byte) (int, error) {
	d := u.dst(r)
	if !d.IsValid() {
		return len(bufs), unix.EDESTADDRREQ
	}
	if b == nil {
		return len(bufs), u.c.sendTo(bufs[0], &net.IPAddr{IP: d.AsSlice()})
	}
	r.wrap = greWrap(r.wrap, bufs)
	return b.SendTo(u.rc, r.wrap[:len(bufs)], mmsg.SockaddrOf(netip.AddrPortFrom(d, 0)))
}

// send: the TCP relay (relay.go).
func (o *relayOut) send(r *runner, _ *mmsg.Batch, bufs [][]byte) (int, error) {
	return len(bufs), o.write(r.relayID(), bufs...)
}

// wayOf is the implementation of f for this pair.
func (r *runner) wayOf(f From, now time.Time) upWay {
	if f.Raw {
		if w := r.raw.Load(); w != nil {
			return w
		}
		return nil
	}
	return r.ups.get(f, now)
}

// What the other ways take less than the pair's own: GRE over IPv6 under an
// IPv4 pair, rawtcp.
const less6, lessRaw = 20, rawHead - greLen

// setSplit takes the other ways: at the start, and when they change.
func (r *runner) setSplit(alts []From, to netip.Addr) error {
	if r.gre == nil {
		return nil
	}
	r.to2.Store(&to)
	r.setAlts(alts)
	if raw := slices.ContainsFunc(alts, func(f From) bool { return f.Raw }); raw && r.raw.Load() == nil {
		r.raw.Store(startRaw(r))
	} else if w := r.raw.Load(); !raw && w != nil {
		r.raw.Store(nil)
		w.Close()
	}
	own := r.p.remote.Addr()
	if r.p.Initiate {
		// One segment size for every way: a move must not strand big packets.
		mtu := r.p.innerMTU
		if own.Is4() && to.IsValid() && slices.ContainsFunc(alts, func(f From) bool { return f.A.Is6() }) {
			mtu = r.p.innerMTU - less6
		}
		if slices.ContainsFunc(alts, func(f From) bool { return f.Raw }) {
			mtu = r.p.innerMTU - lessRaw
		}
		mtu = max(mtu, minInnerMTU)
		r.sendMTU.Store(int32(mtu))
		return setMTU(r.p.Tun, mtu)
	}
	var same, other []netip.Addr
	tcp := false
	for _, f := range alts {
		switch {
		case f.Raw:
		case f.TCP > 0:
			tcp = true
		case f.A.Is4() == own.Is4():
			same = append(same, f.A)
		default:
			other = append(other, f.A)
		}
	}
	err := attach(r.sock.rc, splitFilter(own, same, r.tag))
	if r.rx2 != nil && (len(other) == 0 || r.rx2To != to) {
		r.rx2.u.Close()
		r.rx2 = nil
	}
	if len(other) > 0 && to.IsValid() && err == nil {
		// other[0] as "own" would pass untagged: nobody's address stands there
		f := splitFilter(netip.IPv6Unspecified(), other, r.tag)
		if to.Is4() {
			f = splitFilter(netip.IPv4Unspecified(), other, r.tag)
		}
		if r.rx2 != nil {
			err = attach(r.rx2.rc, f)
		} else {
			err = r.listen2(to, other[0], f)
		}
	}
	if tcp && r.relay == nil {
		c, e := r.listenRelay()
		if e == nil {
			r.relay = c
		}
		err = errors.Join(err, e)
	} else if !tcp && r.relay != nil {
		r.relay.Close()
		r.relay = nil
	}
	return err
}

func setMTU(dev string, mtu int) error {
	s, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(s)
	q, err := unix.NewIfreq(dev)
	if err != nil {
		return err
	}
	q.SetUint32(uint32(mtu))
	return unix.IoctlIfreq(s, unix.SIOCSIFMTU, q)
}

// listen2 takes the pair's tagged packets at this host's address of the other kind.
func (r *runner) listen2(to, from netip.Addr, f []unix.SockFilter) error {
	c, err := listenGRE(to, from)
	if err != nil {
		return err
	}
	rc, err := c.SyscallConn()
	if err == nil {
		if err = attach(rc, f); err == nil {
			err = setSock(rc, to.Is4())
		}
	}
	if err != nil {
		c.Close()
		return err
	}
	s := &usock{u: c, gre: true, v4: to.Is4(), rc: rc, known: map[netip.AddrPort]*runner{}, logf: r.logf}
	s.rs.Store(&[]*runner{r})
	r.rx2, r.rx2To = s, to
	go s.recvLoop()
	return nil
}

func (r *runner) closeSplit() {
	if w := r.raw.Load(); w != nil {
		w.Close()
	}
	if r.rx2 != nil {
		r.rx2.u.Close()
	}
	if r.relay != nil {
		r.relay.Close()
	}
}

// sendWay sends one datagram by way i (0: the pair's own address).
func (r *runner) sendWay(b []byte, i int, now time.Time) {
	w := r.ways.Load()
	if b == nil || w == nil {
		return
	}
	w.mu.Lock()
	ok := i < len(w.l) && !w.l[i].gone
	var a From
	if ok {
		a = w.l[i].addr
	}
	w.mu.Unlock()
	if !ok {
		return
	}
	var err error
	if i == 0 {
		err = r.gre.send(b)
	} else if s := r.wayOf(a, now); s != nil {
		_, err = s.send(r, nil, [][]byte{b})
	} else {
		return
	}
	if err != nil {
		if i == 0 || a.A.IsValid() {
			r.c.TxErr.Add(1)
		}
		return
	}
	r.c.TxBytes.Add(uint64(len(b) + r.p.outerIPUDPSize))
}

// answer sends a reply; of a young session every way, for which one is open is
// not known yet (the peer takes the first copy).
func (r *runner) answer(b []byte, src *netip.AddrPort, now time.Time) {
	if w := r.ways.Load(); w != nil && r.young(now) {
		for i := range w.count() {
			r.sendWay(b, i, now)
		}
		return
	}
	r.sendOne(b, src)
}

// byRaw: the session's packets go in TCP form now.
func (r *runner) byRaw() bool {
	u := r.up.Load()
	if u == nil {
		return false
	}
	_, ok := (*u).(*rawWay)
	return ok
}

// tendWays pings the other ways and takes the best one.
func (r *runner) tendWays(now time.Time) (moved bool) {
	w := r.ways.Load()
	if w == nil || r.cur.Load() == nil {
		return false
	}
	at := now.Sub(r.start)
	for _, i := range w.due(at, r.young(now)) {
		r.sendWay(r.wayPing(i, now), i, now)
	}
	a, i, moved := w.choose(at)
	if i == 0 {
		r.up.Store(nil)
	} else if s := r.wayOf(a, now); s != nil {
		r.up.Store(&s)
	}
	if moved {
		r.logf("tou %s: sends by %s now (%s), the peer still sends to %s", r.p.Name, a, w.reason, r.p.local.Addr())
	}
	return moved
}
