package tou

import (
	"crypto/cipher"
	crand "crypto/rand"
	"encoding/binary"
	mrand "math/rand/v2"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// counters of one path; every datagram and inner packet that is not carried
// is in exactly one of the drop counters.
type counters struct {
	TxPkts      atomic.Uint64 // inner packets sent
	TxBytes     atomic.Uint64 // outer bytes sent, all kinds
	RxPkts      atomic.Uint64 // inner packets delivered to the TUN
	RxBytes     atomic.Uint64
	Bad         atomic.Uint64 // not ours: wrong key, altered, cut short
	Replay      atomic.Uint64 // counter seen before or too far back
	Stale       atomic.Uint64 // held back too long, or a hello with a far-off clock
	Source      atomic.Uint64 // from another address than the peer's
	InnerRefuse atomic.Uint64 // inner packet that is not the peer's hs2 TCP
	TxRefuse    atomic.Uint64 // same, from this host's kernel
	TxNoPeer    atomic.Uint64 // to send while no session was up
	TxErr       atomic.Uint64 // the kernel refused the datagram
	TunErr      atomic.Uint64 // the TUN refused the packet
	Sessions    atomic.Uint64 // peer sessions taken
	TxCalls     atomic.Uint64 // batches handed to the kernel
	TxMerged    atomic.Uint64 // datagrams that went merged (UDP GSO)
	RxCalls     atomic.Uint64 // batches received (counted on the socket's first path)
	Renewed     atomic.Uint64 // sessions given up because every packet looked too old
	Moved       atomic.Uint64 // the peer's new port, taken once it answered there
	Split       atomic.Uint64 // from another registered address of the peer (split.go)
	Other       atomic.Uint64 // another pair's, by its tag
	RxRaw       atomic.Uint64 // segments of the raw way
	RxTCP       atomic.Uint64 // delivered from the TCP relay
	Rekeys      atomic.Uint64 // key changes inside a session (GRE)
	Revived     atomic.Uint64 // segments sent again when the peer answered again (revive.go)
	Probes      atomic.Uint64 // port tests answered (ports.go)
	Skew        atomic.Uint64 // hellos refused for a far-off clock (in Stale too)
	FecCopies   atomic.Uint64 // light packets sent once more (fec.go)
	FecParity   atomic.Uint64 // parity packets sent
	FecBytes    atomic.Uint64 // outer bytes of both (in TxBytes too)
	FecRepeat   atomic.Uint64 // copies that were not needed
	FecParityRx atomic.Uint64
	FecRebuilt  atomic.Uint64 // packets made from parity
	FecCopied   atomic.Uint64 // packets whose copy came first or alone
}

// epoch is a pair of sessions: ours and the peer's current one.
type epoch struct {
	own, peer    uint64
	txAAD, rxAAD []byte
	at           time.Time
	tx, rx       cipher.AEAD
	gen          uint32 // GRE: of the keys
	pub          []byte // GRE: ours, in the hellos of this session
}

// taken is what is remembered of a peer session's hellos.
type taken struct {
	ctr     uint64 // highest accepted
	retired bool   // another session followed it
}

// move is a port the peer's packets come from now, not proven yet: a copy of
// a genuine packet, sent from another port, can come first.
type move struct {
	to    netip.AddrPort
	since time.Time
	id    uint64    // of the pings there
	next  time.Time // ping loop only
}

// link is the protocol state of a path, apart from sockets and the TUN.
// handle runs on the receive goroutine only; the rest is safe anywhere.
//
// A session starts with hellos: each side says its random id and echoes the
// other's. A peer id (and its address) is taken only from a hello that echoes
// our own id, so a recorded hello from before our start changes nothing.
//
// If the peer's clock stood still (a paused virtual machine) all it sends
// looks too old for good. After renewAfter of nothing else this side takes a
// new id and says hello, whichever side it is: a new session, a new reference.
type link struct {
	p     *PathConfig
	k     keys
	g     *greState // nil: UDP
	sess  atomic.Uint64
	start time.Time
	ctr   atomic.Uint64
	cur   atomic.Pointer[epoch]
	dst   atomic.Pointer[netip.AddrPort]
	c     counters
	valid uint64 // datagrams our keys opened (receive goroutine only)
	good  uint64 // of those, the ones a live session accepted (the same)
	renew atomic.Bool
	cand  atomic.Pointer[move]
	skew  atomic.Pointer[skewSeen]

	// split.go, GRE only
	tag    tagKey
	beats  atomic.Uint64
	tagged bool                   // the peer marks its packets (receivers only)
	ways   atomic.Pointer[ways]   // initiator: nil without up_via
	alts   atomic.Pointer[[]From] // the other side

	// ports.go
	ports  atomic.Pointer[ports] // initiator: nil without alt_ports
	probes window                // of the test packets' own numbers
	fresh  uint64                // packets newer than all before (receive goroutine only)

	oldSince, oldLast, renewAt time.Time // run of too old packets
	oldTop                     uint64    // its highest counter

	sendMTU atomic.Int32 // innerMTU, less when the way in use takes less

	win    window
	age    ageGate
	hellos map[uint64]taken // by peer session
	order  []uint64
	small  [helloMax]byte

	h   health
	rev revive // revive.go

	again func([]*pkt) // the runner: queue these packets

	fec   fecCtl // fec.go: what this side sends
	rep   fecRx  // what it gets
	later func(b []byte, in time.Duration)
}

// controlAs is control under a given counter, with tail in the padding.
func (l *link) controlAs(k cipher.AEAD, typ byte, body, tail []byte, pad int, aad []byte, ctr uint64, now time.Time) []byte {
	b := make([]byte, overhead+len(body)+pad)
	crand.Read(b[:nonceLen])
	l.mark(b)
	copy(b[nonceLen+hdrLen:], body)
	return sealTail(k, b, typ, len(body), tail, pad, ctr, l.ms(now), aad)
}

const (
	helloBody   = 24
	helloPad    = 200
	greHelloPad = helloPad - pubLen // a GRE hello is no longer than helloMax
	helloMax    = overhead + helloBody + helloPad
	helloKeep   = 64

	renewAfter = 3 * time.Second
	renewRest  = 10 * time.Second // between two
	reviveIn   = 3 * time.Second  // a retired session may come back once the current one is silent this long
	moveFor    = 2 * time.Second  // an unproven port gives way to another one after this
)

// skewSeen: the last hello refused for its clock.
type skewSeen struct {
	at  time.Time
	off time.Duration // the peer's clock is behind by this
}

func newSess() uint64 {
	var b [8]byte
	crand.Read(b[:])
	return binary.BigEndian.Uint64(b[:]) | 1
}

func newLink(p *PathConfig, shared []byte) (*link, error) {
	k, err := deriveKeys(shared, p)
	if err != nil {
		return nil, err
	}
	l := &link{p: p, k: k, start: time.Now(), hellos: map[uint64]taken{}}
	l.sess.Store(newSess())
	l.sendMTU.Store(int32(p.innerMTU))
	if p.Proto == protoGRE {
		if l.g, err = newGREState(shared, p); err != nil {
			return nil, err
		}
		if l.tag, err = newTagKey(shared, p); err != nil {
			return nil, err
		}
		l.setAlts(p.upVia)
	}
	if p.Initiate {
		r := p.remote
		l.dst.Store(&r)
	}
	return l, nil
}

func (l *link) helloLen() int {
	if l.g != nil {
		return helloBody + pubLen
	}
	return helloBody
}

func (l *link) ms(now time.Time) uint32 { return uint32(now.Sub(l.start) / time.Millisecond) }

// control builds a hello, ping or pong datagram.
func (l *link) control(k cipher.AEAD, typ byte, body []byte, pad int, aad []byte, now time.Time) []byte {
	b := make([]byte, overhead+len(body)+pad)
	crand.Read(b[:nonceLen])
	l.mark(b)
	copy(b[nonceLen+hdrLen:], body)
	return seal(k, b, typ, len(body), pad, l.ctr.Add(1), l.ms(now), aad)
}

// mark puts the pair's tag into a nonce when it may go another way.
func (l *link) mark(nonce []byte) {
	if l.ways.Load() != nil {
		l.tag.put(nonce)
	}
}

// sealOwn is control for what no session counts: its number is its own, else
// the session would call it lost.
func (l *link) sealOwn(k cipher.AEAD, typ byte, body []byte, pad int, aad []byte, now time.Time) []byte {
	b := make([]byte, overhead+len(body)+pad)
	crand.Read(b[:nonceLen])
	l.mark(b)
	copy(b[nonceLen+hdrLen:], body)
	return seal(k, b, typ, len(body), pad, l.beats.Add(1), l.ms(now), aad)
}

// hello echoes the peer session echo (0: none known).
func (l *link) hello(echo uint64, now time.Time) []byte {
	if l.g != nil {
		o := l.g.offer.Load()
		return l.helloAs(o.sess, o.pub, echo, now)
	}
	return l.helloAs(l.sess.Load(), nil, echo, now)
}

// helloIn repeats the hello of the running session: the peer may lack it.
func (l *link) helloIn(e *epoch, now time.Time) []byte {
	if l.g != nil {
		return l.helloAs(e.own, e.pub, e.peer, now)
	}
	return l.hello(e.peer, now)
}

func (l *link) helloAs(own uint64, pub []byte, echo uint64, now time.Time) []byte {
	var b [helloBody]byte
	binary.BigEndian.PutUint64(b[:], own)
	binary.BigEndian.PutUint64(b[8:], echo)
	binary.BigEndian.PutUint64(b[16:], uint64(now.UnixMilli()))
	return l.control(l.k.tx, tHello, append(b[:], pub...), padFor(0, helloPad-len(pub)), []byte(helloLabel), now)
}

// ping: full makes the outer packet exactly outer_mtu long, so its answer
// proves the path takes full-size packets.
func (l *link) ping(full bool, now time.Time) []byte {
	return l.pingSized(full, padFor(0, helloPad), now)
}

// pingPad: small mostly, now and then of any size.
func (l *link) pingPad() int {
	if mrand.IntN(6) == 0 {
		return mrand.IntN(int(l.sendMTU.Load()) - 8)
	}
	return padFor(0, helloPad)
}

func (l *link) pingSized(full bool, pad int, now time.Time) []byte {
	e := l.cur.Load()
	if e == nil {
		return nil
	}
	var b [8]byte
	id := uint64(now.Sub(l.start)) << 1
	if full {
		id |= 1
		pad = int(l.sendMTU.Load()) - len(b)
	}
	if w := l.ways.Load(); w != nil {
		w.mu.Lock()
		i := w.cur
		w.mu.Unlock()
		id |= uint64(i) << wayShift
		w.sent(i, now.Sub(l.start))
	}
	binary.BigEndian.PutUint64(b[:], id)
	l.h.sent(now)
	if !fecOn {
		return l.control(e.tx, tPing, b[:], pad, e.txAAD, now)
	}
	if !full {
		pad = sayPad(pad, int(l.sendMTU.Load())-len(b))
	}
	ctr, say := l.ctr.Add(1), fecSay(0)
	l.sayAgain(e, tPing, b[:], say, pad, ctr, now)
	return l.controlAs(e.tx, tPing, b[:], say, pad, e.txAAD, ctr, now)
}

// sealData frames the inner packet of p; nonce is 24 fresh random bytes.
func (l *link) sealData(p *pkt, e *epoch, nonce []byte, ms uint32) []byte {
	return l.sealAs(p, e, nonce, ms, l.ctr.Add(1))
}

func (l *link) sealAs(p *pkt, e *epoch, nonce []byte, ms uint32, ctr uint64) []byte {
	copy(p.buf[:nonceLen], nonce)
	l.mark(p.buf[:])
	return seal(e.tx, p.buf[:], tData, p.n, padFor(p.n, max(0, int(l.sendMTU.Load())-p.n)), ctr, ms, e.txAAD)
}

// handle takes one datagram (b is decrypted in place). It returns the inner
// packet to deliver, or an answer for the peer. Anything invalid, replayed or
// stale gets neither and changes nothing but a counter.
func (l *link) handle(b []byte, from netip.AddrPort, now time.Time) (inner, reply []byte) {
	from = netip.AddrPortFrom(from.Addr().Unmap().WithZone(""), from.Port())
	if from.Addr() != l.p.remote.Addr().WithZone("") {
		if !l.fromAlt(from.Addr()) {
			l.c.Source.Add(1)
			return nil, nil
		}
		l.c.Split.Add(1)
		from = l.p.remote // never the address to answer to
	}
	size := len(b)
	tagged := l.g != nil && l.tag.has(b)
	if l.tagged && !tagged && !l.h.quiet(now, l.start, time.Second) {
		// another pair's, whose way is this pair's address
		l.c.Other.Add(1)
		return nil, nil
	}
	var cp []byte
	if size <= helloMax {
		cp = l.small[:copy(l.small[:], b)]
	}
	e := l.cur.Load()
	if e != nil {
		if f, e, err := l.openData(b, e, now); err == nil {
			l.valid++
			l.tagged = tagged
			return l.session(f, from, now, e, size)
		}
	}
	if cp != nil {
		if f, err := open(l.k.rx, cp, []byte(helloLabel)); err == nil && f.typ == tHello && len(f.body) == l.helloLen() {
			l.valid++
			return nil, l.onHello(f, from, now)
		}
	}
	l.c.Bad.Add(1)
	return nil, nil
}

func (l *link) session(f frame, from netip.AddrPort, now time.Time, e *epoch, size int) (inner, reply []byte) {
	if f.typ == tProbe || f.typ == tProbed {
		return nil, l.onProbe(f, now, e)
	}
	if !l.age.ok(l.ms(now), f.ms) {
		l.c.Stale.Add(1)
		return nil, l.tooOld(f.ctr, now, e)
	}
	l.oldSince = time.Time{}
	if f.typ == tParity {
		l.c.RxBytes.Add(uint64(size + l.p.outerIPUDPSize))
		l.c.FecParityRx.Add(1)
		l.good++
		l.rep.parity(l, f, now)
		return nil, nil
	}
	again := f.typ&copyFlag != 0
	f.typ &^= copyFlag
	newest := f.ctr > l.win.top
	if !l.win.ok(f.ctr) {
		switch {
		case again:
			l.c.FecRepeat.Add(1)
		case !l.rep.late(l, f.ctr):
			l.c.Replay.Add(1)
		}
		return nil, nil
	}
	if again {
		l.rep.repaired(l, f.ctr)
		l.c.FecCopied.Add(1)
	}
	l.c.RxBytes.Add(uint64(size + l.p.outerIPUDPSize))
	l.good++
	l.h.received(now, l.win.top)
	if newest {
		l.fresh++
		l.cameFrom(from, now)
	}
	switch f.typ {
	case tData:
		if !innerOK(f.body, l.p.inPeer, l.p.inLoc, l.p.Ports, l.p.Serve) {
			l.c.InnerRefuse.Add(1)
			return nil, nil
		}
		if l.rep.on {
			l.rep.keep(l, f.body, f.ctr, now)
		}
		return f.body, nil
	case tPing:
		if len(f.body) != 8 {
			break
		}
		var b [24]byte
		copy(b[:], f.body)
		binary.BigEndian.PutUint64(b[8:], l.win.top)
		binary.BigEndian.PutUint64(b[16:], l.h.rxCount.Load())
		if !fecOn {
			return nil, l.control(e.tx, tPong, b[:], padFor(0, helloPad), e.txAAD, now)
		}
		if _, ok := fecHeard(f.tail); ok {
			l.fec.meet(now)
		}
		pad, ctr, say := sayPad(padFor(0, helloPad), helloPad), l.ctr.Add(1), fecSay(l.h.rxCount.Load()-l.h.fixed.Load())
		l.sayAgain(e, tPong, b[:], say, pad, ctr, now)
		return nil, l.controlAs(e.tx, tPong, b[:], say, pad, e.txAAD, ctr, now)
	case tRekey:
		return nil, l.onRekey(f.body, e, now)
	case tRekeyed:
		return nil, l.onRekeyed(f.body, e, now)
	case tPong:
		if len(f.body) == 24 {
			id := binary.BigEndian.Uint64(f.body)
			if m := l.cand.Load(); m != nil && m.id == id {
				l.setDst(m.to)
				l.cand.Store(nil)
				l.c.Moved.Add(1)
				break
			}
			if w := l.ways.Load(); w != nil {
				i := int(id >> wayShift)
				id &= 1<<wayShift - 1
				if !w.answered(i, time.Duration(id>>1), now.Sub(l.start)) {
					break // it says nothing of the way in use
				}
				n := w.lostElse()
				if raw, ok := fecHeard(f.tail); ok {
					w.peer(now.Sub(l.start), binary.BigEndian.Uint64(f.body[8:]), raw, n)
				} else {
					w.peer(now.Sub(l.start), binary.BigEndian.Uint64(f.body[8:]), binary.BigEndian.Uint64(f.body[16:]), n)
				}
				l.h.spare(n)
				l.fec.spare(n, w.outElse())
			}
			top, came := binary.BigEndian.Uint64(f.body[8:]), binary.BigEndian.Uint64(f.body[16:])
			if raw, ok := fecHeard(f.tail); ok {
				came = raw
			}
			l.h.tallied(top, came)
			if raw, ok := fecHeard(f.tail); ok && fecOn {
				l.fec.meet(now)
				l.fec.heard(now, now.Sub(l.start)-time.Duration(id>>1), binary.BigEndian.Uint64(f.body[8:]), raw, binary.BigEndian.Uint64(f.body[16:]))
			}
			l.h.pong(now, now.Sub(l.start)-time.Duration(id>>1), id&1 == 1,
				binary.BigEndian.Uint64(f.body[8:]), binary.BigEndian.Uint64(f.body[16:]), l.c.TxPkts.Load())
			if l.rev.on.Load() {
				if ps := l.rev.answered(now); len(ps) > 0 && l.again != nil {
					l.c.Revived.Add(uint64(len(ps)))
					l.again(ps)
				}
			}
		}
	}
	return nil, nil
}

// tooOld notes a genuine packet refused for its age alone. Held-back copies of
// a live peer never get here for long: a packet accepted in between ends the
// run, and only counters not seen yet keep it going.
func (l *link) tooOld(ctr uint64, now time.Time, e *epoch) []byte {
	if ctr <= max(l.win.top, l.oldTop) && !l.oldSince.IsZero() || ctr <= l.win.top {
		return nil
	}
	if l.oldSince.IsZero() || now.Sub(l.oldLast) > 2*quietMax {
		l.oldSince = now
	}
	l.oldTop, l.oldLast = ctr, now
	if now.Sub(l.oldSince) < renewAfter || !l.renewAt.IsZero() && now.Sub(l.renewAt) < renewRest {
		return nil
	}
	l.oldSince, l.oldTop, l.renewAt = time.Time{}, 0, now
	l.sess.Store(newSess())
	l.renew.Store(true) // the ping loop repeats the hello until it is answered
	l.c.Renewed.Add(1)
	return l.hello(e.peer, now)
}

// cameFrom: the peer's NAT may give it a new port. Its newest packet says so,
// but only an answer from there (probeMove) proves it.
func (l *link) cameFrom(from netip.AddrPort, now time.Time) {
	if d := l.dst.Load(); d == nil {
		l.setDst(from)
		return
	} else if *d == from || l.ports.Load() != nil { // with several ports this side chooses
		return
	}
	if m := l.cand.Load(); m == nil || m.to != from && now.Sub(m.since) > moveFor {
		l.cand.Store(&move{to: from, since: now, id: uint64(now.Sub(l.start)) << 1})
	}
}

// probeMove is a ping for the peer's unproven port, nil when there is none.
func (l *link) probeMove(now time.Time) ([]byte, *netip.AddrPort) {
	m, e := l.cand.Load(), l.cur.Load()
	if m == nil || e == nil {
		return nil, nil
	}
	if now.Sub(m.since) > 2*moveFor { // no answer; a later packet asks again
		l.cand.CompareAndSwap(m, nil)
		return nil, nil
	}
	if now.Before(m.next) {
		return nil, nil
	}
	m.next = now.Add(between(2*fastMin, 4*fastMax))
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], m.id)
	return l.control(e.tx, tPing, b[:], padFor(0, helloPad), e.txAAD, now), &m.to
}

func (l *link) setDst(a netip.AddrPort) {
	if d := l.dst.Load(); d == nil || *d != a {
		b := a // a itself would be on the heap for every packet
		l.dst.Store(&b)
	}
}

func (l *link) onHello(f frame, from netip.AddrPort, now time.Time) []byte {
	peer, echo := binary.BigEndian.Uint64(f.body), binary.BigEndian.Uint64(f.body[8:])
	if skew := now.Sub(time.UnixMilli(int64(binary.BigEndian.Uint64(f.body[16:])))); peer == 0 || skew.Abs() > l.p.maxSkew {
		l.c.Stale.Add(1)
		if peer != 0 {
			l.c.Skew.Add(1)
			l.skew.Store(&skewSeen{now, skew})
		}
		return nil
	}
	own, e := l.sess.Load(), l.cur.Load()
	if l.g != nil {
		own = l.g.offer.Load().sess
	}
	old, known := l.hellos[peer]
	if f.ctr <= old.ctr || old.retired && (echo != own || e == nil || !l.h.quiet(now, e.at, reviveIn)) {
		l.c.Replay.Add(1)
		return nil
	}
	if !known {
		if len(l.order) >= helloKeep {
			delete(l.hellos, l.order[0])
			l.order = l.order[1:]
		}
		l.order = append(l.order, peer)
	}
	l.hellos[peer] = taken{ctr: f.ctr}
	if l.g != nil && e != nil && e.peer == peer && e.own == echo { // the running session: its own id is no longer on offer
		l.good++
		if f.ctr > l.win.top {
			l.cameFrom(from, now)
		}
		return nil
	}
	if echo != own {
		// not proven fresh: answer (to the peer's configured address only,
		// checked above) and change nothing
		return l.hello(peer, now)
	}
	l.good++
	if e != nil && e.peer == peer && e.own == own {
		if f.ctr > l.win.top {
			l.cameFrom(from, now)
		}
		return nil
	}
	n := &epoch{own: own, peer: peer, txAAD: aadFor(own, peer), rxAAD: aadFor(peer, own), at: now, tx: l.k.tx, rx: l.k.rx}
	if l.g != nil {
		if err := l.took(now, n, f.body[helloBody:]); err != nil {
			l.c.Bad.Add(1)
			return nil
		}
	}
	if e != nil && e.peer != peer {
		if t, ok := l.hellos[e.peer]; ok {
			t.retired = true
			l.hellos[e.peer] = t
		}
	}
	l.win, l.age, l.probes = window{}, ageGate{}, window{}
	l.fresh++
	l.oldSince, l.oldTop = time.Time{}, 0
	l.h.reset()
	l.fec.reset()
	l.rep.reset()
	l.setDst(from)
	if w := l.ports.Load(); w != nil {
		w.came(from.Port(), now.Sub(l.start))
	}
	l.cand.Store(nil)
	l.skew.Store(nil)
	l.cur.Store(n)
	l.renew.Store(false)
	l.c.Sessions.Add(1)
	return l.helloIn(n, now)
}

// health is what the pings say.
type health struct {
	rxCount atomic.Uint64 // valid packets of this session
	fixed   atomic.Uint64 // of them, here only by repair (fec.go)

	mu               sync.Mutex
	lastRx, lastPong time.Time
	lastFull         time.Time
	rtt, minRTT      time.Duration
	pings, pongs     uint64
	// the peer's view of what we sent, for one-way loss
	top0, got0, top, got uint64
	lossAt               time.Time
	txLoss               float64
	sentN, sentBad       uint64    // packets txLoss was computed from, and lost, all told
	late                 uint64    // counted as lost, came after the count
	txAt                 uint64    // data packets sent as of lastPong
	unans                int       // pings since lastPong
	unansAt              time.Time // the first of them
	elsewhere            uint64    // pings lost on ways not in use (split.go), not the path's loss
	// what the peer sent: its counters against what came
	rxTop0, rxGot0 uint64
	rxAt           time.Time
	rxLoss         float64
	rxFix0         uint64
	rxRaw          float64 // before repair
	rxTop          uint64
	txTally        tally // ports.go
}

func (h *health) spare(n uint64) {
	if n > 0 {
		h.mu.Lock()
		h.elsewhere += n
		h.mu.Unlock()
	}
}

// FastDown (HS2_TOU_FASTDOWN, ms, default 1500, 0 off): a carrier that has
// sent data and heard no pong for this long is down, not after down_ms. An
// overdue pong (fastDue) asks for a ping every fastPing, so that loss alone
// does not look like it: fastPings of them must have gone unanswered.
var FastDown = func() time.Duration {
	ms, err := strconv.Atoi(os.Getenv("HS2_TOU_FASTDOWN"))
	if err != nil || ms < 0 {
		ms = 1500
	}
	if ms > 0 {
		ms = max(ms, 800)
	}
	return time.Duration(ms) * time.Millisecond
}()

const (
	fastDue   = 120 * time.Millisecond // over the round trip
	fastPings = 10
)

// When control packets go: no fixed period, and ever more seldom towards a
// peer that is silent.
const (
	pingMin, pingMax = 300 * time.Millisecond, 600 * time.Millisecond
	fastMin, fastMax = 30 * time.Millisecond, 60 * time.Millisecond
	fullMin, fullMax = 3 * time.Second, 8 * time.Second
	againMax         = 1200 * time.Millisecond // a full-size ping not answered yet: once more
	fullTries        = 24                      // ... so often, then as seldom as an answered one
	quietAfter       = 5 * time.Second
	quietMax         = 30 * time.Second
)

func between(a, b time.Duration) time.Duration { return a + mrand.N(b-a) }

func fastGap() time.Duration { return between(fastMin, fastMax) }

// pingGap is the time to the next ping or hello; silent: how long the peer has
// been.
func pingGap(silent time.Duration) time.Duration { return pingGapBy(between, silent) }

// pingGapBy, fullGapBy: between is where chance comes from (tests seed it).
func pingGapBy(between func(a, b time.Duration) time.Duration, silent time.Duration) time.Duration {
	g := between(pingMin, pingMax)
	if silent > quietAfter {
		g = max(g, between(silent/10, silent/6))
	}
	return min(g, between(quietMax*3/4, quietMax))
}

// fullGap is the time to the next full-size ping; tries: how many went
// without an answer.
func fullGap(tries int) time.Duration { return fullGapBy(between, tries) }

func fullGapBy(between func(a, b time.Duration) time.Duration, tries int) time.Duration {
	if tries > 0 && tries < fullTries {
		return between(pingMin, againMax)
	}
	return between(fullMin, fullMax)
}

// hurry: the pong is overdue while data is on its way (ping faster); down:
// for long enough to call the carrier dead.
func (l *link) hurry(now time.Time) (hurry, down bool) {
	if FastDown == 0 {
		return false, false
	}
	h := &l.h
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastPong.IsZero() || l.c.TxPkts.Load() == h.txAt {
		return false, false
	}
	d := now.Sub(h.lastPong)
	return h.unans > 0 && now.Sub(h.unansAt) > fastDue+h.rtt && d < 2*FastDown, d >= max(FastDown, pingMax+4*h.rtt) && h.unans >= fastPings
}

func (h *health) sent(now time.Time) {
	h.mu.Lock()
	h.pings++
	if h.unans++; h.unans == 1 {
		h.unansAt = now
	}
	h.mu.Unlock()
}

func (h *health) received(now time.Time, top uint64) {
	n := h.rxCount.Add(1)
	h.mu.Lock()
	h.lastRx, h.rxTop = now, top
	if h.rxAt.IsZero() {
		h.rxTop0, h.rxGot0, h.rxFix0, h.rxAt = top, n, h.fixed.Load(), now
	} else if now.Sub(h.rxAt) >= 5*time.Second && top > h.rxTop0 {
		h.rxLoss = max(0, 100*(1-float64(n-h.rxGot0)/float64(top-h.rxTop0)))
		fix := h.fixed.Load()
		h.rxRaw = min(100, max(0, h.rxLoss+100*(float64(fix)-float64(h.rxFix0))/float64(top-h.rxTop0)))
		h.rxTop0, h.rxGot0, h.rxFix0, h.rxAt = top, n, fix, now
	}
	h.mu.Unlock()
}

// reset forgets what belonged to the old session.
func (h *health) reset() {
	h.rxCount.Store(0)
	h.fixed.Store(0)
	h.mu.Lock()
	h.lastPong, h.lastFull = time.Time{}, time.Time{}
	h.rtt, h.minRTT, h.txLoss, h.unans, h.late = 0, 0, 0, 0, 0
	h.top0, h.got0, h.top, h.got, h.lossAt = 0, 0, 0, 0, time.Time{}
	h.elsewhere, h.rxLoss, h.rxRaw, h.rxAt = 0, 0, 0, time.Time{}
	h.rxTop, h.txTally = 0, tally{}
	h.mu.Unlock()
}

func (h *health) pong(now time.Time, rtt time.Duration, full bool, top, got, tx uint64) {
	if rtt < 0 || rtt > time.Minute {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pongs++
	h.lastPong, h.txAt, h.unans = now, tx, 0
	if full {
		h.lastFull = now
	}
	if h.rtt == 0 {
		h.rtt, h.minRTT = rtt, rtt
	} else {
		h.rtt += (rtt - h.rtt) / 8
		h.minRTT = min(h.minRTT, rtt)
	}
	if top < h.top || got < h.got {
		return // an older pong
	}
	h.top, h.got = top, got
	if h.lossAt.IsZero() {
		h.top0, h.got0, h.lossAt = top, got, now
	} else if now.Sub(h.lossAt) >= 5*time.Second && top > h.top0 {
		n := min(h.elsewhere, (top-h.top0)-min(got-h.got0, top-h.top0))
		got, h.elsewhere = got+n, 0
		h.txLoss = max(0, 100*(1-float64(got-h.got0)/float64(top-h.top0)))
		h.sentN += top - h.top0
		// One overtaken just before the count is missing in it and too many in
		// the next: of an idle carrier's 20 packets that were 5 % each time.
		if n, m := top-h.top0, got-h.got0; m > n {
			h.late += m - n
		} else {
			bad := n - m
			was := min(bad, h.late)
			h.late -= was
			h.sentBad += bad - was
		}
		h.top0, h.got0, h.lossAt = top, got-n, now
	}
}

// tallied: of our packets up to top so many came by themselves (ports.go).
func (h *health) tallied(top, came uint64) {
	h.mu.Lock()
	if top >= h.txTally.n {
		h.txTally = tally{top, top - min(top, came)}
	}
	h.mu.Unlock()
}

// silent: how long nothing came, since at the earliest.
func (h *health) silent(now, since time.Time) time.Duration {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.lastRx.After(since) {
		since = h.lastRx
	}
	return now.Sub(since)
}

func (h *health) quiet(now, since time.Time, d time.Duration) bool { return h.silent(now, since) > d }

func (h *health) fullAfter(t time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastFull.After(t)
}

func (h *health) pongAfter(t time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastPong.After(t)
}
