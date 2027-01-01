package tou

import (
	"bytes"
	"crypto/ecdh"
	crand "crypto/rand"
	"encoding/binary"
	"testing"
	"time"
)

func greLink(t testing.TB, initiate bool, key []byte) *link {
	return mustLink(t, testConf(t, false, initiate, func(p *PathConfig) { p.Proto = "gre" }), key)
}

func greUp(t testing.TB, i, r *link, now time.Time) {
	t.Helper()
	run(t, i, r, i.hello(0, now), now)
	a, b := i.cur.Load(), r.cur.Load()
	if a == nil || b == nil || a.own != b.peer || a.peer != b.own {
		t.Fatal("no session")
	}
}

// run plays m from a to b and every answer after it.
func run(t testing.TB, a, b *link, m []byte, now time.Time) {
	t.Helper()
	for n := 0; m != nil; n++ {
		if n > 8 {
			t.Fatal("answers never end")
		}
		_, m = b.handle(clone(m), b.p.remote, now)
		a, b = b, a
	}
}

func greData(l *link, now time.Time) ([]byte, []byte) {
	p := new(pkt)
	in := make([]byte, 60)
	in[0], in[9] = 0x45, 6
	binary.BigEndian.PutUint16(in[2:], 60)
	s, d := l.p.inLoc.As4(), l.p.inPeer.As4()
	copy(in[12:], s[:])
	copy(in[16:], d[:])
	at := 20
	if !l.p.Serve {
		at = 22
	}
	binary.BigEndian.PutUint16(in[at:], 443)
	crand.Read(in[40:])
	p.n = copy(p.buf[nonceLen+hdrLen:], in)
	var nonce [nonceLen]byte
	crand.Read(nonce[:])
	return clone(l.sealData(p, l.cur.Load(), nonce[:], l.ms(now))), in
}

func pass(t testing.TB, a, b *link, now time.Time) {
	t.Helper()
	m, in := greData(a, now)
	if got, _ := b.handle(clone(m), b.p.remote, now); !bytes.Equal(got, in) {
		t.Fatal("data lost")
	}
	if got, _ := b.handle(clone(m), b.p.remote, now); got != nil {
		t.Fatal("a repeated packet was taken")
	}
}

func TestGREConf(t *testing.T) {
	if p := testConf(t, false, true, func(p *PathConfig) { p.Proto = "gre" }); p.innerMTU != 1500-24-overhead || p.local.Port() != 0 || p.remote.Port() != 0 {
		t.Fatalf("%+v", p)
	}
	if p := testConf(t, false, true, func(p *PathConfig) { p.Proto, p.Local, p.Remote = "gre", "[2001:db8::1]:1", "[2001:db8::2]:1" }); p.innerMTU != 1500-44-overhead || p.local.Port() != 0 {
		t.Fatalf("IPv6 path: %+v", p)
	}
	for _, f := range []func(*PathConfig){func(p *PathConfig) { p.Proto = "ipip" }, func(p *PathConfig) { p.Proto, p.Local = "gre", "0.0.0.0:1" }, func(p *PathConfig) { p.Proto, p.Remote = "gre", "[2001:db8::2]:1" }} {
		p := PathConfig{Name: "a", Tun: "tou1", Initiate: true, Local: "192.0.2.1:7000", Remote: "192.0.2.2:7001", InnerLocal: "10.77.0.1", InnerPeer: "10.77.0.2", Ports: []uint16{443}}
		if f(&p); p.check() == nil {
			t.Errorf("accepted %+v", p)
		}
	}
}

func TestGRESession(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	first := i.hello(0, now)
	greUp(t, i, r, now)
	pass(t, i, r, now)
	pass(t, r, i, now)
	e := r.cur.Load()
	r.handle(clone(first), r.p.remote, now) // an old hello changes nothing
	if r.cur.Load() != e {
		t.Fatal("an old hello took the session")
	}
	// the peer starts again
	now = now.Add(time.Second)
	r2 := greLink(t, false, testKey)
	run(t, i, r2, i.helloIn(i.cur.Load(), now), now)
	pass(t, i, r2, now)
	pass(t, r2, i, now)
	i2 := greLink(t, true, testKey)
	greUp(t, i2, r2, now)
	pass(t, i2, r2, now)
	pass(t, r2, i2, now)
}

// The last hello of the exchange is lost: the next one of the same session does.
func TestGRELostHello(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	_, m := r.handle(i.hello(0, now), r.p.remote, now)
	i.handle(m, i.p.remote, now)
	if i.cur.Load() == nil || r.cur.Load() != nil {
		t.Fatal("setup")
	}
	run(t, i, r, i.helloIn(i.cur.Load(), now), now)
	pass(t, i, r, now)
	pass(t, r, i, now)
}

func TestGREAltered(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	h := i.hello(0, now)
	for k := range h {
		x := clone(h)
		x[k] ^= 1
		if _, rep := r.handle(x, r.p.remote, now); rep != nil {
			t.Fatalf("hello with byte %d changed was answered", k)
		}
	}
	greUp(t, i, r, now)
	d, _ := greData(i, now)
	for k := range d {
		x := clone(d)
		x[k] ^= 0x80
		if in, rep := r.handle(x, r.p.remote, now); in != nil || rep != nil {
			t.Fatalf("data with byte %d changed was taken", k)
		}
	}
	if _, rep := r.handle(i.hello(0, now.Add(-time.Hour)), r.p.remote, now); rep != nil {
		t.Fatal("an hour old hello was answered")
	}
}

// Another key, the UDP carrier with the same one, and another inner pair.
func TestGREApart(t *testing.T) {
	now := time.Now()
	r := greLink(t, false, testKey)
	for n, l := range []*link{greLink(t, true, bytes.Repeat([]byte{9}, 32)), mustLink(t, testConf(t, false, true, nil), testKey),
		mustLink(t, testConf(t, false, true, func(p *PathConfig) { p.Proto, p.InnerLocal, p.InnerPeer = "gre", "10.77.0.3", "10.77.0.4" }), testKey)} {
		if _, rep := r.handle(l.hello(0, now), r.p.remote, now); rep != nil {
			t.Fatalf("hello %d was answered", n)
		}
	}
	u := mustLink(t, testConf(t, false, false, nil), testKey)
	if _, rep := u.handle(greLink(t, true, testKey).hello(0, now), u.p.remote, now); rep != nil {
		t.Fatal("the UDP side answered GRE's hello")
	}
}

// Points of low order give no session and no keys.
func TestGRELowOrder(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	one := make([]byte, 32)
	one[0] = 1
	for _, pub := range [][]byte{make([]byte, 32), one} {
		if _, m := r.handle(i.helloAs(77, pub, r.g.offer.Load().sess, now), r.p.remote, now); m != nil || r.cur.Load() != nil {
			t.Fatal("a session of a low order point")
		}
	}
	greUp(t, i, r, now)
	e := i.cur.Load()
	r.handle(i.control(e.tx, tRekey, rekeyBody(1, one), 0, e.txAAD, now), r.p.remote, now)
	if r.g.next != nil {
		t.Fatal("keys of a low order point")
	}
}

// The keys change with packets of both ways under way, late and out of order.
func TestGRERekey(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	greUp(t, i, r, now)
	if i.rekey(now) != nil || r.rekey(now.Add(48*time.Hour)) != nil {
		t.Fatal("too early, or by the wrong side")
	}
	for gen := uint32(1); gen <= 4; gen++ {
		now = now.Add(greRekey*11/10 + time.Second)
		pass(t, i, r, now)
		pass(t, r, i, now)
		ask := i.rekey(now)
		if ask == nil {
			t.Fatal("no change")
		}
		if i.rekey(now) != nil {
			t.Fatal("asked twice at once")
		}
		oldI, inI := greData(i, now)
		oldR, inR := greData(r, now)
		if gen == 2 { // the request is lost
			now = now.Add(2 * time.Second)
			ask = i.rekey(now)
		}
		_, ans := r.handle(ask, r.p.remote, now)
		if gen == 3 { // the answer is lost
			now = now.Add(2 * time.Second)
			_, ans = r.handle(i.rekey(now), r.p.remote, now)
		}
		pass(t, i, r, now)
		pass(t, r, i, now)
		_, ping := i.handle(clone(ans), i.p.remote, now)
		if ping == nil || i.cur.Load().gen != gen {
			t.Fatal("not changed")
		}
		if _, x := i.handle(clone(ans), i.p.remote, now); x != nil {
			t.Fatal("a repeated answer")
		}
		pass(t, r, i, now) // the other side still sends with the old keys
		if gen != 4 {
			run(t, i, r, ping, now)
		} // else the ping is lost: data proves the new keys
		pass(t, i, r, now)
		pass(t, r, i, now)
		if r.cur.Load().gen != gen {
			t.Fatal("the other side did not follow")
		}
		if got, _ := r.handle(clone(oldI), r.p.remote, now); !bytes.Equal(got, inI) {
			t.Fatal("a late packet under the old keys was lost")
		}
		if got, _ := i.handle(clone(oldR), i.p.remote, now); !bytes.Equal(got, inR) {
			t.Fatal("a late packet under the old keys was lost")
		}
		now = now.Add(greOldKeep + time.Second)
		pass(t, i, r, now)
		pass(t, r, i, now)
		if i.g.prev != nil || r.g.prev != nil || r.g.next != nil || i.g.ask != nil {
			t.Fatal("old keys kept")
		}
	}
	if i.c.Sessions.Load() != 1 || i.c.Bad.Load()+r.c.Bad.Load() != 0 || i.c.Rekeys.Load() != 4 || r.c.Rekeys.Load() != 4 {
		t.Fatal("sessions, bad packets or changes")
	}
}

// Who recorded everything and then learns the shared key opens the hellos, but
// no data: neither with the hello keys nor with what the hellos say.
func TestGREForward(t *testing.T) {
	now := time.Now()
	i, r := greLink(t, true, testKey), greLink(t, false, testKey)
	greUp(t, i, r, now)
	d, _ := greData(i, now)
	spy := greLink(t, false, testKey)
	h := i.hello(0, now)
	if _, err := open(spy.k.rx, clone(h), []byte(helloLabel)); err != nil {
		t.Fatal("the test's own keys")
	}
	e := r.cur.Load()
	if _, err := open(spy.k.rx, clone(d), e.rxAAD); err == nil {
		t.Fatal("the shared key opens data")
	}
	x := *e // ids and both public keys known, a private key not
	k, _ := ecdh.X25519().GenerateKey(crand.Reader)
	if err := spy.g.derive(&x, false, k, i.cur.Load().pub); err != nil {
		t.Fatal(err)
	}
	if _, err := open(x.rx, clone(d), e.rxAAD); err == nil {
		t.Fatal("opened without a private key")
	}
	for _, l := range []*link{i, r} { // the session's private key is gone
		if l.g.offer.Load().sess == l.cur.Load().own || bytes.Equal(l.g.offer.Load().pub, l.cur.Load().pub) {
			t.Fatal("the key of the session is still on offer")
		}
	}
}

func FuzzGREHandle(f *testing.F) {
	now := time.Now()
	i, r := greLink(f, true, testKey), greLink(f, false, testKey)
	greUp(f, i, r, now)
	d, _ := greData(i, now)
	f.Add(append(append([]byte{0x45}, make([]byte, 19)...), append(greHead(nil), d...)...))
	f.Add(greHead(nil))
	f.Fuzz(func(t *testing.T, b []byte) {
		r.handle(greStrip(clone(b), len(b)%2 == 0), r.p.remote, now)
		e := r.cur.Load()
		if len(b) > 1400 {
			b = b[:1400]
		}
		// a genuine frame with any body must not harm either
		for typ := byte(0); typ < 8; typ++ {
			r.handle(i.control(i.cur.Load().tx, typ, b, 0, i.cur.Load().txAAD, now), r.p.remote, now)
		}
		if r.cur.Load() != e {
			t.Fatal("the session changed")
		}
	})
}
