package tlscarrier

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"
)

// splitRig: one listener per side, as Iran (A is dialed to it) and Kharej (B).
type splitRig struct {
	key        []byte
	iran, khar net.Listener
	atIran     chan *Carrier
	atKhar     chan *Carrier
}

func newSplitRig(t *testing.T) *splitRig {
	t.Helper()
	AcceptSplit.Store(true)
	t.Cleanup(func() { AcceptSplit.Store(false) })
	r := &splitRig{key: bytes.Repeat([]byte{7}, 32), atIran: make(chan *Carrier, 8), atKhar: make(chan *Carrier, 8)}
	mk := func(out chan *Carrier) net.Listener {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		srv := &Server{SharedKey: r.key, Cert: testCert(t, "k.example.com"), BackendAddr: "127.0.0.1:1"}
		go func() {
			for {
				c, err := ln.Accept()
				if err != nil {
					return
				}
				go srv.Handle(context.Background(), c, func(x *Carrier) { out <- x })
			}
		}()
		return ln
	}
	r.iran, r.khar = mk(r.atIran), mk(r.atKhar)
	return r
}

func (r *splitRig) dial(t *testing.T, ln net.Listener, key, id []byte) *Carrier {
	t.Helper()
	c, err := DialPathFront(context.Background(), DialPath{Addr: ln.Addr().String(), SNI: "k.example.com", Key: key, Nonce: id, Tight: true})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func recvC(t *testing.T, ch chan *Carrier) *Carrier {
	t.Helper()
	select {
	case c := <-ch:
		return c
	case <-time.After(5 * time.Second):
		t.Fatal("no connection arrived")
		return nil
	}
}

// pair makes one split link; first says whether Iran waits before A arrives.
func (r *splitRig) pair(t *testing.T, waitFirst bool) (iran, khar *Carrier) {
	t.Helper()
	bI := r.dial(t, r.khar, r.key, nil)
	bK := recvC(t, r.atKhar)
	id := NewSplitID()
	got := make(chan *Carrier, 1)
	wait := func() {
		c, err := AwaitSplit(context.Background(), id, 5*time.Second)
		if err != nil {
			t.Error(err)
		}
		got <- c
	}
	if waitFirst {
		go wait()
		time.Sleep(30 * time.Millisecond)
	}
	aK := r.dial(t, r.iran, SplitKey(r.key), id)
	aI := recvC(t, r.atIran)
	if !bytes.Equal(aI.SplitID(), id) || aI.IsProbe() || aI.IsUp() || bK.SplitID() != nil {
		t.Fatal("the half is not recognised")
	}
	OfferSplit(aI)
	if !waitFirst {
		time.Sleep(30 * time.Millisecond)
		go wait()
	}
	return JoinSplit(bI, recvC(t, got)), JoinSplit(aK, bK)
}

func TestSplitPairCarriesBothWays(t *testing.T) {
	for _, first := range []bool{true, false} {
		r := newSplitRig(t)
		i, k := r.pair(t, first)
		if !IsSplit(i.RawConn()) || ReadHalf(i.TCPConn()) == nil || i.TCPConn().LocalAddr().String() != r.iran.Addr().String() || k.TCPConn().LocalAddr().String() != r.khar.Addr().String() {
			t.Fatal("each side must send on the connection the other one opened")
		}
		for _, x := range [][2]*Carrier{{i, k}, {k, i}} {
			msg := bytes.Repeat([]byte("0123456789abcdef"), 1<<14)
			go x[0].RawConn().Write(msg)
			b := make([]byte, len(msg))
			x[1].RawConn().SetReadDeadline(time.Now().Add(5 * time.Second))
			if _, err := io.ReadFull(x[1].RawConn(), b); err != nil || !bytes.Equal(b, msg) {
				t.Fatal("data", err)
			}
		}
		tc := i.TCPConn()
		i.Close()
		k.Close()
		if ReadHalf(tc) != nil {
			t.Fatal("the socket map keeps a closed link")
		}
	}
}

// Either half going down ends the link on both sides; what was sent before a
// clean close is still read.
func TestSplitHalfDies(t *testing.T) {
	for n := range 4 {
		r := newSplitRig(t)
		i, k := r.pair(t, true)
		side := []*Carrier{i, k}[n/2].conn.(*splitConn)
		sock := side.wtcp
		if n%2 == 1 {
			sock = side.rtcp
		}
		sock.SetLinger(0)
		sock.Close()
		for _, x := range []*Carrier{i, k} {
			x.conn.SetReadDeadline(time.Now().Add(4 * time.Second))
			_, err := x.conn.Read(make([]byte, 1))
			if ne, ok := err.(net.Error); err == nil || ok && ne.Timeout() {
				t.Fatalf("case %d: a side did not notice: %v", n, err)
			}
			x.Close()
		}
	}
	r := newSplitRig(t)
	i, k := r.pair(t, true)
	defer i.Close()
	msg := bytes.Repeat([]byte{9}, 20000)
	k.conn.Write(msg)
	k.Close()
	time.Sleep(200 * time.Millisecond)
	if b, _ := io.ReadAll(i.conn); !bytes.Equal(b, msg) {
		t.Fatalf("lost what came before the close: %d of %d", len(b), len(msg))
	}
}

func TestSplitWrongAndMissingHalf(t *testing.T) {
	r := newSplitRig(t)
	id, other := NewSplitID(), NewSplitID()
	r.dial(t, r.iran, SplitKey(r.key), other)
	a := recvC(t, r.atIran)
	halves.offer(a, 300*time.Millisecond)
	if _, err := AwaitSplit(context.Background(), id, 100*time.Millisecond); err != ErrNoHalf {
		t.Fatalf("took a half of another pair: %v", err)
	}
	time.Sleep(400 * time.Millisecond) // nobody took the other one
	if _, err := a.TCPConn().Write([]byte{1}); err == nil {
		t.Fatal("an unclaimed half stays open")
	}
	if n := len(halves.m); n != 0 {
		t.Fatalf("%d ids left", n)
	}
	// a second connection with an id in use is refused: only one pair
	srvHalf := func() *Carrier { // the nonce memory refuses a repeat before that
		c1, c2 := net.Pipe()
		t.Cleanup(func() { c1.Close(); c2.Close() })
		return &Carrier{conn: c1, half: id}
	}
	x, y := srvHalf(), srvHalf()
	OfferSplit(x)
	OfferSplit(y)
	if c, err := AwaitSplit(context.Background(), id, time.Second); err != nil || c != x {
		t.Fatal("the first one should be taken", err)
	}
	if _, err := y.conn.Write([]byte{1}); err == nil {
		t.Fatal("the second one stays open")
	}
}

func TestSplitAuth(t *testing.T) {
	r := newSplitRig(t)
	id := NewSplitID()
	d := func(key, id []byte) error {
		c, err := DialPathFront(context.Background(), DialPath{Addr: r.iran.Addr().String(), SNI: "k.example.com", Key: key, Nonce: id, Tight: true})
		if err == nil {
			c.Close()
		}
		return err
	}
	if err := d(SplitKey(r.key), id); err != nil {
		t.Fatal(err)
	}
	recvC(t, r.atIran)
	if d(SplitKey(r.key), id) == nil {
		t.Fatal("an id was accepted twice")
	}
	if d(SplitKey([]byte("another key of another tunnel...")), NewSplitID()) == nil {
		t.Fatal("a wrong key was accepted")
	}
	AcceptSplit.Store(false)
	if d(SplitKey(r.key), NewSplitID()) == nil {
		t.Fatal("accepted with split off")
	}
	// the record of one TLS session does not pass in another one
	ekm1, ekm2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	AcceptSplit.Store(true)
	rec, _ := splitAuth(SplitKey(r.key), ekm1, id)
	if _, _, _, ok := authKeyOf(r.key, ekm2, rec); ok {
		t.Fatal("replayed into another session")
	}
	if _, n, _, ok := authKeyOf(r.key, ekm1, rec); !ok || !bytes.Equal(n, id) {
		t.Fatal("the id is the nonce")
	}
	old := AuthPad
	AuthPad = true
	defer func() { AuthPad = old }()
	for range 200 {
		if rec, _ = splitAuth(r.key, ekm1, nil); len(rec) > 1200 {
			t.Fatalf("the auth record needs more than one packet: %d", len(rec))
		}
	}
}
