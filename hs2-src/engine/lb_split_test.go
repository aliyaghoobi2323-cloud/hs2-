package engine

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// splitRig is both sides of a split path: Kharej's hub and Iran's keeper and
// reverse listener.
type splitRig struct {
	*directRig
	k    *DirectKeeper
	half func(from string, id []byte) (*tlscarrier.Carrier, error)
	key  []byte
}

func newSplitEngineRig(t *testing.T, acc func(ln net.Listener, hub *DirectHub, srv *tlscarrier.Server, ctx context.Context)) *splitRig {
	t.Helper()
	key := make([]byte, 32)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(func() { cancel(); tlscarrier.AcceptSplit.Store(false) })
	listen := func() net.Listener {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { ln.Close() })
		return ln
	}
	kl, il := listen(), listen()
	r := &splitRig{key: key, directRig: &directRig{hub: NewDirectHub(t.Logf), served: make(chan *tlscarrier.Carrier, 64), addr: kl.Addr().String()}}
	if acc == nil {
		go r.hub.Serve(ctx, kl, directTestServer(t, key))
	} else {
		go acc(kl, r.hub, directTestServer(t, key), ctx)
	}
	isrv := directTestServer(t, key)
	go func() {
		for {
			c, err := il.Accept()
			if err != nil {
				return
			}
			go guardAccept(ctx, isrv, c, t.Logf, func(car *tlscarrier.Carrier) {
				if car.SplitID() != nil {
					tlscarrier.OfferSplit(car)
					return
				}
				car.Close()
			})
		}
	}()
	r.tg = []DirectTarget{{Local: "127.0.0.1", Addr: r.addr, Host: "k.example.com", Split: true}}
	r.k = &DirectKeeper{Log: t.Logf,
		Targets: func() []DirectTarget { r.mu.Lock(); defer r.mu.Unlock(); return r.tg },
		Dial: func(ctx context.Context, x DirectTarget) (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: x.Addr, SNI: x.Host, BindIP: x.Local, Key: key, Tight: x.Split})
		}}
	go r.k.run(ctx, func(c *tlscarrier.Carrier, _ string) { r.served <- c })
	r.half = func(from string, id []byte) (*tlscarrier.Carrier, error) {
		return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: il.Addr().String(), SNI: "i.example.com", BindIP: from, Key: tlscarrier.SplitKey(key), Nonce: id, Tight: true})
	}
	return r
}

const lo4 = "127.0.0.1"

func TestSplitLinkOverSmux(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	if r.hub.Use(lo4, lo4, true) || !r.hub.Split(lo4, lo4) || r.hub.Wish(lo4, lo4) != DirSplit || !r.hub.DirectOnly()[lo4+">"+lo4] {
		t.Fatal("the path should be split")
	}
	for range 4 {
		x, err := r.hub.DialSplit(context.Background(), lo4, lo4, 5*time.Second, r.half)
		if err != nil {
			t.Fatal(err)
		}
		var e *tlscarrier.Carrier
		select {
		case e = <-r.served:
		case <-time.After(5 * time.Second):
			t.Fatal("Iran did not serve it")
		}
		l, err := newEdgeLink(e, nil)
		if err != nil {
			t.Fatal(err)
		}
		mtr := &linkMeter{}
		sess, _, err := newSession(x.RawConn(), true, nil, mtr)
		if err != nil {
			t.Fatal(err)
		}
		if !mtr.split || mtr.direct || !l.mtr.split || l.mtr.direct || mtr.path != lo4+">"+lo4 {
			t.Fatal("the meters do not know the link is split")
		}
		go func() {
			s, err := sess.AcceptStream()
			if err == nil {
				io.Copy(s, s)
			}
		}()
		s, err := l.OpenStream()
		if err != nil {
			t.Fatal(err)
		}
		msg := strings.Repeat("split", 100000)
		go s.Write([]byte(msg))
		b := make([]byte, len(msg))
		s.(*countedStream).SetReadDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.ReadFull(s, b); err != nil || string(b) != msg {
			t.Fatal("echo", err)
		}
		// Nothing goes back on the half that carried msg, so the ack of its last
		// segment comes alone, up to 40 ms later: after the echo may be here.
		dirWait(t, "counts of both halves", 5*time.Second, func() bool {
			st, ok := l.tcpStats()
			return !ok || st.bytesRcvd >= uint64(len(msg)) && st.bytesAcked >= uint64(len(msg))
		})
		x.Close() // the other side of the link goes with it
		dirWait(t, "the link ends on Iran", 5*time.Second, func() bool { return !l.Alive() })
		sess.Close()
		l.Close()
	}
	if s := r.hub.Info(lo4, lo4); !strings.Contains(s, "4 links made, 0 failed") {
		t.Fatal(s)
	}
	if s := r.k.SplitInfo()[lo4+">"+lo4]; !strings.HasPrefix(s, "split: in use") {
		t.Fatal(s)
	}
	if turn, known := r.k.SplitTurn(lo4+">"+lo4, false); !turn || !known {
		t.Fatal("a plain link of a split path should give way")
	}
	if turn, known := r.k.SplitTurn(lo4+">"+lo4, true); turn || !known {
		t.Fatal("a split one should not")
	}
	if _, known := r.k.SplitTurn("192.0.2.1>"+lo4, false); known {
		t.Fatal("split has no part in another path")
	}
}

// Kharej's half never comes, or Kharej fails to open it: no link, nothing left.
func TestSplitHalfMissing(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	boom := errors.New("boom")
	if _, err := r.hub.DialSplit(context.Background(), lo4, lo4, 5*time.Second, func(string, []byte) (*tlscarrier.Carrier, error) { return nil, boom }); err != boom {
		t.Fatal(err)
	}
	if s := r.hub.Info(lo4, lo4); !strings.Contains(s, "1 failed (last: boom)") {
		t.Fatal(s)
	}
	// the wrong id: Iran waits for another one
	x, err := r.hub.DialSplit(context.Background(), lo4, lo4, 5*time.Second, func(f string, id []byte) (*tlscarrier.Carrier, error) {
		return r.half(f, tlscarrier.NewSplitID())
	})
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	x.RawConn().SetReadDeadline(time.Now().Add(tlscarrier.SplitWait + 5*time.Second))
	if _, err := x.RawConn().Read(make([]byte, 1)); err == nil || errors.Is(err, context.DeadlineExceeded) {
		t.Fatal("a mispaired link lives", err)
	}
	select {
	case <-r.served:
		t.Fatal("Iran served half a link")
	default:
	}
}

// An older Kharej closes the hello: reverse, and the status says why.
func TestSplitOlderExit(t *testing.T) {
	r := newSplitEngineRig(t, func(ln net.Listener, _ *DirectHub, srv *tlscarrier.Server, ctx context.Context) {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go srv.AcceptFront(ctx, c, func(car *tlscarrier.Carrier) { // its park()
				var b [6]byte
				if _, err := io.ReadFull(car.RawConn(), b[:]); err != nil || b[4] != directVer {
					car.Close()
				}
			})
		}
	})
	dirWait(t, "the reason", 5*time.Second, func() bool {
		return strings.Contains(r.k.SplitInfo()[lo4+">"+lo4], "stays reverse: the Kharej server closed")
	})
	if r.hub.Split(lo4, lo4) {
		t.Fatal("split with an older Kharej")
	}
	if turn, _ := r.k.SplitTurn(lo4+">"+lo4, false); turn {
		t.Fatal("reverse links must stay")
	}
}

// The status writer holds the lb section's lock, which Targets takes: asking
// for the status must not ask for the targets (it stopped the Iran side).
func TestSplitInfoDoesNotAskTargets(t *testing.T) {
	x := DirectTarget{Local: lo4, Addr: lo4 + ":1", Split: true}
	k := &DirectKeeper{Targets: func() []DirectTarget { t.Error("SplitInfo called Targets"); return nil }}
	k.note(map[string]DirectTarget{"x#0": x, "x#1": x})
	if s := k.SplitInfo(); len(s) != 1 || !strings.Contains(s[lo4+">"+lo4], "not in use yet") {
		t.Fatal(s)
	}
	k.note(nil)
	if s := k.SplitInfo(); len(s) != 0 {
		t.Fatal("a path that is not split any more stays in the status", s)
	}
}

// Many dials at once after a calm time take the last parked connections: the
// rest wait for new ones. They went to reverse, which may be closed.
func TestSplitBurstAfterCalm(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	r.mu.Lock()
	r.tg = nil // nothing new is parked
	r.mu.Unlock()
	r.hub.mu.Lock()
	p := r.hub.m[lo4+">"+lo4]
	p.last = p.last.Add(-directGrace - time.Second)
	for len(p.q) > 1 {
		p.q[0].car.Close()
		p.q, r.hub.n = p.q[1:], r.hub.n-1
	}
	r.hub.mu.Unlock()
	if _, err := r.hub.take(context.Background(), lo4, lo4, time.Second, []byte{directStart}); err != nil {
		t.Fatal(err)
	}
	if !r.hub.Split(lo4, lo4) {
		t.Fatal("the next dial of the burst goes to reverse")
	}
}

// An ack of our own writes does not prove that the half we read is alive.
func TestSplitHeard(t *testing.T) {
	ts := tcpStat{lastAck: 10 * time.Millisecond, lastAckOK: true}
	if !l589Heard(ts) {
		t.Fatal("an ordinary link that is acked is heard")
	}
	ts.split, ts.rxAge = true, 5*time.Second
	if l589Heard(ts) {
		t.Fatal("a split link whose read half is silent is not")
	}
}

// A split path uses both directions already: an emergency of step 95 does not
// turn it, and its hello carries no probe offer.
func TestSplitNotInFall(t *testing.T) {
	h := NewDirectHub(nil)
	h.m["10.0.0.1>10.0.0.2"] = &directPath{want: DirSplit, last: time.Now()}
	h.SetFall("10.0.0.1", "10.0.0.2", true, true)
	if h.Use("10.0.0.1", "10.0.0.2", false) || !h.Split("10.0.0.1", "10.0.0.2") {
		t.Fatal("the emergency took a split path")
	}
	h.m["10.0.0.1>10.0.0.2"].want = DirReverse
	if !h.Use("10.0.0.1", "10.0.0.2", false) {
		t.Fatal("the emergency does not work beside split")
	}
}
