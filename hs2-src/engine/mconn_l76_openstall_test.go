package engine

import (
	"bytes"
	"context"
	"io"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l76Cap: more copies than the budget allows in every second of its window and
// the next ones, so it stays capped while the test runs (no plain switch that a
// connection's late timer could read while the test puts it back).
func l76Cap() {
	resetLiteBudget()
	for i, now := int64(0), time.Now().Unix(); i < int64(len(liteBud.slots)); i++ {
		liteBud.add(now+i, 1<<20, 1<<20)
	}
}

// l76Raw: both keys of the reproduction: the budget capped (every real cut),
// so the first sub is raw although the exit knows the hedge.
func l76Raw(t *testing.T, on bool, links ...*l576Link) {
	t.Helper()
	setL576(t, false)
	setLite(t, true)
	setL590(t, true, 0)
	oo, of, or, orr := l76On.Load(), l627First.Load(), rescueOn.Load(), rescueRecOn.Load()
	rescueOn.Store(true)
	rescueRecOn.Store(true)
	l76Cap()
	l76On.Store(on)
	l627First.Store(true)
	t.Cleanup(func() {
		resetLiteBudget()
		l76On.Store(oo)
		l627First.Store(of)
		rescueOn.Store(or)
		rescueRecOn.Store(orr)
	})
	for _, l := range links {
		l.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn | capMConnRaw,
			Ext: capExtMConnRescue | capExtMConnRescueRec | capExtLiteHedge})
		l.mtr.rttMicros.Store(60_000)
	}
}

// Lab tou61 NA2: a new user's raw first open waits behind the writer of a link
// gone dark. Without the key it hangs until that link dies; with it the open
// moves to the link that reads, once, and the dark one never gets a header.
func TestL76RawFirstOpenMoves(t *testing.T) {
	for _, on := range []bool{false, true} {
		dark, live := newL576Link("b"), newL576Link("c")
		l76Raw(t, on, dark, live)
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, live)
		l576Silence(dark.mtr, 50*time.Millisecond)
		l576Hear(t, live.mtr)
		live.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute))
		e := &mconnEdge{ctx: context.Background(), lm: lm, port: 443, id: 76}
		t0 := time.Now()
		ch := l576Go(e, nil)
		mWaitFor(t, "the open on the dark link", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		var r l576Res
		select {
		case r = <-ch:
			t.Logf("key %v: opened after %v", on, time.Since(t0).Round(time.Millisecond))
			if !on {
				t.Fatal("key off: the hang is not reproduced")
			}
		case <-time.After(3 * time.Second):
			t.Logf("key %v: still waiting after 3 s", on)
			if on {
				t.Fatal("the raw first open still hangs on the dark link")
			}
		}
		close(dark.gate)
		if !on {
			r = <-ch
		}
		if r.err != nil {
			t.Fatal(r.err)
		}
		s := r.s.(*mconnSub)
		if !s.raw || !s.rescue || !s.rescRec || s.hsLink != r.key.(Link) {
			t.Fatalf("sub: raw %v rescue %v rescRec %v", s.raw, s.rescue, s.rescRec)
		}
		won, lost := live, dark
		if !on {
			won, lost = dark, live
		} else {
			mWaitFor(t, "the given-up stream closed", 2*time.Second, func() bool { return dark.eofs.Load() == 1 })
		}
		mWaitFor(t, "the header", time.Second, func() bool { return won.headers.Load() == 1 })
		if lost.headers.Load() != 0 || won.role.Load() != int64(mconnRoleFirstRawRescue) {
			t.Fatalf("headers on the other link %d, role %d", lost.headers.Load(), won.role.Load())
		}
		if !e.first || e.opened != 1 || len(e.subs) != 1 {
			t.Fatalf("first %v opened %d subs %d", e.first, e.opened, len(e.subs))
		}
		r.s.Close()
	}
}

// Every path dark: nothing more is opened, the open waits as before. A link
// that reads is never left.
func TestL76RawFirstOpenStays(t *testing.T) {
	for _, hear := range []bool{false, true} {
		dark, other := newL576Link("b"), newL576Link("c")
		l76Raw(t, true, dark, other)
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, other)
		if hear {
			l576Hear(t, dark.mtr)
			l576Hear(t, other.mtr)
		} else {
			l576Silence(dark.mtr, time.Second)
			l576Silence(other.mtr, time.Second)
		}
		other.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute))
		e := &mconnEdge{ctx: context.Background(), lm: lm, port: 443, id: 77}
		ch := l576Go(e, nil)
		mWaitFor(t, "the open", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		select {
		case r := <-ch:
			t.Fatalf("hear %v: ended early: %v", hear, r.err)
		case <-time.After(1200 * time.Millisecond):
		}
		close(dark.gate)
		r := <-ch
		if r.err != nil || r.key != Link(dark) || other.opens.Load() != 0 {
			t.Fatalf("hear %v: err %v, opens on the other %d", hear, r.err, other.opens.Load())
		}
		r.s.Close()
	}
}

// l76TCP: a link over a real smux session on a real TCP pair.
type l76TCP struct {
	*l576Link
	ses *smux.Session
}

func (l *l76TCP) OpenStream() (stream, error) {
	l.opens.Add(1)
	return l.ses.OpenStream()
}

func newL76TCP(t *testing.T, host string) (*l76TCP, net.Conn) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	a, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := ln.Accept()
	if err != nil {
		t.Fatal(err)
	}
	// Small socket buffers: one stream stops writing at its stream window, and
	// where tcp_wmem/tcp_rmem grow past it (lab1: 4 and 6 MB) the "stuck" link
	// still took every open.
	a.(*net.TCPConn).SetWriteBuffer(64 << 10)
	b.(*net.TCPConn).SetReadBuffer(64 << 10)
	ses, err := smux.Client(a, newSmuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ses.Close(); a.Close(); b.Close() })
	return &l76TCP{newL576Link(host), ses}, b
}

// The whole way, 20 new users at once: the dark link is a real smux session
// whose TCP peer stopped reading with the socket full, the other one ends at
// the real exit (serveMConnSub) and a target that echoes. With the key every
// user gets its answer, its destination is dialled once and gets every byte
// once.
func TestL76UsersServed(t *testing.T) {
	for _, on := range []bool{false, true} {
		t.Run(map[bool]string{false: "off", true: "on"}[on], func(t *testing.T) { l76Users(t, on) })
	}
}

func l76Users(t *testing.T, on bool) {
	const users = 20
	dark, darkPeer := newL76TCP(t, "b")
	live, livePeer := newL76TCP(t, "c")
	l76Raw(t, on, dark.l576Link, live.l576Link)
	bulk, err := dark.ses.OpenStream()
	if err != nil {
		t.Fatal(err)
	}
	go bulk.Write(make([]byte, 64<<20)) // fills the socket: nobody reads
	time.Sleep(300 * time.Millisecond)

	target, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	dials, got := map[byte]int{}, map[byte]int{} // by the user's byte
	go func() {
		for {
			c, err := target.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 1024)
				for first := true; ; {
					n, err := c.Read(b)
					if n > 0 {
						mu.Lock()
						if first {
							dials[b[0]]++
							first = false
						}
						got[b[0]] += n
						mu.Unlock()
						c.Write(b[:n])
					}
					if err != nil {
						return
					}
				}
			}()
		}
	}()

	srv, err := smux.Server(livePeer, newSmuxConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := KharejConfig{Panel: target.Addr().String(), mconns: newMConnTable(), noRoute: &noRouteLog{}}
	var accept, subs, conns sync.WaitGroup // the exit's loop and streams, the users
	accept.Add(1)
	go func() {
		defer accept.Done()
		for {
			st, err := srv.AcceptStream()
			if err != nil {
				return
			}
			subs.Add(1)
			go func() {
				defer subs.Done()
				if _, err := io.ReadFull(st, make([]byte, 1)); err != nil { // the kind byte, serveExit's
					st.Close()
					return
				}
				serveMConnSub(ctx, st, cfg, nil)
			}()
		}
	}()

	lm := mcManager()
	lm.exitInfo.Store(dark.mtr.peerInfo.Load())
	lm.links = append(lm.links, &managedLink{link: dark, id: 0, mtr: dark.mtr})
	l576Silence(dark.mtr, 50*time.Millisecond)
	l576Hear(t, live.mtr)
	live.mtr.l627Ack.Store(ctrlNow() + int64(time.Minute))
	linger, moved := l590Stat.linger.Load(), l76Stat.moved.Load()
	// Every connection ends before l76Raw's cleanup puts the keys back. The live
	// link goes last: its death under a closing connection would leave the exit
	// waiting for a rescue (l597).
	t.Cleanup(func() {
		darkPeer.Close()
		dark.ses.Close() // the dark link's death frees what it held
		for _, w := range []struct {
			what string
			wg   *sync.WaitGroup
			end  func()
		}{
			{"users", &conns, func() {}},
			{"exit streams", &subs, func() { cancel(); srv.Close(); live.ses.Close(); target.Close() }},
			{"accept loop", &accept, func() {}},
		} {
			done := make(chan struct{})
			go func() { w.wg.Wait(); close(done) }()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Errorf("%s left at the end", w.what)
			}
			w.end()
		}
		mWaitFor(t, "the given-up opens gone", 3*time.Second, func() bool { return l590Stat.linger.Load() == linger })
	})

	type res struct {
		d   time.Duration
		err error
	}
	ch := make(chan res, users)
	for i := 0; i < users; i++ {
		id := uint64(7600 + i)
		conns.Add(1)
		go func() {
			defer conns.Done()
			t0 := time.Now()
			e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: id}
			m, err := newMConnIran(id, e.open)
			if err != nil {
				ch <- res{0, err}
				return
			}
			e.b458MC.Store(m)
			m.Write(bytes.Repeat([]byte{byte(id)}, 300))
			_, err = io.ReadFull(m, make([]byte, 300))
			ch <- res{time.Since(t0), err}
			m.Close()
			e.end()
			<-m.GetDieCh()
		}()
	}
	mWaitFor(t, "the opens on the dark link", 2*time.Second, func() bool { return dark.opens.Load() == users })
	lm.mu.Lock()
	lm.links = append(lm.links, &managedLink{link: live, id: 1, mtr: live.mtr})
	lm.mu.Unlock()
	served, worst := 0, time.Duration(0)
	limit := time.After(3 * time.Second)
wait:
	for served < users {
		select {
		case r := <-ch:
			if r.err != nil {
				t.Fatal(r.err)
			}
			served++
			worst = max(worst, r.d)
		case <-limit:
			break wait
		}
	}
	t.Logf("key %v: %d of %d users answered within 3 s, worst %v; opens moved %d, on the live link %d", on, served, users,
		worst.Round(time.Millisecond), l76Stat.moved.Load()-moved, live.opens.Load())
	if want := map[bool]int{false: 0, true: users}[on]; served != want {
		t.Fatalf("key %v: %d users served, want %d", on, served, want)
	}
	if !on {
		return
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < users; i++ {
		if b := byte(7600 + i); dials[b] != 1 || got[b] != 300 {
			t.Fatalf("user %d: target dialled %d times, got %d bytes", i, dials[b], got[b])
		}
	}
}

// A moved open asks its new link's exit: one that does not read raw gets the
// records role.
func TestL76MovedRole(t *testing.T) {
	a, b := newL576Link("b"), newL576Link("c")
	l76Raw(t, true, a, b)
	b.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn, Ext: capExtLiteHedge})
	e := &mconnEdge{}
	st := newTSub(nil)
	hdr := e.l76Hdr(a, true)
	if r, _ := hdr(a, st); r != mconnRoleFirstRawRescue {
		t.Fatalf("role %d on the picked link", r)
	}
	if r, _ := hdr(b, st); r != mconnRoleFirst {
		t.Fatalf("role %d on an exit without raw", r)
	}
	resetLiteBudget()
	if r, _ := hdr(a, st); liteHedge && r != mconnRoleFirst {
		t.Fatalf("role %d with the budget open", r)
	}
}

func BenchmarkL76FirstOpen(b *testing.B) {
	ol, oc, oo, oj := mconnLite.Load(), l573LabCap, l76On.Load(), l590Join.Load()
	defer func() { mconnLite.Store(ol); l573LabCap = oc; l76On.Store(oo); l590Join.Store(oj) }()
	mconnLite.Store(true)
	l573LabCap = true
	l590Join.Store(true)
	for _, on := range []bool{false, true} {
		b.Run(map[bool]string{false: "off", true: "on"}[on], func(b *testing.B) {
			l76On.Store(on)
			l := newMCLink(capPortTags | capMConn | capMConnRaw)
			l.mtr.lastRd.Store(ctrlNow())
			lm := mcManager()
			lm.exitInfo.Store(l.mtr.peerInfo.Load())
			lm.links = append(lm.links, &managedLink{link: l, id: 0, mtr: l.mtr})
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				e := &mconnEdge{ctx: context.Background(), lm: lm, port: 443, id: uint64(i)}
				s, _, err := e.open(planeLight, nil)
				if err != nil {
					b.Fatal(err)
				}
				s.Close()
			}
		})
	}
}
