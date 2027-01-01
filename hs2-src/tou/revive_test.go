package tou

import (
	"bytes"
	"encoding/binary"
	"testing"
	"time"
)

func revSeg(sport uint16, seq uint32, flags byte, n int) []byte {
	b := tcpPkt("10.77.0.1", "10.77.0.2", sport, 443, 40+n)
	binary.BigEndian.PutUint32(b[24:], seq)
	b[33] = flags
	return b
}

// An outage: nothing is kept before it, the first missing segment of each
// connection during it, and the first answer sends just those again, once.
func TestRevive(t *testing.T) {
	i, r := pair(t, false)
	var got []*pkt
	i.again = func(ps []*pkt) { got = append(got, ps...) }
	now := time.Now()
	answer := func(now time.Time) {
		m := i.ping(false, now)
		_, rep := r.handle(m, i.p.local, now)
		if _, rep = i.handle(rep, r.p.local, now.Add(80*time.Millisecond)); rep != nil {
			t.Fatal("answer to an answer")
		}
	}
	answer(now)
	if i.lookRevive(now.Add(time.Second)) || i.rev.on.Load() {
		t.Fatal("on without a ping in vain")
	}
	for k := range 4 { // lost
		now = now.Add(300 * time.Millisecond)
		i.ping(false, now)
		if on := i.rev.on.Load(); on {
			t.Fatal("on after", k)
		}
	}
	if i.lookRevive(now) || !i.rev.on.Load() {
		t.Fatal("not on, or a fast ping with nothing to send again")
	}
	head, syn := revSeg(1000, 5000, 0x10, 900), revSeg(1001, 77, 2, 0)
	i.rev.note(revSeg(1000, 9000, 0x10, 900), now) // the tail, before the timeout
	i.rev.note(head, now)
	i.rev.note(revSeg(1000, 7000, 0x10, 900), now)
	i.rev.note(revSeg(1002, 1, 0x10, 0), now) // a bare ack
	i.rev.note(syn, now)
	i.rev.note(revSeg(1003, 1, 0x10, 10), now)
	i.rev.note(revSeg(1003, 11, 4, 0), now) // reset: gone
	if !i.lookRevive(now.Add(time.Second)) || i.lookRevive(now.Add(time.Second+50*time.Millisecond)) {
		t.Fatal("pings while there is something to send again: every 100 to 200 ms")
	}
	now = now.Add(5 * time.Second)
	answer(now)
	if len(got) != 2 || i.rev.on.Load() || i.c.Revived.Load() != 2 {
		t.Fatal("sent again:", len(got), i.rev.on.Load())
	}
	for _, p := range got {
		if !bytes.Equal(noSum(p.inner()), noSum(head)) && !bytes.Equal(p.inner(), syn) {
			t.Fatalf("not the first missing segment: % x", p.inner()[:40])
		}
	}
	answer(now.Add(time.Second))
	if len(got) != 2 {
		t.Fatal("sent again twice")
	}
}

// What TCP gave up long ago stays away; the number kept is bounded.
func TestReviveBounds(t *testing.T) {
	i, _ := pair(t, false)
	now := time.Now()
	v := &i.rev
	v.heads, v.since = map[uint32]revHead{}, now
	v.on.Store(true)
	for k := range reviveMax + 50 {
		v.note(revSeg(uint16(k), 1, 0x10, 100), now)
	}
	if len(v.heads) != reviveMax {
		t.Fatal(len(v.heads))
	}
	v.note(revSeg(7, 1, 0x10, 100), now.Add(reviveKeep))
	if out := v.answered(now.Add(reviveKeep + time.Second)); len(out) != 1 {
		t.Fatal(len(out))
	}
	if v.note(revSeg(8, 1, 0x10, 100), now); v.heads != nil {
		t.Fatal("kept while healthy")
	}
}

func noSum(b []byte) []byte {
	b = bytes.Clone(b)
	clear(b[36:38])
	return b
}

// The copy takes the newest ack, window and clock of its connection, drops
// the echo and the SACK blocks, and its checksum is right (stage 71).
func TestReviveFresh(t *testing.T) {
	seg := func(seq, ack uint32, win uint16, val, ecr uint32, n int) []byte {
		b := append(revSeg(1000, seq, 0x10, 0), make([]byte, 24+n)...)
		b[2], b[3] = byte(len(b)>>8), byte(len(b))
		b[32] = (20 + 24) / 4 << 4
		binary.BigEndian.PutUint32(b[28:], ack)
		binary.BigEndian.PutUint16(b[34:], win)
		copy(b[40:], []byte{1, 1, 8, 10})
		binary.BigEndian.PutUint32(b[44:], val)
		binary.BigEndian.PutUint32(b[48:], ecr)
		copy(b[52:], []byte{1, 1, 5, 10, 0, 0, 1, 0, 0, 0, 2, 0})
		for i := range n {
			b[64+i] = byte(i)
		}
		return b
	}
	now := time.Now()
	run := func(ps ...[]byte) []byte {
		v := &revive{heads: map[uint32]revHead{}}
		v.on.Store(true)
		for _, p := range ps {
			v.note(p, now)
		}
		out := v.answered(now)
		if len(out) != 1 {
			t.Fatal(len(out))
		}
		return out[0].inner()
	}
	head, old := seg(5000, 100, 7, 10, 3, 501), seg(9000, 90, 9, 99, 3, 0)
	b := run(head, seg(9000, 300, 8, 20, 3, 0), old)
	if binary.BigEndian.Uint32(b[24:]) != 5000 || binary.BigEndian.Uint32(b[28:]) != 300 || b[35] != 8 ||
		binary.BigEndian.Uint32(b[44:]) != 20 || binary.BigEndian.Uint32(b[48:]) != 0 ||
		!bytes.Equal(b[54:64], bytes.Repeat([]byte{1}, 10)) || !bytes.Equal(b[64:], head[64:]) {
		t.Fatalf("% x", b[:64])
	}
	sum := uint32(6 + len(b) - 20)
	for i := 12; i < len(b); i += 2 {
		sum += uint32(b[i]) << 8
		if i+1 < len(b) {
			sum += uint32(b[i+1])
		}
	}
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	if sum != 0xffff {
		t.Fatalf("checksum %x", sum)
	}
	reviveFresh = false
	defer func() { reviveFresh = true }()
	if b := run(head, seg(9000, 300, 8, 20, 3, 0)); !bytes.Equal(b, head) {
		t.Fatal("changed with the key off")
	}
}

// An answer that echoes a clock from before the silence echoes the one of a
// round trip ago, until the peer echoes a later one (stage 93).
func TestReviveEcho(t *testing.T) {
	seg := func(sport, dport uint16, flags byte, pad int, val, ecr uint32) []byte {
		b := append(revSeg(sport, 5000, flags, 0), make([]byte, 12+5)...)
		b[2], b[3] = byte(len(b)>>8), byte(len(b))
		binary.BigEndian.PutUint16(b[22:], dport)
		b[32] = (20 + 12) / 4 << 4
		for i := range 2 {
			b[40+i] = 1
		}
		o := b[40+pad:]
		o[0], o[1] = 8, 10
		binary.BigEndian.PutUint32(o[2:], val)
		binary.BigEndian.PutUint32(o[6:], ecr)
		clear(b[36:38])
		binary.BigEndian.PutUint16(b[36:], ^revSum(b))
		return b
	}
	now := time.Now()
	v := &revive{heads: map[uint32]revHead{}}
	v.on.Store(true)
	v.note(seg(1000, 443, 0x10, 2, 0xfffffff0, 7), now) // the clock wraps in the silence
	v.note(seg(1000, 443, 0x10, 2, 50, 7), now.Add(time.Second))
	v.note(seg(1001, 443, 0x10, 2, 900, 7), now)
	if !v.watch.Load() {
		t.Fatal("no watch in the silence")
	}
	if len(v.answered(now)) != 2 {
		t.Fatal("copies")
	}
	in := func(b []byte, now time.Time) uint32 {
		o := tcpOpt(b[20:], 8)
		was := bytes.Clone(b)
		v.echo([][]byte{b}, now, 80*time.Millisecond)
		if s := revSum(b); s != 0xffff {
			t.Fatalf("checksum %x", s)
		}
		e := binary.BigEndian.Uint32(o[6:])
		clear(o[6:])
		clear(tcpOpt(was[20:], 8)[6:])
		if !bytes.Equal(noSum(b), noSum(was)) {
			t.Fatal("more than the echo changed")
		}
		return e
	}
	for pad := range 3 { // also at an odd place
		if e := in(seg(443, 1000, 0x10, pad, 3, 0xabcd1234), now.Add(time.Second)); e != 902 {
			t.Fatal("old echo:", pad, e)
		}
		if e := in(seg(443, 1000, 0x10, pad, 3, 0xabcd1234), now); e != 0xfffffff0 {
			t.Fatal("never before the silence:", pad, e)
		}
	}
	if e := in(seg(443, 1002, 0x10, 2, 3, 77), now); e != 77 {
		t.Fatal("another connection:", e)
	}
	if e := in(seg(443, 1000, 0x10, 2, 3, 50), now); e != 50 {
		t.Fatal("new echo:", e)
	}
	if e := in(seg(443, 1000, 0x10, 2, 3, 0xabcd1234), now); e != 0xabcd1234 {
		t.Fatal("still watched after a new echo")
	}
	if e := in(seg(443, 1001, 0x12, 2, 3, 77), now); e != 77 {
		t.Fatal("SYN:", e)
	}
	if v.echo(nil, now, 0); v.watch.Load() {
		t.Fatal("watch with nothing to do")
	}

	v.heads = map[uint32]revHead{}
	v.on.Store(true)
	v.note(seg(1001, 443, 0x10, 2, 900, 7), now)
	v.answered(now)
	if e := in(seg(443, 1001, 0x10, 2, 3, 77), now.Add(reviveEchoFor+time.Second)); e != 77 || v.watch.Load() {
		t.Fatal("too late:", e)
	}

	reviveEcho = false
	defer func() { reviveEcho = true }()
	v.heads = map[uint32]revHead{}
	v.on.Store(true)
	v.note(seg(1001, 443, 0x10, 2, 900, 7), now)
	if v.answered(now); v.watch.Load() || v.was != nil {
		t.Fatal("work with the key off")
	}
}

// revSum is the sum over the TCP segment in b, its checksum included: 0xffff
// when that is right.
func revSum(b []byte) uint16 {
	sum := uint32(6 + len(b) - 20)
	for i := 12; i < len(b); i++ {
		sum += uint32(b[i]) << (8 * (1 - i&1))
	}
	for sum > 0xffff {
		sum = sum&0xffff + sum>>16
	}
	return uint16(sum)
}
