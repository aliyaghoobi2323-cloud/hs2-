package tou

import (
	"bytes"
	"encoding/binary"
	"net/netip"
	"testing"
	"time"
)

func TestRawPacket(t *testing.T) {
	now := time.Now()
	for _, a := range [][2]string{{"192.0.2.1", "192.0.2.2"}, {"2001:db8::1", "2001:db8::2"}} {
		f := &rawFlow{me: netip.MustParseAddr(a[0]), to: netip.MustParseAddr(a[1]), sport: 1234, dport: 443, snd: 0xffffff00}
		last := uint32(0)
		for n := range 2000 {
			d := bytes.Repeat([]byte{byte(n)}, n%1400)
			was := f.snd
			p := f.packet(nil, flPSH|flACK, d, now)
			s, ok := parseRaw(p)
			if !ok || !bytes.Equal(s.data, d) && n%1400 > 0 || s.seq != was || s.seq+s.n != f.snd || s.sport != 1234 || s.dport != 443 || n > 0 && s.ts == last {
				t.Fatal(n, ok, s)
			}
			last = s.ts
			sum := binary.BigEndian.Uint16(p[16:])
			p[16], p[17] = 0, 0
			if sum != tcpSum(f.me, f.to, p) {
				t.Fatal("checksum")
			}
			p[16], p[17] = byte(sum>>8), byte(sum)
			if tcpSum(f.me, f.to, p) != 0 { // over its own sum: zero
				t.Fatal("checksum does not verify")
			}
		}
	}
	for _, b := range [][]byte{nil, make([]byte, 19), append(make([]byte, 12), 0xf0, 0, 0, 0, 0, 0, 0, 0), make([]byte, 20)} {
		parseRaw(b)
	}
}

// A beat counts once, for its own ports, from the other end only.
func TestRawBeat(t *testing.T) {
	i, r, now := splitPair(t)
	b := r.beat(tRaw, 40000, 20001, now)
	ms, ok := i.openBeat(b, tRaw, 40000, 20001, 0, now)
	if !ok {
		t.Fatal("refused")
	}
	for n, c := range []bool{
		func() bool { _, ok := i.openBeat(b, tRaw, 40000, 20001, ms, now); return ok }(),
		func() bool { _, ok := i.openBeat(b, tRaw, 40001, 20001, 0, now); return ok }(),
		func() bool { _, ok := i.openBeat(b, tRawOK, 40000, 20001, 0, now); return ok }(),
		func() bool { _, ok := r.openBeat(b, tRaw, 40000, 20001, 0, now); return ok }(),
		func() bool { _, ok := i.openBeat(b, tRaw, 40000, 20001, 0, now.Add(time.Hour)); return ok }(),
	} {
		if c {
			t.Fatal("taken", n)
		}
	}
	if k := i.tag; k.rawPort(0) != r.tag.rawPort(0) || k.rawPort(0) == k.rawPort(1) || k.rawPort(1) < 20000 || k.rawPort(1) >= 32000 {
		t.Fatal("ports", k.rawPort(0), k.rawPort(1))
	}
}

// The port is held without an answer, longer than the other end may still send
// to it, and a taken one is refused.
func TestRawHold(t *testing.T) {
	if rawHold <= rawLive {
		t.Fatal("the kernel would answer the rest of a flow given up")
	}
	me := netip.MustParseAddr("127.0.0.1")
	e, err := openRaw(me, me, 23456, 0)
	if err != nil {
		t.Skip(err)
	}
	defer e.close()
	if x, err := openRaw(me, me, 23456, 0); err == nil {
		x.close()
		t.Fatal("one port twice")
	}
	o, err := openRaw(me, me, 23457, 23456)
	if err != nil {
		t.Fatal(err)
	}
	defer o.close()
	o.one(flSYN, nil, time.Now())
	e.c.SetReadDeadline(time.Now().Add(time.Second))
	b := make([]byte, 200)
	for { // a raw socket hears the loopback TCP of whatever else runs here too
		n, _, _, _, err := e.c.ReadMsgIP(b, nil)
		if err != nil {
			t.Fatal(err)
		}
		if s, ok := parseRaw(b[20:n]); ok && s.sport == 23457 && s.dport == 23456 {
			if s.flags != flSYN {
				t.Fatal(s)
			}
			break
		}
	}
	o.c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	for {
		n, _, _, _, err := o.c.ReadMsgIP(b, nil)
		if err != nil {
			break
		}
		if s, ok := parseRaw(b[20:n]); ok && s.sport == 23456 && s.dport == 23457 {
			t.Fatalf("the kernel answered: %x", b[:n])
		}
	}
}
