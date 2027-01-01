package engine

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"net/netip"
	"reflect"
	"strings"
	"testing"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/touaddr"
)

var touTestPair = TouPair{K: "192.0.2.1", I: "192.0.2.3", UDP: "192.0.2.1:7000", KIn: "198.18.0.2", IIn: "198.18.0.3", On: true, Why: "set to udp"}

// Nothing to say: the advert's bytes are the ones before this code.
func TestTouBlockOffIsOldBytes(t *testing.T) {
	a := NewLBAdvert(nil, nil, nil)
	if a.touOut() != nil {
		t.Fatal("block without SetTou")
	}
	a.SetTou(func() *TouBlock { return nil }, nil)
	if a.touOut() != nil {
		t.Fatal("block for nil")
	}
}

// The block passes through every mix of what may precede it, and an older
// reader still gets the rest.
func TestTouBlockWire(t *testing.T) {
	want := &TouBlock{Listen: true, Pairs: []TouPair{touTestPair}}
	fronts := []LBAdvertIP{{IP: "192.0.2.9", Weight: 100, Front: &tlscarrier.FrontProfile{Kind: "reality", ServerNames: []string{"a.example"}, PublicKey: "x"}}}
	for _, l := range [][]LBAdvertIP{nil, {{IP: "192.0.2.9", Weight: 100}}, fronts} {
		var got *TouBlock
		a := NewLBAdvert(l, nil, nil)
		a.SetTou(func() *TouBlock { return want }, func(b *TouBlock) { got = b })
		msg := append(encodeAdvert(l), encodeFrontExt(l)...)
		msg[0] = lbAdvertVerTou
		msg = append(msg, a.touOut()...)

		br := bufio.NewReader(bytes.NewReader(msg)) // the edge reads Kharej's reply
		x, ver, err := readAdvertVer(br)
		if err != nil || len(x) != len(l) {
			t.Fatal(x, err)
		}
		readReplyTail(br, x, ver)
		a.gotTou(br, ver)
		if !reflect.DeepEqual(got, want) || len(l) > 0 && !frontEqual(x[0].Front, l[0].Front) {
			t.Fatalf("reply: got %+v", got)
		}
		got = nil
		br = bufio.NewReader(bytes.NewReader(msg)) // Kharej reads the edge's
		x, ver, _ = readAdvertVer(br)
		a.readAdvertTail(br, x, ver)
		a.gotTou(br, ver)
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("request: got %+v", got)
		}
		br = bufio.NewReader(bytes.NewReader(msg)) // an older edge
		x, ver, err = readAdvertVer(br)
		if _, rep := readFrontTail(br, x); err != nil || ver < lbAdvertVerFront || rep || len(x) != len(l) {
			t.Fatal("older reader", x, err)
		}
		a.gotTou(bufio.NewReader(bytes.NewReader(nil)), lbAdvertVerServ) // an older peer's message
		if got != nil {
			t.Fatal("older peer: a block out of nothing")
		}
	}
	for _, b := range [][]byte{{}, {touBlockMagic, 1, 0xff, 0xff}, {touBlockMagic, 1, 0, 2, '{', 'x'}, {1, 2, 3, 4}} {
		if x, err := readTouBlock(bytes.NewReader(b)); err == nil {
			t.Errorf("% x read as %+v", b, x)
		}
	}
}

type addrConn struct {
	net.Conn
	l, r net.Addr
}

func (c addrConn) LocalAddr() net.Addr  { return c.l }
func (c addrConn) RemoteAddr() net.Addr { return c.r }

// A link inside a carrier has its outer path's identity.
func TestTouPathIdentity(t *testing.T) {
	touaddr.Set(netip.MustParseAddr("198.18.77.2"), netip.MustParseAddr("192.0.2.1"))
	touaddr.Set(netip.MustParseAddr("198.18.77.3"), netip.MustParseAddr("192.0.2.3"))
	at := func(s string) net.Addr { a, _ := net.ResolveTCPAddr("tcp", s); return a }
	in := addrConn{l: at("198.18.77.2:40000"), r: at("198.18.77.3:443")}
	out := addrConn{l: at("192.0.2.1:40000"), r: at("192.0.2.3:443")}
	if connPathKey(in) != connPathKey(out) || connPathKey(in) != "192.0.2.1>192.0.2.3" {
		t.Fatal(connPathKey(in), connPathKey(out))
	}
	if !insideTou(in) || insideTou(out) {
		t.Fatal("inside")
	}
}

// A changed carrier drops the old one's verdict; an unchanged one keeps it.
func TestSetCarrierStartsAfresh(t *testing.T) {
	b, err := NewLB([]LBPath{{Local: "a", Remote: "b", Addr: "b:1", Weight: 50, Primary: true}, {Local: "a", Remote: "c", Addr: "c:1", Weight: 50}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	b.judge = newQ2Judge(lb2Floor, "l", "r", nil)
	b.judge.path("a>c").cut = true
	b.judge.path("a>b").cut = true
	b.mult[1], b.fails[1] = 0.1, 3
	b.SetCarrier("a>c", false)
	if !b.judge.path("a>c").cut {
		t.Fatal("reset without a change")
	}
	b.SetCarrier("a>c", true)
	if b.judge.path("a>c").cut || b.mult[1] != 1 || b.fails[1] != 0 || !b.judge.path("a>b").cut {
		t.Fatal("not reset, or the other path was")
	}
}

func TestDeadCarrierMark(t *testing.T) {
	old := LBUDPDead
	defer func() { LBUDPDead = old }()
	u, p := &linkMeter{path: "a>b", udp: true}, &linkMeter{path: "a>b"}
	LBUDPDead = nil
	if deadCarrier(u) {
		t.Fatal("marked with nothing set")
	}
	dead := true
	LBUDPDead = func(path string) bool { return dead && path == "a>b" }
	if !deadCarrier(u) || deadCarrier(p) || deadCarrier(nil) || deadCarrier(&linkMeter{path: "a>c", udp: true}) {
		t.Fatal("only the dead carrier's own links")
	}
	dead = false
	if deadCarrier(u) {
		t.Fatal("still marked after it came back")
	}
}

// 32 IPv6 pairs with their reasons fit; beyond the limit what is only shown
// goes first.
func TestTouBlockSize(t *testing.T) {
	for _, why := range []int{60, 2000} {
		b := &TouBlock{Listen: true}
		for k := 0; k < 32; k++ {
			b.Pairs = append(b.Pairs, TouPair{K: "2001:db8:1111:2222:3333:4444:5555:6666", I: "2001:db8:1111:2222:3333:4444:5555:7777",
				UDP: "[2001:db8:1111:2222:3333:4444:5555:6666]:65535", KIn: "198.18.100.100", IIn: "198.18.100.101", MTU: 1400, On: true, At: 1798000000, Loss: "12.3", Why: strings.Repeat("w", why)})
		}
		a := NewLBAdvert(nil, nil, nil)
		a.SetTou(func() *TouBlock { return b }, nil)
		got, err := readTouBlock(bytes.NewReader(a.touOut()))
		if err != nil || len(got.Pairs) != 32 || !got.Pairs[31].On || (got.Pairs[0].Why == "") != (why > 1000) || len(b.Pairs[0].Why) != why {
			t.Fatalf("why %d: %v", why, err)
		}
	}
}

// A block too long as it is goes deflated, to a peer that said it reads that.
func TestTouBlockZip(t *testing.T) {
	big := &TouBlock{MaxPairs: 128}
	for i := range 256 {
		big.Pairs = append(big.Pairs, TouPair{K: fmt.Sprintf("2001:db8:1:2:3:4:5:%x", i), I: "2001:db8:1:2:3:4:6:1", UDP: "[2001:db8:1:2:3:4:5:1]:2083", KIn: fmt.Sprintf("198.18.%d.2", i), IIn: fmt.Sprintf("198.18.%d.3", i), Why: "GRE loses 1.2%"})
	}
	a := &LBAdvert{}
	a.SetTou(func() *TouBlock { return big }, func(*TouBlock) {})
	if a.touOut() != nil {
		t.Fatal("sent to a peer that may not read it")
	}
	a.gotTou(bufio.NewReader(bytes.NewReader(mustTou(t, &TouBlock{MaxPairs: 128}))), lbAdvertVerTou)
	got, err := readTouBlock(bytes.NewReader(a.touOut()))
	if err != nil || len(got.Pairs) != 256 || got.Pairs[255] != big.Pairs[255] {
		t.Fatal(err)
	}
	bomb := deflate(make([]byte, touBlockRaw+100))
	b := append([]byte{touBlockMagic, touBlockZip, byte(len(bomb) >> 8), byte(len(bomb))}, bomb...)
	if _, err := readTouBlock(bytes.NewReader(b)); err == nil {
		t.Fatal("no limit")
	}
}

func mustTou(t *testing.T, b *TouBlock) []byte {
	a := &LBAdvert{}
	a.SetTou(func() *TouBlock { return b }, nil)
	return a.touOut()
}
