package tou

import (
	"context"
	"errors"
	"math/rand/v2"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/mmsg"
	"golang.org/x/sys/unix"
)

// rawWay is one pair's rawtcp way, either end of it.
type rawWay struct {
	r    *runner
	flow atomic.Pointer[rawEnd]
	seen atomic.Int64 // Iran: the last beat; Kharej: the last answer (unix ns)
	rest atomic.Int64 // packets since the last acknowledgement of our own
	stop chan struct{}
	once sync.Once
	late uint64 // the newest beat's time (receive goroutine only)
}

// rawEnd is a flow with its sockets.
type rawEnd struct {
	rawFlow
	hold net.Listener // keeps the port; its filter drops all, so the kernel answers nothing
	c    *net.IPConn
	rc   syscall.RawConn
	to   *net.IPAddr
	sa   *mmsg.Sockaddr
	buf  []byte // mu
	room [][]byte
}

var errRaw = errors.New("tou: no raw flow")

func (e *rawEnd) close() {
	if e.c != nil {
		e.c.Close()
	}
	if h := e.hold; h != nil { // what is still on its way must not be answered
		time.AfterFunc(rawHold, func() { h.Close() })
	}
}

// holdPort keeps port without ever answering on it.
func holdPort(me netip.Addr, port uint16) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, rc syscall.RawConn) error {
		return attach(rc, []unix.SockFilter{{Code: unix.BPF_RET | unix.BPF_K}})
	}}
	lc.SetMultipathTCP(false)
	return lc.Listen(context.Background(), "tcp", netip.AddrPortFrom(me, port).String())
}

// openRaw takes port of me for a flow with peer; other: the peer's port, 0 any.
func openRaw(me, peer netip.Addr, port, other uint16) (*rawEnd, error) {
	hold, err := holdPort(me, port)
	if err != nil {
		return nil, err
	}
	e := &rawEnd{hold: hold, to: &net.IPAddr{IP: peer.AsSlice()}, sa: mmsg.SockaddrOf(netip.AddrPortFrom(peer, 0))}
	e.me, e.rawFlow.to, e.sport, e.dport, e.snd = me, peer, port, other, rand.Uint32()
	e.c, err = net.ListenIP(map[bool]string{true: "ip4:6", false: "ip6:6"}[me.Is4()], &net.IPAddr{IP: me.AsSlice()})
	if err == nil {
		if e.rc, err = e.c.SyscallConn(); err == nil {
			if err = attach(e.rc, rawFilter(me.Is4(), port, other)); err == nil {
				if err = setSock(e.rc, me.Is4()); err == nil {
					// of the host's TCP the kernel now copies only this peer's for us
					err = connectRaw(e.rc, peer)
				}
			}
		}
	}
	if err != nil {
		e.close()
		return nil, err
	}
	return e, nil
}

func connectRaw(rc syscall.RawConn, peer netip.Addr) error {
	var sa unix.Sockaddr = &unix.SockaddrInet6{Addr: peer.As16()}
	if peer.Is4() {
		sa = &unix.SockaddrInet4{Addr: peer.As4()}
	}
	var err error
	if e := rc.Control(func(fd uintptr) { err = unix.Connect(int(fd), sa) }); e != nil {
		return e
	}
	return err
}

// rawFilter: to our port (and from the other one).
func rawFilter(v4 bool, port, other uint16) []unix.SockFilter {
	type ins = unix.SockFilter
	ld := func(off uint32) ins {
		if v4 {
			return ins{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_IND, K: off}
		}
		return ins{Code: unix.BPF_LD | unix.BPF_H | unix.BPF_ABS, K: off}
	}
	var f []ins
	if v4 {
		f = append(f, ins{Code: unix.BPF_LDX | unix.BPF_B | unix.BPF_MSH})
	}
	eq := func(k uint16) {
		f = append(f, ins{Code: unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K, K: uint32(k), Jt: 1}, ins{Code: unix.BPF_RET | unix.BPF_K})
	}
	f = append(f, ld(2))
	eq(port)
	if other != 0 {
		f = append(f, ld(0))
		eq(other)
	}
	return append(f, ins{Code: unix.BPF_RET | unix.BPF_K, K: 0xffffffff})
}

// one sends one segment now.
func (e *rawEnd) one(flags byte, data []byte, now time.Time) error {
	e.mu.Lock()
	e.buf = e.packet(e.buf, flags, data, now)
	_, err := e.c.Write(e.buf)
	e.mu.Unlock()
	return err
}

func startRaw(r *runner) *rawWay {
	w := &rawWay{r: r, stop: make(chan struct{})}
	if r.p.Initiate {
		go w.serve()
	} else {
		go w.dial()
	}
	return w
}

func (w *rawWay) Close() error {
	w.once.Do(func() { close(w.stop) })
	if e := w.flow.Swap(nil); e != nil {
		e.close()
	}
	return nil
}

func (w *rawWay) done() bool {
	select {
	case <-w.stop:
		return true
	case <-w.r.done:
		return true
	default:
		return false
	}
}

func (w *rawWay) pause(d time.Duration) bool {
	select {
	case <-w.stop:
	case <-w.r.done:
	case <-time.After(d):
		return true
	}
	return false
}

// send (upWay): Iran's datagrams to the flow Kharej began last.
func (w *rawWay) send(r *runner, b *mmsg.Batch, bufs [][]byte) (int, error) {
	e := w.flow.Load()
	now := time.Now()
	if e == nil || now.UnixNano()-w.seen.Load() > int64(rawLive) {
		return len(bufs), errRaw
	}
	if b == nil {
		return len(bufs), e.one(flPSH|flACK, bufs[0], now)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.room[:0]
	for _, d := range bufs {
		var p []byte
		if k := len(out); k < cap(e.room) {
			p = e.room[:k+1][k]
		}
		out = append(out, e.packet(p, flPSH|flACK, d, now))
	}
	e.room = out
	for len(out) > 0 {
		n, err := b.SendTo(e.rc, out, e.sa)
		if out = out[n:]; err != nil {
			if errors.Is(err, net.ErrClosed) || len(out) == 0 {
				break
			}
			r.c.TxErr.Add(1)
			out = out[1:]
		}
	}
	return len(bufs), nil
}

// serve is Iran's end: it keeps the port and learns the flow from the beats.
func (w *rawWay) serve() {
	r := w.r
	var e *rawEnd
	for n := 0; !w.done(); n++ {
		var err error
		if e, err = openRaw(r.p.local.Addr(), r.p.remote.Addr(), r.tag.rawPort(n%rawPorts), 0); err == nil {
			if n > 0 {
				r.logf("tou %s: rawtcp on port %d", r.p.Name, e.sport)
			}
			break
		}
		if n == rawPorts {
			r.logf("tou %s: rawtcp: %v", r.p.Name, err)
		}
		if n >= rawPorts && !w.pause(5*time.Second) {
			return
		}
	}
	if e == nil {
		return
	}
	// Kharej may try the others: silence there too
	var others []net.Listener
	for n := range rawPorts {
		if h, err := holdPort(r.p.local.Addr(), r.tag.rawPort(n)); err == nil {
			others = append(others, h)
		}
	}
	go func() {
		select {
		case <-w.stop:
		case <-r.done:
		}
		e.close()
		for _, h := range others {
			h.Close()
		}
	}()
	w.receive(e, func(s rawSeg, now time.Time) bool {
		if s.flags&(flSYN|flACK) == flSYN {
			if w.flow.Load() != nil && now.UnixNano()-w.seen.Load() < int64(time.Second) {
				return true // a flow in use: its numbers stay, a beat will tell
			}
			e.mu.Lock()
			e.dport, e.snd = s.sport, rand.Uint32()
			e.saw(s, true)
			e.mu.Unlock()
			e.one(flSYN|flACK, nil, now)
			return true
		}
		if s.data == nil {
			return true
		}
		ms, ok := r.openBeat(s.data, tRaw, s.sport, s.dport, w.late, now)
		if !ok {
			return true
		}
		w.late = ms
		e.mu.Lock()
		if e.dport != s.sport || w.flow.Load() == nil {
			e.dport, e.snd = s.sport, s.ack
			e.saw(s, true)
		} else {
			e.saw(s, false)
		}
		e.mu.Unlock()
		w.seen.Store(now.UnixNano())
		w.flow.Store(e)
		e.one(flPSH|flACK, r.beat(tRawOK, s.sport, s.dport, now), now)
		return true
	})
}

// dial is Kharej's end.
func (w *rawWay) dial() {
	r := w.r
	for n, fails, last := 0, 0, 0; !w.done(); n++ {
		k := n % rawPorts
		if fails%2 == 0 {
			k = last // the one that worked, every other time
		}
		port := r.tag.rawPort(k)
		e, err := openRaw(r.p.local.Addr(), r.p.remote.Addr(), uint16(32768+rand.IntN(28000)), port)
		if err != nil {
			if !w.pause(time.Second) {
				return
			}
			continue
		}
		start, good := time.Now(), false
		w.flow.Store(e)
		w.seen.Store(0)
		e.one(flSYN, nil, start)
		est := make(chan struct{})
		var once sync.Once
		go w.receive(e, func(s rawSeg, now time.Time) bool {
			e.mu.Lock()
			if s.flags&(flSYN|flACK) == flSYN|flACK {
				e.saw(s, true)
				e.mu.Unlock()
				once.Do(func() { close(est) })
				return true
			}
			e.saw(s, false)
			e.mu.Unlock()
			if s.data == nil || !r.tag.has(s.data) {
				return true // keyed: a stranger has no such nonce
			}
			w.rest.Add(1)
			w.seen.Store(now.UnixNano())
			_, ok := r.openBeat(s.data, tRawOK, e.sport, e.dport, 0, now)
			return ok
		})
		for range 3 {
			select {
			case <-est:
			case <-time.After(700 * time.Millisecond):
				e.mu.Lock()
				e.snd--
				e.mu.Unlock()
				e.one(flSYN, nil, time.Now())
				continue
			}
			break
		}
		select {
		case <-est:
			good, last = true, k
			w.seen.Store(time.Now().UnixNano())
			e.one(flACK, nil, time.Now())
		case <-time.After(700 * time.Millisecond):
		case <-w.stop:
		case <-r.done:
		}
		next := time.Now()
		for good && !w.done() {
			now := time.Now()
			if now.UnixNano()-w.seen.Load() > int64(rawDead) {
				break
			}
			if !now.Before(next) {
				e.one(flPSH|flACK, r.beat(tRaw, e.sport, e.dport, now), now)
				w.rest.Store(0)
				next = now.Add(between(500*time.Millisecond, 1000*time.Millisecond))
			} else if w.rest.Swap(0) > 0 {
				e.one(flACK, nil, now)
			}
			if !w.pause(between(30*time.Millisecond, 60*time.Millisecond)) {
				break
			}
		}
		e.close()
		if time.Since(start) > 20*time.Second {
			fails = 0
		} else {
			fails++
		}
		if !w.pause(min(20*time.Second, time.Duration(fails*fails)*50*time.Millisecond)) {
			return
		}
	}
}

// receive hands every segment to ctl, and the sealed datagrams in them to the
// pair (Kharej).
func (w *rawWay) receive(e *rawEnd, ctl func(rawSeg, time.Time) (done bool)) {
	r, v4 := w.r, e.me.Is4()
	b := mmsg.NewBatch(batchN)
	bufs := make([][]byte, batchN)
	for i := range bufs {
		bufs[i] = make([]byte, 2048)
	}
	sizes, from := make([]int, batchN), make([]mmsg.Sockaddr, batchN)
	in := make([][]byte, 0, batchN)
	for {
		n, err := b.RecvFrom(e.rc, bufs, sizes, from)
		if err != nil {
			if errors.Is(err, net.ErrClosed) || w.done() {
				return
			}
			time.Sleep(5 * time.Millisecond) // an ICMP error: anyone can send it
			continue
		}
		now := time.Now()
		var replies [][]byte
		in = in[:0]
		if !r.p.Initiate {
			r.rxMu.Lock()
		}
		for i := range n {
			d := bufs[i][:sizes[i]]
			if v4 {
				if len(d) < 20 || len(d) < int(d[0]&15)*4 {
					continue
				}
				d = d[int(d[0]&15)*4:]
			}
			s, ok := parseRaw(d)
			if !ok || s.dport != e.sport || ctl(s, now) || r.p.Initiate || s.data == nil {
				continue
			}
			r.c.RxRaw.Add(1)
			inner, reply := r.handle(s.data, r.p.remote, now)
			if inner != nil {
				if len(inner) <= helloMax { // opened in the shared scratch buffer
					inner = bufs[i][:copy(bufs[i], inner)]
				}
				in = append(in, inner)
			} else if reply != nil {
				replies = append(replies, reply)
			}
			in = r.takeFixed(in)
		}
		if len(in) > 0 {
			k, err := r.deliver(in)
			if r.c.RxPkts.Add(uint64(k)); err != nil {
				r.c.TunErr.Add(uint64(len(in) - k))
			}
		}
		if !r.p.Initiate {
			r.rxMu.Unlock()
		}
		for _, x := range replies {
			r.sendOne(x, &r.p.remote)
		}
	}
}
