package tou

import (
	crand "crypto/rand"
	"encoding/binary"
	"math"
	"math/bits"
	mrand "math/rand/v2"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/reedsolomon"
)

// Loss repair in the carrier (HS2_TOU_FEC: auto, the default; 0 off).
//
// Some routes lose single packets all the time (stage 84: 5.5-7 % Kharej to
// Iran on one IPv6 prefix, 85-95 % of the runs one packet long, whatever the
// protocol, size or rate). The TCP inside then lives on retransmissions, a
// round trip late each. Here the sending side adds, for its own direction:
//
//   - a light packet (<= fecSmall bytes, with data) goes again after fecCopy
//     and, above 5 % loss, once more after fecCopy2. A copy has the packet's
//     own counter under a fresh nonce, so the replay window takes the first
//     that comes and drops the rest. Pings and pongs are copied the same way:
//     the loss they measure is the one the TCP inside sees.
//   - everything else goes at once as ever and is also noted in a group of up
//     to fecK packets (bare acks in one of their own, so their parity is
//     short). A full group, or one fecHold old, gets Reed-Solomon parity: as
//     many packets as bring what stays lost under fecTarget (fecNeed).
//
// Left over, loss p, k data and m parity packets, independent losses:
//
//	p * P(Bin(k+m-1, p) >= m)
//
// p = 7 %: 10+3 0.33 %, 20+5 0.17 % (25 % more bytes); 3 %: 20+3 0.08 %; 1.5 %:
// 20+2 0.06 %; a light packet sent twice p^2 = 0.49 %, three times 0.03 %.
//
// All that is extra comes out of one budget: fecShare of the bytes sent plus
// fecFloor bytes a second (a light path has few bytes to take a share of).
//
// When: the peer counts what reached it before any repair and says so in its
// pongs. fecOnAt in three readings in a row turns repair on, fecOffAt for
// fecRest off again. Repair that does not help (the loss is a full queue's)
// stops for a while. Off, nothing is copied, kept, delayed or sent. While no
// ping of a reading gets by without fecQueued over the shortest round trip, a
// queue is standing and the loss is likely its own: repair then comes later
// (fecQueueOn readings) and goes sooner (fecQueueOff).
//
// A path with little traffic has no such readings, and one the load balancer
// has left for its loss gets none: there fecFew lost packets, noticed by
// fecSeen pongs, do. Pings come faster in a session's first fecLook, so that
// this is settled before much goes that way, and a new session towards a peer
// that was lossy within fecKeep starts with repair on.
//
// Loss that comes in bursts (stage 89: 5 to 20 s of 3 to 11 % every minute or
// few, nothing in between, the round trip unchanged) is over before three
// readings are in. burst.go sees it within a second and keeps such a path
// ready: between bursts light packets still go twice and a group gets one
// parity packet, out of a smaller budget (fecReadyShare, fecReadyFloor).
//
// Wire: a parity packet is a frame like any other (type tParity, the session's
// keys, a random nonce of its own); its counter field is the group's first
// counter and it stays out of the replay window. What it rebuilds is a packet
// with a known counter and goes through that window: nothing is delivered
// twice, a replayed parity packet included. An outsider cannot make the
// receiver keep or compute anything, a forged packet fails its seal first.
//
// Old peers: who understands this says so in the padding of pings and pongs
// (fecSay), which an older peer does not look at; it says nothing itself, and
// is sent nothing new.
var fecOn = os.Getenv("HS2_TOU_FEC") != "0"

const (
	tParity  = 7    // packets of the group as bits from its first counter(8) | index<<4 + parity packets(1) | shard
	copyFlag = 0x80 // of a type: a copy of a packet with this counter

	fecK      = 20
	fecM      = 7
	fecSpan   = 64 // counters a group may span
	fecHead   = 9
	fecSmall  = 256
	fecTarget = 0.0025

	fecHold  = 6 * time.Millisecond
	fecCopy  = 4 * time.Millisecond
	fecCopy2 = 12 * time.Millisecond

	fecShare = 0.30
	fecFloor = 190_000 // bytes/s
	fecBurst = 256 << 10
	fecWait  = 1024 // copies waiting, at most

	fecOnAt    = 0.015
	fecOffAt   = 0.008
	fecRest    = 20 * time.Second
	fecReadN   = 300 // packets a reading rests on
	fecUseless = 0.7 // of the loss is left: not worth it
	fecSulk    = time.Minute

	fecQueued   = 25 * time.Millisecond
	fecQueueOn  = 8
	fecQueueOff = 2

	fecFew    = 4
	fecSeen   = 3
	fecFewOf  = 90   // of so many packets at most
	fecSlow   = 60.0 // packets a second: a path with little traffic sends fewer
	fecLook   = 8 * time.Second
	fecLookN  = 100 // pings in it, at most
	fecKeep   = 10 * time.Minute
	fecLookLo = 60 * time.Millisecond // between them
	fecLookHi = 120 * time.Millisecond

	fecRing   = 2048 // packets the receiver keeps while parity comes
	fecGroups = 64
	fecForget = 10 * time.Second
	fecShard  = 2048
)

// fecSay is the padding of who understands repair: magic, version, packets
// that came in this session before any repair (in a pong; 0 in a ping).
const fecSayLen = 4 + 1 + 8

var fecMagic = [5]byte{0xc5, 'r', 'e', 'p', 1}

func fecSay(raw uint64) []byte {
	return binary.BigEndian.AppendUint64(append(make([]byte, 0, fecSayLen), fecMagic[:]...), raw)
}

func fecHeard(tail []byte) (raw uint64, ok bool) {
	if len(tail) < fecSayLen || [5]byte(tail[:5]) != fecMagic {
		return 0, false
	}
	return binary.BigEndian.Uint64(tail[5:]), true
}

// fecNeed is how many parity packets k data packets need at loss p.
func fecNeed(k int, p float64) int {
	for m := 1; m < fecM; m++ {
		n := k + m - 1
		term, sum := math.Pow(1-p, float64(n)), 0.0
		for i := range m {
			sum += term
			term *= float64(n-i) / float64(i+1) * p / (1 - p)
		}
		if p*(1-sum) <= fecTarget {
			return m
		}
	}
	return fecM
}

// codecs by data and parity packets; made once, safe for concurrent use.
var codecs [fecK + 1][fecM + 1]struct {
	once sync.Once
	e    reedsolomon.Encoder
}

func codec(k, m int) reedsolomon.Encoder {
	c := &codecs[k][m]
	c.once.Do(func() {
		c.e, _ = reedsolomon.New(k, m, reedsolomon.WithMaxGoroutines(1), reedsolomon.WithInversionCache(false))
	})
	return c.e
}

// A shard is the inner packet without what both sides know or can compute of
// its IPv4 header, so a parity packet is never longer than the longest packet
// of its group: tos(1) length(2) id(2) fragment(2) ttl(1), then from byte 20.
const shardSave = 12

func toShard(dst, b []byte) int {
	dst[0] = b[1]
	copy(dst[1:7], b[2:8])
	dst[7] = b[8]
	return 8 + copy(dst[8:], b[20:])
}

// fromShard is the packet of a rebuilt shard from src to dst, nil if it is none.
func fromShard(s []byte, src, dst [4]byte) []byte {
	n := int(binary.BigEndian.Uint16(s[1:]))
	if n < 40 || n-shardSave > len(s) {
		return nil
	}
	b := make([]byte, n)
	b[0], b[1], b[8], b[9] = 0x45, s[0], s[7], 6
	copy(b[2:8], s[1:7])
	copy(b[12:], src[:])
	copy(b[16:], dst[:])
	copy(b[20:], s[8:])
	sum := uint32(0)
	for i := 0; i < 20; i += 2 {
		sum += uint32(binary.BigEndian.Uint16(b[i:]))
	}
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(b[10:], ^uint16(sum))
	return b
}

// fecCtl decides, for what this side sends. said and loss are for any
// goroutine; the rest is under mu.
type fecCtl struct {
	peer atomic.Bool   // it understands repair
	loss atomic.Uint64 // float64 bits; 0: off

	mu             sync.Mutex
	have           bool
	top, raw, got  uint64 // at the start of the reading
	at             time.Time
	away           uint64
	p              float64 // smoothed
	now            float64 // last reading
	high, useless  int
	low            time.Time // below fecOffAt since
	sulkTo         time.Time
	sulk           time.Duration
	onAt           time.Time     // of repair, or when it last was of no use
	base, rtt      time.Duration // shortest round trip of the session, of the reading
	Turns, GivenUp uint64

	few struct { // evidence of a path with little traffic
		have          bool
		top, raw, far uint64 // at its start
		lost          uint64 // as of the last pong
		seen          int
		at            time.Time
	}
	awayAll, out uint64
	kept         float64 // the loss when the last session ended or repair was last on
	keptAt       time.Time
	up           bool // on for a loss that is there; else off, or ready for the next burst
	burst        fecBursts
	met          time.Time // the peer of this session said it understands
	looks        int
}

// meet: the peer understands repair.
func (c *fecCtl) meet(now time.Time) {
	if c.peer.Load() {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.met, c.looks = now, 0
	if c.kept > 0 && now.Sub(c.keptAt) < fecKeep && !now.Before(c.sulkTo) {
		c.p = c.kept
		c.turnOn()
	}
	c.store(now)
	c.peer.Store(true)
}

// look: a ping is wanted now, to learn soon what the path loses.
func (c *fecCtl) look(now time.Time) bool {
	if !c.peer.Load() || c.rate() >= fecOnAt {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.burst.look(now, c.rate() > 0) {
		return true
	}
	if now.Sub(c.met) > fecLook || c.looks >= fecLookN {
		return false
	}
	c.looks++
	return true
}

// turnOn for the loss p; under mu.
func (c *fecCtl) turnOn() {
	c.high, c.useless, c.low, c.few.have = 0, 0, time.Time{}, false
	c.Turns++
	c.onAt = time.Time{}
	c.up = true
	c.loss.Store(math.Float64bits(min(max(c.p, fecOnAt), 0.3)))
}

// store makes the decision known; under mu.
func (c *fecCtl) store(now time.Time) {
	p := 0.0
	if c.up {
		p = min(max(c.p, fecOnAt), 0.3)
	} else if c.burst.ready(now) && !c.burst.queue && !now.Before(c.sulkTo) {
		p = fecReady
	}
	c.loss.Store(math.Float64bits(p))
}

// little is heard for a path with little traffic; under mu, repair off.
func (c *fecCtl) little(now time.Time, top, raw uint64) {
	w := &c.few
	if !w.have || top < w.top || raw < w.raw || top-w.top > fecFewOf {
		w.have, w.top, w.raw, w.far, w.lost, w.seen, w.at = true, top, raw, c.awayAll, 0, 0, now
		return
	}
	n := top - w.top
	lost := n - min(n, raw-w.raw+c.awayAll-w.far+c.out)
	if lost > w.lost {
		w.seen++
	}
	w.lost = lost
	secs := now.Sub(w.at).Seconds()
	if now.Sub(c.burst.ping) > fecQuicker { // the pings are not close enough together to see less than a second
		secs = max(1, secs)
	}
	if lost >= fecFew && w.seen >= fecSeen && float64(lost) >= 3*fecOnAt*float64(n) &&
		float64(n) <= fecSlow*secs && !now.Before(c.sulkTo) {
		c.p = float64(lost) / float64(n)
		c.turnOn()
		c.burst.begins(now)
	}
}

func (c *fecCtl) rate() float64 { return math.Float64frombits(c.loss.Load()) }

func (c *fecCtl) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.up {
		c.kept, c.keptAt = c.p, time.Now()
	}
	c.up = false
	c.burst.reset()
	c.few.have = false
	c.base, c.rtt = 0, 0
	c.peer.Store(false)
	c.loss.Store(0)
	c.have, c.p, c.now, c.high, c.useless, c.low, c.away = false, 0, 0, 0, 0, time.Time{}, 0
}

// spare: n pings were lost on ways not in use; of out others there it is not
// known yet, and the peer has not counted them either.
func (c *fecCtl) spare(n, out uint64) {
	c.mu.Lock()
	c.away += n
	c.awayAll += n
	c.out = out
	c.mu.Unlock()
}

// heard takes a pong, rtt after its ping: of the packets up to top the peer
// got raw by themselves and got with repair.
func (c *fecCtl) heard(now time.Time, rtt time.Duration, top, raw, got uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.base == 0 || rtt < c.base {
		c.base = rtt
	}
	if c.rtt == 0 || rtt < c.rtt {
		c.rtt = rtt
	}
	if fecBurstOn {
		c.quick(now, rtt, top, raw)
		defer c.store(now)
	}
	if !c.up {
		c.little(now, top, raw)
	}
	if !c.have {
		c.have, c.top, c.raw, c.got, c.at = true, top, raw, got, now
		return
	}
	need := uint64(fecReadN)
	if now.Sub(c.at) > 20*time.Second { // an idle path: pings only
		need /= 3
	}
	if top < c.top+need || raw < c.raw || got < c.got || now.Sub(c.at) < time.Second {
		return
	}
	n := float64(top - c.top)
	lost := max(0, n-float64(raw-c.raw)-float64(c.away+c.out))
	left := max(0, n-float64(got-c.got)-float64(c.away+c.out))
	c.top, c.raw, c.got, c.at, c.away = top, raw, got, now, 0
	c.now = lost / n
	queued := c.rtt > c.base+fecQueued
	c.rtt = 0
	c.burst.queue = queued
	needOn, needOff := 3, 5
	if queued {
		needOn, needOff = fecQueueOn, fecQueueOff
	}
	if c.p == 0 || c.now > c.p {
		c.p += (c.now - c.p) / 2
	} else {
		c.p += (c.now - c.p) / 4
	}
	if !c.up {
		if c.now < fecOnAt {
			c.high = 0
			return
		}
		if c.high++; c.high < needOn || now.Before(c.sulkTo) {
			return
		}
		c.p = max(c.p, c.now)
		c.turnOn()
		if fecBurstOn && !queued {
			if _, _, _, late := c.burst.over(fecQuicker, c.base+fecQueued); !late {
				c.burst.begins(now)
			}
		}
	} else {
		if c.p >= fecOffAt {
			c.low = time.Time{}
		} else if c.low.IsZero() {
			c.low = now
		}
		if c.onAt.IsZero() {
			c.onAt = now
		}
		if left > fecUseless*lost && c.now >= fecOnAt {
			c.useless++
			c.onAt = now
		} else {
			c.useless = 0
			if now.Sub(c.onAt) > fecSulk { // it does help
				c.sulk = 0
			}
		}
		if c.useless >= needOff {
			c.sulk = min(max(fecSulk, 2*c.sulk), 15*time.Minute)
			c.sulkTo = now.Add(c.sulk)
			c.GivenUp++
		}
		if c.useless >= needOff || !c.low.IsZero() && now.Sub(c.low) >= fecRest {
			c.high, c.kept = 0, 0
			c.up = false
		}
	}
	c.store(now)
}

// fecCopied is a light packet that goes again.
type fecCopied struct {
	at  time.Time
	p   *pkt
	ctr uint64
}

type fecGroup struct {
	base  uint64
	bits  uint64
	n     int
	size  int // longest shard
	till  time.Time
	shard [fecK + fecM][]byte // from one array
	lens  [fecK]int
}

// fecTx is the sending side; send loop only.
type fecTx struct {
	l      *link
	p      float64
	need   [fecK + 1]uint8
	ready  bool        // only ready for a burst: a smaller budget, light packets first
	g      [2]fecGroup // 0: bare acks and what the budget leaves of the light ones
	wait   [2][]fecCopied
	tokens float64
	last   time.Time
	out    [][]byte // sealed
	room   []*pkt   // of out
}

// turn follows the decision; it reports whether anything is to be done.
func (t *fecTx) turn(now time.Time) bool {
	p := t.l.fec.rate()
	if p == t.p {
		return p != 0
	}
	if p == 0 {
		t.drop()
	} else {
		for k := 1; k <= fecK; k++ {
			t.need[k] = uint8(fecNeed(k, p))
		}
		ready := p < fecOnAt
		if t.ready && !ready {
			t.tokens = max(t.tokens, fecBurst/2)
		}
		t.ready = ready
		if t.p == 0 {
			t.tokens, t.last = fecBurst, now
			for i := range t.g {
				all := make([]byte, (fecK+fecM)*fecShard)
				for j := range t.g[i].shard {
					t.g[i].shard[j] = all[j*fecShard:][:fecShard:fecShard]
				}
			}
		}
	}
	t.p = p
	return p != 0
}

func (t *fecTx) drop() {
	for i := range t.wait {
		for _, c := range t.wait[i] {
			pktPool.Put(c.p)
		}
		t.wait[i] = nil
	}
	t.g = [2]fecGroup{}
}

// pay takes n bytes from the budget if at least rest stay in it: when it runs
// low, second copies go first, then light packets share parity instead.
func (t *fecTx) pay(n, rest int, now time.Time) bool {
	floor := float64(fecFloor)
	if t.ready {
		floor = fecReadyFloor
	}
	t.tokens = min(fecBurst, t.tokens+now.Sub(t.last).Seconds()*floor)
	t.last = now
	if t.tokens < float64(n+rest) {
		return false
	}
	t.tokens -= float64(n)
	return true
}

// note takes the inner packet b before it is sealed under counter ctr.
func (t *fecTx) note(b []byte, ctr uint64, now time.Time) {
	share, hold, rest := fecShare, fecHold, fecBurst/4
	if t.ready {
		share, hold, rest = fecReadyShare, fecReadyHold, 0
	}
	t.tokens = min(fecBurst, t.tokens+float64(len(b)+overhead+t.l.p.outerIPUDPSize)*share)
	if b[0] != 0x45 { // options: never seen from Linux's TCP
		return
	}
	i := 1
	if len(b) <= fecSmall {
		i = 0
		if len(b) > 20+int(b[32]>>4)*4 || b[33]&7 != 0 { // data, SYN, FIN, RST
			if len(t.wait[0]) < fecWait && t.pay(len(b)+overhead+t.l.p.outerIPUDPSize, rest, now) {
				p := pktPool.Get().(*pkt)
				p.n = copy(p.buf[nonceLen+hdrLen:], b)
				t.wait[0] = append(t.wait[0], fecCopied{now.Add(fecCopy), p, ctr})
				return
			}
		}
	}
	g := &t.g[i]
	if g.n > 0 && ctr-g.base >= fecSpan {
		t.close(g, now)
	}
	if g.n == 0 {
		g.base, g.bits, g.size, g.till = ctr, 0, 0, now.Add(hold)
	}
	g.bits |= 1 << (ctr - g.base)
	n := toShard(g.shard[g.n], b)
	g.lens[g.n], g.size = n, max(g.size, n)
	if g.n++; g.n == fecK {
		t.close(g, now)
	}
}

// close makes the group's parity packets and starts a new group.
func (t *fecTx) close(g *fecGroup, now time.Time) {
	k, m := g.n, int(t.need[g.n])
	g.n = 0
	size := fecHead + g.size + overhead + t.l.p.outerIPUDPSize
	rest := 0
	if t.ready {
		rest = fecBurst / 4
	}
	for m > 0 && !t.pay(m*size, rest, now) {
		m--
	}
	e := t.l.cur.Load()
	if m == 0 || e == nil {
		return
	}
	var sh [fecK + fecM][]byte
	for i := range k {
		clear(g.shard[i][g.lens[i]:max(g.size, g.lens[i])])
		sh[i] = g.shard[i][:g.size]
	}
	ps := make([]*pkt, m)
	for i := range m {
		ps[i] = pktPool.Get().(*pkt)
		b := ps[i].buf[nonceLen+hdrLen:]
		binary.BigEndian.PutUint64(b, g.bits)
		b[8] = byte(i<<4 | m)
		ps[i].n = fecHead + g.size
		sh[k+i] = b[fecHead:][:g.size]
	}
	if c := codec(k, m); c == nil || c.Encode(sh[:k+m]) != nil {
		for _, p := range ps {
			pktPool.Put(p)
		}
		return
	}
	for _, p := range ps {
		t.seal(p, e, tParity, g.base, now)
		t.l.c.FecParity.Add(1)
	}
}

func (t *fecTx) seal(p *pkt, e *epoch, typ byte, ctr uint64, now time.Time) {
	crand.Read(p.buf[:nonceLen])
	t.l.mark(p.buf[:])
	pad := padFor(p.n, max(0, int(t.l.sendMTU.Load())-p.n))
	t.out = append(t.out, seal(e.tx, p.buf[:], typ, p.n, pad, ctr, t.l.ms(now), e.txAAD))
	t.room = append(t.room, p)
}

// due seals what the time has come for; t.out then has all there is to send.
func (t *fecTx) due(now time.Time) {
	for i := range t.g {
		if g := &t.g[i]; g.n > 0 && !now.Before(g.till) {
			t.close(g, now)
		}
	}
	e := t.l.cur.Load()
	for i := range t.wait {
		n := 0
		for _, c := range t.wait[i] {
			if now.Before(c.at) {
				break
			}
			n++
			if e == nil {
				pktPool.Put(c.p)
				continue
			}
			if i == 0 && t.p > 0.05 && t.pay(c.p.n+overhead+t.l.p.outerIPUDPSize, fecBurst/2, now) {
				p := pktPool.Get().(*pkt)
				p.n = copy(p.buf[nonceLen+hdrLen:], c.p.inner())
				t.wait[1] = append(t.wait[1], fecCopied{c.at.Add(fecCopy2 - fecCopy), p, c.ctr})
			}
			t.seal(c.p, e, tData|copyFlag, c.ctr, now)
			t.l.c.FecCopies.Add(1)
		}
		if n > 0 {
			k := copy(t.wait[i], t.wait[i][n:])
			clear(t.wait[i][k:])
			t.wait[i] = t.wait[i][:k]
		}
	}
}

// next is when due has something to do, zero: nothing waits.
func (t *fecTx) next() (at time.Time) {
	for i := range t.g {
		if g := &t.g[i]; g.n > 0 && (at.IsZero() || g.till.Before(at)) {
			at = g.till
		}
		if w := t.wait[i]; len(w) > 0 && (at.IsZero() || w[0].at.Before(at)) {
			at = w[0].at
		}
	}
	return
}

// sent gives the buffers of out back.
func (t *fecTx) sent() {
	for _, p := range t.room {
		pktPool.Put(p)
	}
	clear(t.room)
	t.out, t.room = t.out[:0], t.room[:0]
}

// fecRx is the receiving side; receive goroutine only. It keeps packets only
// while parity comes.
type fecRx struct {
	on    bool
	last  time.Time // parity came
	ring  []fecKept
	gs    [fecGroups]fecGot
	at    int
	open  int // groups that wait for more
	fixed [1024]uint64
	out   [][]byte // rebuilt, for the TUN
}

type fecKept struct {
	ctr uint64
	n   int
	b   []byte
}

type fecGot struct {
	base, bits uint64
	m, size    int
	n          int // parity packets here
	till       time.Time
	par        [fecM][]byte
}

// keep notes the inner packet b that came under counter ctr. What it makes
// rebuildable is in out.
func (x *fecRx) keep(l *link, b []byte, ctr uint64, now time.Time) {
	if now.Sub(x.last) > fecForget {
		*x = fecRx{fixed: x.fixed, out: x.out}
		return
	}
	if b[0] != 0x45 {
		return
	}
	s := &x.ring[ctr%fecRing]
	if s.b == nil {
		s.b = make([]byte, fecShard)
	}
	s.n = toShard(s.b, b)
	s.ctr = ctr
	if x.open == 0 {
		return
	}
	for i := range x.gs {
		if g := &x.gs[i]; g.n > 0 && ctr-g.base < fecSpan && g.bits>>(ctr-g.base)&1 != 0 {
			x.try(l, g, now)
		}
	}
}

func (x *fecRx) close(g *fecGot) {
	if g.n > 0 {
		x.open--
	}
	g.n = 0
	clear(g.par[:])
}

// parity takes a parity packet.
func (x *fecRx) parity(l *link, f frame, now time.Time) {
	if len(f.body) < fecHead+8 || len(f.body) > fecHead+fecShard {
		return
	}
	set, i, m, sh := binary.BigEndian.Uint64(f.body), int(f.body[8]>>4), int(f.body[8]&15), f.body[fecHead:]
	if k := bits.OnesCount64(set); set&1 == 0 || k > fecK || m < 1 || m > fecM || i >= m || f.ctr == 0 || f.ctr+fecRing/2 < l.win.top || f.ctr > l.win.top+windowBits/2 {
		return
	}
	if !x.on {
		x.on, x.ring = true, make([]fecKept, fecRing)
	}
	x.last = now
	var g *fecGot
	for j := range x.gs {
		if x.gs[j].base == f.ctr {
			g = &x.gs[j]
			break
		}
	}
	if g == nil {
		for j := range x.gs { // what can no longer be rebuilt
			if o := &x.gs[j]; o.n > 0 && now.After(o.till) {
				x.close(o)
			}
		}
		g = &x.gs[x.at]
		x.at = (x.at + 1) % fecGroups
		x.close(g)
		*g = fecGot{base: f.ctr, bits: set, m: m, size: len(sh), till: now.Add(100 * time.Millisecond)}
	} else if g.m == 0 || g.bits != set || g.m != m || g.size != len(sh) || g.par[i] != nil {
		return // done with, or a repeat
	}
	g.par[i] = append([]byte(nil), sh...)
	if g.n++; g.n == 1 {
		x.open++
	}
	x.try(l, g, now)
}

// try rebuilds what the group lacks if it can.
func (x *fecRx) try(l *link, g *fecGot, now time.Time) {
	var sh [fecK + fecM][]byte
	var ctrs [fecK]uint64
	k, miss := 0, 0
	for b := g.bits; b != 0; b &= b - 1 {
		c := g.base + uint64(bits.TrailingZeros64(b))
		ctrs[k] = c
		if s := &x.ring[c%fecRing]; s.ctr == c && s.b != nil {
			if s.n > g.size {
				x.done(g)
				return
			}
			clear(s.b[s.n:g.size])
			sh[k] = s.b[:g.size]
		} else {
			miss++
		}
		k++
	}
	if miss > g.n {
		return
	}
	if miss > 0 {
		var want [fecK + fecM]bool
		for i := range k {
			want[i] = sh[i] == nil
		}
		copy(sh[k:], g.par[:g.m])
		if c := codec(k, g.m); c != nil && c.ReconstructSome(sh[:k+g.m], want[:k]) == nil {
			for i := range k {
				if want[i] && sh[i] != nil {
					x.rebuilt(l, sh[i], ctrs[i], now)
				}
			}
		}
	}
	x.done(g)
}

// done keeps the group's number, so that the rest of its parity is known.
func (x *fecRx) done(g *fecGot) {
	x.close(g)
	g.m = 0
}

func (x *fecRx) rebuilt(l *link, s []byte, ctr uint64, now time.Time) {
	b := fromShard(s, l.p.inPeer.As4(), l.p.inLoc.As4())
	if b == nil || !innerOK(b, l.p.inPeer, l.p.inLoc, l.p.Ports, l.p.Serve) || !l.win.ok(ctr) {
		return
	}
	x.repaired(l, ctr)
	l.c.FecRebuilt.Add(1)
	l.h.received(now, l.win.top)
	x.out = append(x.out, b)
	r := &x.ring[ctr%fecRing] // another group never has it, a repeat of this one may
	if r.b == nil {
		r.b = make([]byte, fecShard)
	}
	r.ctr, r.n = ctr, copy(r.b, s[:len(b)-shardSave])
}

// repaired: the packet ctr is here, but not by itself.
func (x *fecRx) repaired(l *link, ctr uint64) {
	x.fixed[ctr%uint64(len(x.fixed))] = ctr
	l.h.fixed.Add(1)
}

// late: the packet ctr itself was refused as a repeat. Was it only late?
func (x *fecRx) late(l *link, ctr uint64) bool {
	s := &x.fixed[ctr%uint64(len(x.fixed))]
	if ctr == 0 || *s != ctr {
		return false
	}
	*s = 0
	l.h.fixed.Add(^uint64(0))
	return true
}

func (x *fecRx) reset() { *x = fecRx{} }

// takeFixed is what the last handle calls rebuilt, for the TUN.
func (l *link) takeFixed(to [][]byte) [][]byte {
	if len(l.rep.out) > 0 {
		to = append(to, l.rep.out...)
		clear(l.rep.out)
		l.rep.out = l.rep.out[:0]
	}
	return to
}

// sayPad is a control packet's padding with fecSay in front, max at most.
func sayPad(pad, max int) int { return min(pad+fecSayLen, max) }

// sayAgain makes the control packet just built go again in a moment, when
// repair is on.
func (l *link) sayAgain(k *epoch, typ byte, body, tail []byte, pad int, ctr uint64, now time.Time) {
	if l.later == nil || l.fec.loss.Load() == 0 {
		return
	}
	b := l.controlAs(k.tx, typ|copyFlag, body, tail, pad, k.txAAD, ctr, now)
	l.later(b, fecCopy+mrand.N(fecCopy))
}
