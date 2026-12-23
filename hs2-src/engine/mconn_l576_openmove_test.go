package engine

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"time"
)

// l576Link: a link whose OpenStream (syn) or header write (hdr) waits for gate.
type l576Link struct {
	*mcLink
	gate    chan struct{}
	syn     bool
	opens   atomic.Int64
	headers atomic.Int64
	eofs    atomic.Int64 // streams ended without a header
	x       *mConn       // attaches the joins, when set
	role    atomic.Int64
}

type l576GateStream struct {
	stream
	gate chan struct{}
	n    atomic.Int64
}

func (s *l576GateStream) Write(p []byte) (int, error) {
	if s.n.Add(1) == 1 {
		<-s.gate
	}
	return s.stream.Write(p)
}

func (l *l576Link) OpenStream() (stream, error) {
	l.opens.Add(1)
	if l.syn {
		<-l.gate
	}
	a, b := net.Pipe()
	sa, sb := newTSub(a), newTSub(b)
	go func() {
		h := make([]byte, mconnHdrLen)
		if _, err := io.ReadFull(sb, h); err != nil {
			l.eofs.Add(1)
			sb.Close()
			return
		}
		_ = binary.BigEndian.Uint64(h[3:11])
		l.role.Store(int64(h[11]))
		l.headers.Add(1)
		if l.x != nil {
			l.x.attach(sb, h[11])
		}
	}()
	if !l.syn && l.gate != nil {
		return &l576GateStream{stream: sa, gate: l.gate}, nil
	}
	return sa, nil
}

func newL576Link(host string) *l576Link {
	ml := newMCLink(capPortTags | capMConn)
	ml.mtr.path = host + ">x"
	ml.mtr.rttMicros.Store(80_000)
	return &l576Link{mcLink: ml}
}

// l576Silence: the link last read at the given age, a write pending since.
func l576Silence(mtr *linkMeter, age time.Duration) {
	at := ctrlNow() - int64(age)
	mtr.lastRd.Store(at)
	mtr.pendSince.Store(at + 1)
	mtr.lastWr.Store(at + 1)
}

func l576Hear(t *testing.T, mtr *linkMeter) {
	stop := make(chan struct{})
	mtr.lastRd.Store(ctrlNow())
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				mtr.lastRd.Store(ctrlNow())
			}
		}
	}()
	t.Cleanup(func() { close(stop) })
}

func setL576(t *testing.T, on bool) {
	old := l576On.Load()
	l576On.Store(on)
	l576Sec.Store(0)
	oj := l590Join.Load() // HS2_L590_JOINWAIT (on since rc15p19) covers the same open
	l590Join.Store(false)
	t.Cleanup(func() { l576On.Store(old); l590Join.Store(oj) })
}

type l576Res struct {
	s   mSub
	key any
	err error
}

// l576Pool: a pool with the dark link only; add puts the live one in.
func l576Pool(dark, live *l576Link) (*LinkManager, func()) {
	lm := mcManager()
	lm.exitInfo.Store(dark.mtr.peerInfo.Load())
	lm.links = append(lm.links, &managedLink{link: dark, id: 0, mtr: dark.mtr})
	return lm, func() {
		lm.mu.Lock()
		lm.links = append(lm.links, &managedLink{link: live, id: 1, mtr: live.mtr})
		lm.mu.Unlock()
	}
}

func l576Go(e *mconnEdge, avoid []any) chan l576Res {
	ch := make(chan l576Res, 1)
	go func() {
		s, k, err := e.open(planeLight, avoid)
		ch <- l576Res{s, k, err}
	}()
	return ch
}

// A join hung at its SYN on a link gone dark: with the key it is done again
// on the heard link of the other Iran IP, once, and the dark one never gets a
// header. Without the key it hangs (the red half).
func TestL576MovesOffDarkLink(t *testing.T) {
	for _, on := range []bool{false, true} {
		setL576(t, on)
		dark, live := newL576Link("b"), newL576Link("c")
		dark.gate, dark.syn = make(chan struct{}), true
		lm, add := l576Pool(dark, live)
		l576Silence(dark.mtr, 50*time.Millisecond)
		l576Hear(t, live.mtr)
		ctx, cancel := context.WithCancel(context.Background())
		e := &mconnEdge{ctx: ctx, lm: lm, port: 443, id: 7, first: true}
		t0 := time.Now()
		ch := l576Go(e, nil)
		mWaitFor(t, "the open on the dark link", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		select {
		case r := <-ch:
			if !on {
				t.Fatalf("key off: the open ended after %v (%v): the hang is not reproduced", time.Since(t0), r.err)
			}
			if r.err != nil || r.key != Link(live) {
				t.Fatalf("moved open: key %v err %v", r.key, r.err)
			}
			if d := time.Since(t0); d < l478SilMin-100*time.Millisecond || d > 2*time.Second {
				t.Fatalf("moved after %v", d)
			}
			defer r.s.Close()
		case <-time.After(2500 * time.Millisecond):
			if on {
				t.Fatal("key on: the open still hangs on the dark link")
			}
		}
		close(dark.gate)
		if on {
			mWaitFor(t, "the dark stream closed", 2*time.Second, func() bool { return dark.eofs.Load() == 1 })
			if dark.headers.Load() != 0 || live.headers.Load() != 1 || live.opens.Load() != 1 {
				t.Fatalf("headers dark %d live %d, opens live %d", dark.headers.Load(), live.headers.Load(), live.opens.Load())
			}
			e.mu.Lock()
			n := len(e.subs)
			e.mu.Unlock()
			if n != 1 {
				t.Fatalf("%d subs installed", n)
			}
		} else if r := <-ch; r.err == nil {
			r.s.Close()
		}
		cancel()
	}
}

// Without a heard link elsewhere the open waits as before; a link that reads
// is never left; a header in the way of a rescue's first-or-join stays.
func TestL576StaysPut(t *testing.T) {
	setL576(t, true)
	run := func(name string, hdr bool, avoid []any, age time.Duration, live bool) {
		dark, other := newL576Link("b"), newL576Link("c")
		dark.gate, dark.syn = make(chan struct{}), !hdr
		lm, add := l576Pool(dark, other)
		if age == 0 {
			l576Hear(t, dark.mtr)
		} else {
			l576Silence(dark.mtr, age)
		}
		if live {
			l576Hear(t, other.mtr)
		} else {
			l576Silence(other.mtr, time.Second)
		}
		e := &mconnEdge{ctx: context.Background(), lm: lm, port: 443, id: 7, first: true}
		ch := l576Go(e, avoid)
		mWaitFor(t, "the open", time.Second, func() bool { return dark.opens.Load() == 1 })
		add()
		select {
		case r := <-ch:
			t.Fatalf("%s: ended early: %v %v", name, r.key, r.err)
		case <-time.After(1500 * time.Millisecond):
		}
		close(dark.gate)
		r := <-ch
		if r.err != nil || r.key != Link(dark) || other.opens.Load() != 0 {
			t.Fatalf("%s: key %v err %v, opens on the other %d", name, r.key, r.err, other.opens.Load())
		}
		r.s.Close()
	}
	run("no heard link", false, nil, time.Second, false)
	run("busy link that reads", false, nil, 0, true)
	run("rescue header", true, []any{rescueFreshMark{}}, time.Second, true)
}

// l576Pair: a connection with one live sub on host "c" and an open hanging on
// "b".
func l576Pair(t *testing.T, id uint64) (iran, exit *mConn, e *mconnEdge, first, dark, live *l576Link, add func()) {
	setLite(t, true)
	exit = newMConnExit(id)
	first, dark, live = newL576Link("c"), newL576Link("b"), newL576Link("c")
	for _, l := range []*l576Link{first, dark, live} {
		l.x = exit
	}
	lm := mcManager()
	lm.exitInfo.Store(first.mtr.peerInfo.Load())
	lm.links = append(lm.links, &managedLink{link: first, id: 9, mtr: first.mtr})
	e = &mconnEdge{ctx: context.Background(), lm: lm, port: 443, id: id}
	iran, err := newMConnIran(id, e.open)
	if err != nil {
		t.Fatal(err)
	}
	e.b458MC.Store(iran)
	iran.mu.Lock()
	iran.lightOpening = true // the test's open is the only one
	iran.mu.Unlock()
	closeAtEnd(t, iran, exit)
	mWaitFor(t, "the first sub", 2*time.Second, func() bool { return liveSubs(iran) == 1 && liveSubs(exit) == 1 })
	lm.mu.Lock()
	lm.links = []*managedLink{{link: dark, id: 0, mtr: dark.mtr}}
	lm.mu.Unlock()
	return iran, exit, e, first, dark, live, func() {
		lm.mu.Lock()
		lm.links = append(lm.links, &managedLink{link: live, id: 1, mtr: live.mtr})
		lm.mu.Unlock()
	}
}

// The connection's own sub is heard on the only good IP: a spare goes there
// (another link) only after l576Spare, or at once when that sub's link falls
// silent too.
func TestL576SpareWaitsForNeed(t *testing.T) {
	for _, silent := range []bool{true, false} {
		testL576Spare(t, silent)
	}
}

func testL576Spare(t *testing.T, silent bool) {
	setL576(t, true)
	_, _, e, first, dark, live, add := l576Pair(t, 11)
	dark.gate, dark.syn = make(chan struct{}), true
	defer close(dark.gate)
	l576Silence(dark.mtr, time.Second)
	first.mtr.lastRd.Store(ctrlNow()) // idle: read last, nothing pending
	l576Hear(t, live.mtr)
	ch := l576Go(e, nil)
	mWaitFor(t, "the open", time.Second, func() bool { return dark.opens.Load() >= 1 })
	add()
	select {
	case r := <-ch:
		t.Fatalf("both copies on one IP: %v %v", r.key, r.err)
	case <-time.After(1200 * time.Millisecond):
	}
	wait := l576Spare
	if silent {
		l576Silence(first.mtr, time.Second)
		wait = l576Spare - 1300*time.Millisecond
	}
	select {
	case r := <-ch:
		if r.err != nil || r.key != Link(live) {
			t.Fatalf("key %v err %v", r.key, r.err)
		}
		r.s.Close()
	case <-time.After(wait):
		t.Fatalf("silent %v: the open still hangs", silent)
	}
}

// A plain join given up while its header waited comes through later: a spare
// sub of the connection, no byte lost.
func TestL576LateJoinIsSpare(t *testing.T) {
	setL576(t, true)
	iran, exit, e, first, dark, live, add := l576Pair(t, 12)
	dark.gate = make(chan struct{})
	l576Silence(dark.mtr, time.Second)
	l576Silence(first.mtr, time.Second)
	l576Hear(t, live.mtr)
	n0 := l576Stat.late.Load()
	ch := l576Go(e, nil)
	mWaitFor(t, "the open", time.Second, func() bool { return dark.opens.Load() >= 1 })
	add()
	r := <-ch
	if r.err != nil || r.key != Link(live) {
		t.Fatalf("key %v err %v", r.key, r.err)
	}
	defer r.s.Close()
	close(dark.gate)
	mWaitFor(t, "the late join a sub", 2*time.Second, func() bool { return l576Stat.late.Load() > n0 && liveSubs(iran) >= 2 })
	go exit.Write([]byte("after"))
	b := make([]byte, 5)
	if _, err := io.ReadFull(iran, b); err != nil || string(b) != "after" {
		t.Fatalf("%q %v", b, err)
	}
}

func TestL576Rate(t *testing.T) {
	setL576(t, true)
	n := 0
	for i := 0; i < 3*l576Rate; i++ {
		if l576Take(1) {
			n++
		}
	}
	if want := int(max(l576Rate, mconnStat.open.Load()/l576Div)); n != want {
		t.Fatalf("%d moves in a second, want %d", n, want)
	}
	if !l576Take(2) {
		t.Fatal("the next second is held too")
	}
}
