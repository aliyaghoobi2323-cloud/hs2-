package tou

import (
	"encoding/binary"
	"math/bits"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_TOU_REVIVE (default on, 0 off; each side alone, no wire change): a
// carrier that comes back wakes the TCP connections inside it at once.
//
// While a leg is dead the kernel repeats the first unacknowledged segment of
// each connection ever more seldom (0.3, 0.9, 2.1, 4.5, 9.3, 18.9, 38 s). After
// a 10 s outage a link stood up to 9 s more, after a 20 s one it was given up
// (TCP_USER_TIMEOUT) a few hundred ms after the leg was back, and a download
// with its only copy there broke (stage 69: 2 of 100 per run of three cuts).
//
// Now, while no answer comes, the last such segment of each connection is
// noted, one each, and sent again with the first answer. The peer's ack ends
// the backoff and the kernel goes on by itself. A healthy carrier keeps and
// copies nothing: one atomic load per batch.
var reviveOn = os.Getenv("HS2_TOU_REVIVE") != "0"

// HS2_TOU_REVIVE_FRESH (default on, 0 off; each side alone, no wire change):
// what is sent again carries the connection's newest ack, and no old echo.
//
// The copy noted is the kernel's last timeout, up to 19 s old, and so is its
// ack number. If the peer's own copies came first, its connection has had
// newer acks by then: Linux takes the data but, the ack being an old one,
// leaves the timestamp it echoes as it was before the cut. The ack of the
// copy then echoes a time from before the cut; the sender reads it as "the
// timeout was spurious", takes back every loss mark, and has a round trip
// sample as long as the cut. It waits for answers to segments that are gone,
// its timer at 21 s, nothing sent again, until the link's keepalive (24 s) or
// TCP_USER_TIMEOUT (20 s) ends the link and with it the downloads on it
// (stage 71: most of the downloads still broken in the lab after stage 69).
var reviveFresh = os.Getenv("HS2_TOU_REVIVE_FRESH") != "0"

// HS2_L93_REVIVE_ECHO (default on, 0 off; each side alone, no wire change): an
// answer that echoes a clock from before the silence echoes the clock of one
// round trip ago instead, as if it answered what was just sent again.
//
// An old echo still comes after HS2_TOU_REVIVE_FRESH (stage 93):
//   - newer acks left the queue while the answer came in, or took a faster
//     way: to the peer the copy's ack is an old one again, and it keeps the
//     clock of before the cut (srtt 82 ms to 2442, timer 21 s, 370 segments
//     lost and none sent again for 6 to 15 s);
//   - both ways were cut: the peer had the first segments, only its acks were
//     lost. A copy of what it has does not move its clock either.
//
// What the peer echoes is not ours to change, but every answer passes here.
// With a round trip that is true the kernel undoes nothing for the clock's
// sake, ends its backoff, and where it does wait its timer is 0.3 s, not 9 to
// 21 s. No echo at all is not enough: then the backoff stays.
var reviveEcho = os.Getenv("HS2_L93_REVIVE_ECHO") != "0"

const (
	reviveEchoFor = 30 * time.Second // after the answer, or until the peer echoes a later clock

	reviveAfter = 600 * time.Millisecond // no answer for this long, over the round trip
	revivePings = 3                      // ... and this many pings in vain
	reviveKeep  = 30 * time.Second       // older: its TCP gave up
	reviveMax   = 2048                   // connections
	reviveFor   = 40 * time.Second       // ping faster this long, if there is something to send again
)

type revHead struct {
	seq uint32
	at  time.Time
	b   []byte
	c   revClock
}

// revClock: a connection's own clock (TSval, in ms) was ts at the time at, in
// the silence. ts 0: it has none.
type revClock struct {
	ts uint32
	at time.Time
}

type revive struct {
	on    atomic.Bool
	watch atomic.Bool         // echo has work
	was   map[uint32]revClock // after the answer: by the two ports
	till  time.Time           // was ends
	mu    sync.Mutex
	since time.Time
	heads map[uint32]revHead // by the two ports
	next  time.Time          // ping loop only
}

// look (ping loop): is the peer silent to our pings? due: ping now, the leg
// may be back.
func (l *link) lookRevive(now time.Time) (due bool) {
	if !reviveOn {
		return false
	}
	v, h := &l.rev, &l.h
	h.mu.Lock()
	dead := !h.lastPong.IsZero() && h.unans >= revivePings && now.Sub(h.unansAt) > reviveAfter+h.rtt
	h.mu.Unlock()
	if dead && !v.on.Load() {
		v.mu.Lock()
		v.since, v.heads = now, map[uint32]revHead{}
		v.on.Store(true)
		v.mu.Unlock()
	}
	if !v.on.Load() || now.Before(v.next) {
		return false
	}
	v.next = now.Add(between(100*time.Millisecond, 200*time.Millisecond))
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.heads) > 0 && now.Sub(v.since) < reviveFor
}

// note (send loop, v.on): the inner packet b goes out into the silence.
func (v *revive) note(b []byte, now time.Time) {
	if len(b) < 40 || b[0]>>4 != 4 {
		return
	}
	ihl := int(b[0]&15) * 4
	if len(b) < ihl+20 {
		return
	}
	t := b[ihl:]
	const fin, syn, rst = 1, 2, 4
	if reviveFresh && t[13]&(syn|rst) == 0 {
		v.fresher(binary.BigEndian.Uint32(t), t)
	}
	if t[13]&rst == 0 && t[13]&(syn|fin) == 0 && len(t) <= int(t[12]>>4)*4 {
		return // a bare ack
	}
	k, seq := binary.BigEndian.Uint32(t), binary.BigEndian.Uint32(t[4:])
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.on.Load() {
		return
	}
	o, had := v.heads[k]
	switch {
	case t[13]&rst != 0:
		delete(v.heads, k)
		return
	case had && t[13]&syn == 0 && int32(seq-o.seq) > 0 && now.Sub(o.at) < reviveKeep:
		return // later data: the first segment missing is what the peer waits for
	case !had && len(v.heads) >= reviveMax:
		return
	}
	c := o.c
	if !had || t[13]&syn != 0 {
		c = revClock{at: now}
		if o := tcpOpt(t, 8); len(o) == 10 {
			c.ts = binary.BigEndian.Uint32(o[2:])
		}
		delete(v.was, k) // this silence counts now
	}
	v.heads[k] = revHead{seq: seq, at: now, b: append(o.b[:0], b...), c: c}
	v.watch.Store(reviveEcho)
}

// echo (receive goroutine, v.watch): in goes to the TUN; an echo from before
// the silence becomes the clock of one round trip ago.
func (v *revive) echo(in [][]byte, now time.Time, rtt time.Duration) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.on.Load() && (len(v.was) == 0 || now.After(v.till)) {
		v.was = nil
		v.watch.Store(false)
		return
	}
	for _, b := range in {
		if len(b) < 40 || b[0]>>4 != 4 {
			continue
		}
		ihl := int(b[0]&15) * 4
		if len(b) < ihl+20 {
			continue
		}
		t := b[ihl:]
		k := bits.RotateLeft32(binary.BigEndian.Uint32(t), 16)
		c, after := v.was[k]
		if !after {
			c = v.heads[k].c
		}
		if c.ts == 0 {
			continue
		}
		if t[13]&6 != 0 { // SYN, RST: another connection, or none
			delete(v.was, k)
			continue
		}
		o := tcpOpt(t, 8)
		if len(o) != 10 {
			continue
		}
		e := binary.BigEndian.Uint32(o[6:])
		if e == 0 {
			continue
		}
		if int32(e-c.ts) >= 0 {
			delete(v.was, k) // the peer's clock for us is a new one
			continue
		}
		// 2 ms: the packet waited that long at most before it was noted, and
		// no round trip may look shorter than it is
		n := c.ts + uint32(max(0, (now.Sub(c.at)-rtt).Milliseconds()-2))
		binary.BigEndian.PutUint32(o[6:], n)
		if (cap(t)-cap(o))&1 != 0 { // at an odd place its bytes count swapped
			e, n = bits.ReverseBytes32(e), bits.ReverseBytes32(n)
		}
		sum := uint32(^binary.BigEndian.Uint16(t[16:])) + uint32(^uint16(e>>16)) + uint32(^uint16(e)) + n>>16 + n&0xffff // RFC 1624
		sum = sum&0xffff + sum>>16
		sum = sum&0xffff + sum>>16
		binary.BigEndian.PutUint16(t[16:], ^uint16(sum))
	}
}

// fresher: t is a newer segment of the connection k; the copy kept of it, if
// any, takes over its ack, window and clock.
func (v *revive) fresher(k uint32, t []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.heads[k]
	if !ok {
		return
	}
	o := h.b[int(h.b[0]&15)*4:]
	if o[13]&2 != 0 || int32(binary.BigEndian.Uint32(t[8:])-binary.BigEndian.Uint32(o[8:])) < 0 {
		return
	}
	copy(o[8:12], t[8:12])
	copy(o[14:16], t[14:16])
	if a, b := tcpOpt(o, 8), tcpOpt(t, 8); len(a) == 10 && len(b) == 10 {
		copy(a[2:6], b[2:6])
	}
}

// unecho readies a copy (not a SYN) to be sent again: no timestamp echo (0:
// none, Linux takes no sample from it and undoes nothing), no SACK blocks
// (below the new ack they would read as duplicates), a right checksum.
func unecho(b []byte) {
	t := b[int(b[0]&15)*4:]
	if t[13]&2 != 0 {
		return
	}
	if o := tcpOpt(t, 8); len(o) == 10 {
		clear(o[6:])
	}
	for o := tcpOpt(t, 5); o != nil; o = tcpOpt(t, 5) {
		for i := range o {
			o[i] = 1
		}
	}
	clear(t[16:18])
	sum := uint32(6 + len(t))
	add := func(b []byte) {
		for ; len(b) > 1; b = b[2:] {
			sum += uint32(b[0])<<8 | uint32(b[1])
		}
		if len(b) > 0 {
			sum += uint32(b[0]) << 8
		}
	}
	add(b[12:20])
	add(t)
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	binary.BigEndian.PutUint16(t[16:], ^uint16(sum))
}

// tcpOpt is the option kind in the TCP header t, its two first bytes
// included; nil: not there.
func tcpOpt(t []byte, kind byte) []byte {
	o := t[20:max(20, min(int(t[12]>>4)*4, len(t)))]
	for len(o) > 0 && o[0] != 0 {
		if o[0] == 1 {
			o = o[1:]
			continue
		}
		if len(o) < 2 || o[1] < 2 || int(o[1]) > len(o) {
			return nil
		}
		if o[0] == kind {
			return o[:o[1]]
		}
		o = o[o[1]:]
	}
	return nil
}

// answered (receive goroutine): an answer came. It returns what to send again.
func (v *revive) answered(now time.Time) (out []*pkt) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !v.on.Load() {
		return nil
	}
	v.on.Store(false)
	if reviveEcho {
		if v.was == nil || now.After(v.till) {
			v.was = make(map[uint32]revClock, len(v.heads))
		}
		v.till = now.Add(reviveEchoFor)
	}
	for k, h := range v.heads {
		if reviveEcho && h.c.ts != 0 && len(v.was) < 2*reviveMax {
			v.was[k] = h.c
		}
		if now.Sub(h.at) > reviveKeep {
			continue
		}
		p := pktPool.Get().(*pkt)
		if reviveFresh {
			unecho(h.b)
		}
		p.n = copy(p.buf[nonceLen+hdrLen:], h.b)
		out = append(out, p)
	}
	v.heads = nil
	return out
}
