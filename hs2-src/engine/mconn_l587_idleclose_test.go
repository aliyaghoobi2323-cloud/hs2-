package engine

import (
	"bytes"
	"context"
	"io"
	"sync/atomic"
	"testing"
	"time"
)

func withL587(t *testing.T, on bool) {
	t.Helper()
	old := l587On.Load()
	l587On.Store(on)
	t.Cleanup(func() { l587On.Store(old) })
}

// l587Rig: the edge's pool with n links, the first over a real smux session
// whose exit serves the stats stream; peer: what the exit knows of the edge.
func l587Rig(t *testing.T, n int, peer uint32) (*LinkManager, *managedLink, *statsPair) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	p := newStatsPair(t, ctx, nil, currentExit("127.0.0.1:1"))
	p.exitMtr.peerInfo.Store(&peerInfo{V2: true, Ext: peer})
	m := NewLinkManager(nil, n, n, 50, nil)
	ml := addManaged(m, p.edge)
	for range n - 1 {
		addManaged(m, newMeteredFake())
	}
	p.startStats(t, ctx, nil)
	waitStatsState(t, p.edge.m, statsOK, 5*time.Second)
	v2Wait(t, 5*time.Second, "the exit's stats stream", func() bool { // Iran's end may be ready first
		p.exitMtr.l587.mu.Lock()
		defer p.exitMtr.l587.mu.Unlock()
		return p.exitMtr.l587.send != nil || !l587On.Load()
	})
	return m, ml, p
}

// The race of gate l585 C2: Iran has placed a user on the link, the exit has
// not heard of it (users == 0) and the rebalance wants the link. Without the
// key it is closed under the user; with it Iran says no and it stays.
func TestL587UserOnTheWay(t *testing.T) {
	for _, on := range []bool{false, true} {
		withL587(t, on)
		m, ml, p := l587Rig(t, 3, capExtIdleGo)
		m.mu.Lock()
		ml.users.Add(1) // the pick; its open is half a round trip away
		m.mu.Unlock()
		var shut atomic.Bool
		n0 := l587Stat.nack.Load()
		l587Shut(p.exitMtr, func() { shut.Store(true) })
		if on {
			v2Wait(t, 5*time.Second, "Iran's no", func() bool { return l587Stat.nack.Load() == n0+1 })
		}
		if shut.Load() == on {
			t.Fatalf("key %v: closed under the user: %v", on, shut.Load())
		}
	}
}

// An idle link: closed once Iran said yes, and from then on no pick takes it.
// One that is not closed after all comes back.
func TestL587IdleCloses(t *testing.T) {
	withL587(t, true)
	keep := l587GoFor
	t.Cleanup(func() { l587GoFor = keep })
	m, ml, p := l587Rig(t, 3, capExtIdleGo)
	if _, _, ok := m.Pick(); !ok {
		t.Fatal("no pick")
	}
	m.mu.Lock()
	for _, x := range m.links {
		x.users.Store(0)
	}
	m.mu.Unlock()
	picked := make(chan int, 1)
	if !l587Shut(p.exitMtr, func() {
		n := 0
		for range 300 {
			if l, _, ok := m.Pick(); ok && l == ml.link {
				n++
			}
		}
		picked <- n
	}) {
		t.Fatal("not asked")
	}
	if n := <-picked; n != 0 {
		t.Fatalf("%d users placed on a link Iran gave up", n)
	}
	m.mu.Lock()
	up := ml.up()
	l587GoFor = 0
	back := ml.up() && m.infoReadyLocked(ml)
	m.mu.Unlock()
	if up || !back {
		t.Fatalf("up %v while going, back %v after", up, back)
	}
}

// The last link that can carry users is not given up.
func TestL587LastLink(t *testing.T) {
	withL587(t, true)
	m, ml, _ := l587Rig(t, 1, capExtIdleGo)
	if m.l587Ask(ml.mtr) {
		t.Fatal("the only link was given up")
	}
}

// An older Iran is not asked: the close is as before. No answer: not closed,
// and the link can be asked for again.
func TestL587PeerSilent(t *testing.T) {
	withL587(t, true)
	w := l587AckWait
	l587AckWait = 100 * time.Millisecond
	t.Cleanup(func() { l587AckWait = w })
	_, _, p := l587Rig(t, 2, 0)
	var shut atomic.Int32
	f := func() { shut.Add(1) }
	if !l587Shut(p.exitMtr, f) || shut.Load() != 1 {
		t.Fatal("older Iran: not closed at once")
	}
	mtr := &linkMeter{}
	if l587Shut(mtr, f) {
		t.Fatal("closed before Iran's kindInfo came")
	}
	mtr.peerInfo.Store(&peerInfo{V2: true, Ext: capExtIdleGo})
	if l587Shut(mtr, f) {
		t.Fatal("closed or asked without a stats stream")
	}
	mtr.l587.l587SetSend(func() error { return nil })
	for range 2 {
		s0 := l587Stat.silent.Load()
		if !l587Shut(mtr, f) || l587Shut(mtr, f) {
			t.Fatal("asked twice at once, or not at all")
		}
		v2Wait(t, 5*time.Second, "the wait's end", func() bool { return l587Stat.silent.Load() == s0+1 })
	}
	// two late answers: they are not the third question's
	s0 := l587Stat.silent.Load()
	l587Shut(mtr, f)
	mtr.l587.l587Answer(l587Ack)
	mtr.l587.l587Answer(l587Ack)
	v2Wait(t, 5*time.Second, "the wait's end", func() bool { return l587Stat.silent.Load() == s0+1 })
	if shut.Load() != 1 {
		t.Fatal("closed without Iran's yes")
	}
	mtr.l587.l587Answer(l587Nack)
	l587Shut(mtr, f)
	mtr.l587.l587Answer(l587Ack)
	v2Wait(t, 5*time.Second, "the close", func() bool { return shut.Load() == 2 })
}

// Iran: the link of a new raw connection ends (the session, not the stream).
func TestL587Reopen(t *testing.T) {
	req, resp := randBytes(300, 1), randBytes(1024, 2)
	for _, c := range []struct {
		name            string
		on              bool
		before          bool // the request is written before the link ends
		reader          bool // a read waits when it ends
		eof, old, saved bool
	}{
		{name: "off", before: true, reader: true},
		{name: "request out, reading", on: true, before: true, reader: true, saved: true},
		{name: "nothing out, reading", on: true, reader: true, saved: true},
		{name: "found by the write", on: true, saved: true},
		{name: "request out, not reading", on: true, before: true, saved: true},
		{name: "the destination closed", on: true, before: true, reader: true, eof: true},
		{name: "too old", on: true, before: true, reader: true, old: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			withL573(t, false, func(*msub) bool { return false })
			withL587(t, c.on)
			dead := l597Dead.Swap(false) // l587's own limits; with l597 on an old conn joins (role 1): TestL597OldConnNeverFresh
			defer l597Dead.Store(dead)
			n, iran := l573Conn(t, 5871)
			if c.before {
				if _, err := iran.Write(req); err != nil {
					t.Fatal(err)
				}
			}
			if c.old {
				iran.mu.Lock()
				iran.rawBorn = iran.rawBorn.Add(-l587Age - time.Second)
				iran.mu.Unlock()
			}
			var got bytes.Buffer
			srv := make(chan struct{})
			go func() {
				defer close(srv)
				b := make([]byte, len(req))
				if _, err := io.ReadFull(n.exit, b); err == nil {
					got.Write(b)
					n.exit.Write(resp)
				}
			}()
			ans := make(chan error, 1)
			read := func() { ans <- readN(iran, resp) }
			if c.reader {
				go read()
				time.Sleep(20 * time.Millisecond)
			}
			if c.eof { // the stream's FIN: whatever it answered, it answered
				_, f := n.count()
				if iran.l587Reopen(io.EOF, false) || f != 0 {
					t.Fatal("sent again after the destination's end")
				}
				return
			}
			iran.raw1.rw.(*tSub).Close()
			if !c.before {
				if _, err := iran.Write(req); (err == nil) != c.saved {
					t.Fatalf("write: %v", err)
				}
			}
			if !c.reader {
				go read()
			}
			select {
			case err := <-ans:
				if (err == nil) != c.saved {
					t.Fatalf("read: %v", err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("neither an answer nor an end")
			}
			_, f := n.count()
			if want := map[bool]int{true: 1}[c.saved]; f != want {
				t.Fatalf("role 4 opens %d, want %d", f, want)
			}
			if c.saved {
				if <-srv; !bytes.Equal(got.Bytes(), req) {
					t.Fatal("the exit got another request")
				}
			}
		})
	}
}
