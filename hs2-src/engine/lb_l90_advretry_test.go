package engine

import (
	"context"
	"testing"
	"time"

	"github.com/xtaci/smux"
)

// l90Link is an edge link on a path over an smux session.
type l90Link struct {
	sessOpener
	m *linkMeter
}

func (l *l90Link) OpenStream() (stream, error) { return nil, context.Canceled }
func (l *l90Link) Active() int32               { return 0 }
func (l *l90Link) Alive() bool                 { return true }
func (l *l90Link) Close() error                { return nil }
func (l *l90Link) meter() *linkMeter           { return l.m }
func (l *l90Link) tcpStats() (tcpStat, bool)   { return tcpStat{}, false }

func l90Pair(t *testing.T, path string) (*l90Link, *smux.Session) {
	cs, ss := advSmuxPair(t)
	return &l90Link{sessOpener{cs}, &linkMeter{path: path}}, ss
}

// deaf takes the streams and never answers (the way back is dead).
func l90Deaf(ss *smux.Session, n chan struct{}) {
	go func() {
		for {
			if _, err := ss.AcceptStream(); err != nil {
				return
			}
			n <- struct{}{}
		}
	}()
}

// Dead links do not hold the exchange: the next path is asked after l90Gap.
func TestL90ExchangeAny(t *testing.T) {
	defer func(d time.Duration) { l90Gap = d }(l90Gap)
	l90Gap = 50 * time.Millisecond
	list := []LBAdvertIP{{IP: "10.1.0.1", Weight: 70}, {IP: "10.1.0.2", Weight: 30}}
	got := make(chan []LBAdvertIP, 4)
	edge, exit := NewLBAdvert(list, nil, t.Logf), NewLBAdvert(nil, func(l []LBAdvertIP) { got <- l }, t.Logf)
	asked := make(chan struct{}, 64)
	var ls []Link
	for i := 0; i < 5; i++ {
		l, ss := l90Pair(t, "10.1.0.1>10.9.0.1")
		l90Deaf(ss, asked)
		ls = append(ls, l)
	}
	good, ss := l90Pair(t, "10.1.0.2>10.9.0.1")
	exitServe(ss, exit)
	ls = append(ls, good)
	t0 := time.Now()
	if !edge.exchangeAny(context.Background(), ls, nil) {
		t.Fatal("no answer")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("took %v", d)
	}
	if l := <-got; !advertEqual(l, list) {
		t.Fatalf("got %v", l)
	}
	if n := len(asked); n > 2 {
		t.Fatalf("%d dead links asked before the other path", n)
	}
	// nothing answers: it gives up when the context ends, and says so
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if edge.exchangeAny(ctx, ls[:5], nil) {
		t.Fatal("answer from dead links")
	}
}

// The list goes out on a new link without waiting for its kindInfo answer,
// once per path and period, and only to an exit known to read it.
func TestL90Early(t *testing.T) {
	list := []LBAdvertIP{{IP: "10.1.0.1", Weight: 100}}
	got := make(chan []LBAdvertIP, 4)
	edge, exit := NewLBAdvert(list, nil, t.Logf), NewLBAdvert(nil, func(l []LBAdvertIP) { got <- l }, t.Logf)
	l, ss := l90Pair(t, "a>b")
	exitServe(ss, exit)
	edge.early(l)
	if len(edge.earlyAt) != 0 {
		t.Fatal("announced to an unknown exit")
	}
	edge.peerHas = true
	edge.early(l)
	select {
	case <-got:
	case <-time.After(2 * time.Second):
		t.Fatal("no early announcement")
	}
	asked := make(chan struct{}, 8)
	l2, ss2 := l90Pair(t, "a>b")
	l90Deaf(ss2, asked)
	edge.early(l2)
	l3, ss3 := l90Pair(t, "c>b")
	l90Deaf(ss3, asked)
	edge.early(l3)
	time.Sleep(200 * time.Millisecond)
	if len(asked) != 1 {
		t.Fatalf("%d early announcements, want 1 (the other path's)", len(asked))
	}
	defer func(v bool) { l90AdvRetry = v }(l90AdvRetry)
	l90AdvRetry = false
	edge.earlyAt = nil
	edge.early(l)
	if edge.earlyAt != nil {
		t.Fatal("HS2_L90_ADVRETRY=0 ignored")
	}
}

func TestL90None(t *testing.T) {
	n := 0
	a := NewLBAdvert(nil, func([]LBAdvertIP) {}, t.Logf)
	a.received(nil) // no hook
	a.SetOnNone(func() { n++ })
	a.received(nil)
	a.received([]LBAdvertIP{{IP: "10.1.0.1", Weight: 100}})
	a.received(nil) // announced before: kept, as ever
	a.peerNone()
	if n != 1 {
		t.Fatalf("hook ran %d times", n)
	}
	(*LBAdvert)(nil).peerNone()
}
