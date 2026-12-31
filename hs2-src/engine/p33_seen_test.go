package engine

import (
	"io"
	"net"
	"strings"
	"testing"
	"time"
)

func p33Zero(t *testing.T) *p33Prev {
	t.Helper()
	p := &p33Prev{}
	p33Lines(p)
	return p
}

// TestP33Exit: the target's own delay is what the exit counts: from the
// request's first byte, not the dial; a target that speaks first counts in no
// row, one that never answers only in unanswered.
func TestP33Exit(t *testing.T) {
	prev := p33Zero(t)
	conv := func(udp bool, f func(tg exitTarget, far net.Conn)) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		m := &mConn{}
		tr := newExitTraffic(nil)
		c := tr.openSub(&linkMeter{udp: udp})
		defer tr.done(c)
		m.subs = []*msub{{rw: exitCountedStream{nil, c}}}
		m.p33Exit(time.Now().Add(-30*time.Millisecond), false, nil)
		f(exitTarget{a, m}, b)
		m.p33ExitEnd()
	}
	buf := make([]byte, 8)
	ask := func(d time.Duration) func(exitTarget, net.Conn) {
		return func(tg exitTarget, far net.Conn) {
			time.Sleep(50 * time.Millisecond) // the user's own wait: not counted
			go func() {
				b := make([]byte, 8)
				far.Read(b)
				time.Sleep(d)
				far.Write([]byte("ans"))
				far.Write([]byte("more"))
			}()
			tg.Write([]byte("req"))
			for range 2 {
				if n, err := tg.Read(buf); err != nil || n == 0 {
					t.Error(n, err)
				}
			}
		}
	}
	conv(false, ask(20*time.Millisecond))
	conv(true, ask(120*time.Millisecond))
	conv(false, func(tg exitTarget, far net.Conn) { // speaks first
		go far.Write([]byte("hello"))
		tg.Read(buf)
		go io.Copy(io.Discard, far)
		tg.Write([]byte("req"))
	})
	conv(false, func(tg exitTarget, far net.Conn) { // never answers
		go io.Copy(io.Discard, far)
		tg.Write([]byte("req"))
	})
	(&mConn{}).p33Exit(time.Now(), true, nil)     // the l559 probe: in no row
	(&mConn{}).p33Exit(time.Now(), false, io.EOF) // the dial failed: in dial only
	out := p33Lines(prev)
	if len(out) != 1 || !strings.Contains(out[0], "p33 target") || !strings.Contains(out[0], "unanswered 1 ") {
		t.Fatal(out)
	}
	s := P33Last()
	if s.Rows["dial"].N != 5 || s.Rows["answer"].N != 2 || s.Rows["answer to tcp"].N != 1 || s.Rows["answer to udp"].N != 1 {
		t.Fatalf("%+v", s)
	}
	if a, b := s.Rows["answer to tcp"].Max, s.Rows["answer to udp"].Max; a < 19 || a > 100 || b < 119 {
		t.Fatalf("tcp %v udp %v\n%s", a, b, out[0])
	}
	if out := p33Lines(prev); len(out) != 0 {
		t.Fatal("a quiet minute has no line:", out)
	}
}

// TestP33Edge: req goes to the row of the first sub's carrier; the probe's end
// learns the same; off counts nothing.
func TestP33Edge(t *testing.T) {
	prev := p33Zero(t)
	one := func(udp bool, user any) *mConn {
		m := &mConn{iran: true}
		tr := newExitTraffic(nil)
		k := tr.openSub(&linkMeter{udp: udp})
		m.subs = []*msub{{rw: exitCountedStream{nil, k}}, {idx: 1}}
		m.p33Edge(user)
		m.l532Start(time.Now(), 1)
		m.l532W.Store(monoNano(time.Now().Add(-70 * time.Millisecond)))
		m.l532Rx(m.subs[1]) // a hedge brought it
		return m
	}
	one(false, nil)
	one(true, nil)
	one(true, nil)
	u := &p33User{}
	one(true, u)
	if u.via.Load() != 2 {
		t.Fatal("the probe's carrier:", u.via.Load())
	}
	out := p33Lines(prev)
	s := P33Last()
	if len(out) != 1 || s.Rows["req over tcp"].N != 1 || s.Rows["req over udp"].N != 3 || s.Rows["req over udp"].P50 < 65 {
		t.Fatal(out)
	}
	p33On = false
	defer func() { p33On = true }()
	one(true, nil)
	if out := p33Lines(prev); len(out) != 0 {
		t.Fatal(out)
	}
}
