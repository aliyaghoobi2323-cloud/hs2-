package engine

import (
	"net"
	"testing"
	"time"
)

// l508g: a link whose last user sub ended just now is not retired with the
// key (and is counted "young" without it); after the quiet window it is.
func TestL508RetireSafeYoung(t *testing.T) {
	old := retireSafeOn
	defer func() { retireSafeOn = old }()
	tr := newExitTraffic(nil)
	m := &linkMeter{}
	c := tr.openSub(m)
	if lbRetirableSafe(m) {
		t.Fatal("a link with a user sub was retirable")
	}
	tr.done(c)
	retireSafeOn = false
	y0 := retireSafeStat.young.Load()
	if !lbRetirableSafe(m) {
		t.Fatal("key off: the old rule (users == 0) must hold")
	}
	if retireSafeStat.young.Load() != y0+1 {
		t.Fatal("key off: the young retire was not counted")
	}
	retireSafeOn = true
	if lbRetirableSafe(m) {
		t.Fatal("key on: a link whose last sub ended now was retirable")
	}
	m.usersZeroAt.Store(ctrlNow() - int64(retireSafeQuiet) - int64(time.Millisecond))
	if !lbRetirableSafe(m) {
		t.Fatal("key on: a link quiet for the window was not retirable")
	}
	if !lbRetirableSafe(&linkMeter{}) {
		t.Fatal("key on: a link that never had a user was not retirable")
	}
}

// l508g: unacknowledged bytes on the link's socket hold the retire (Linux).
func TestL508RetireSafeInflight(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Skip(err)
	}
	defer ln.Close()
	acc := make(chan net.Conn, 1)
	go func() { c, _ := ln.Accept(); acc <- c }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	peer := <-acc
	defer peer.Close()
	tc := c.(*net.TCPConn)
	m := &linkMeter{tcp: tc}
	if _, ok := tcpStats(tc); !ok {
		t.Skip("no TCP_INFO here")
	}
	if retireSafeCheck(m, ctrlNow()) != "" {
		t.Fatal("an idle socket was not safe")
	}
	// fill the peer's receive buffer (it never reads) so bytes stay queued
	tc.SetWriteDeadline(time.Now().Add(2 * time.Second))
	buf := make([]byte, 1<<20)
	for i := 0; i < 64; i++ {
		if _, err := tc.Write(buf); err != nil {
			break
		}
	}
	if w := retireSafeCheck(m, ctrlNow()); w != "inflight" {
		t.Fatalf("a socket with queued bytes: %q, want inflight", w)
	}
	// l530: empty for less than retireSafeMax: still held; past it: lifted
	now := ctrlNow()
	m.usersZeroAt.Store(now - int64(retireSafeMax) + int64(time.Second))
	if w := retireSafeCheck(m, now); w != "inflight" {
		t.Fatalf("queued bytes, empty < max: %q, want inflight", w)
	}
	c0 := retireSafeStat.capd.Load()
	m.usersZeroAt.Store(now - int64(retireSafeMax) - int64(time.Millisecond))
	if w := retireSafeCheck(m, now); w != "" {
		t.Fatalf("queued bytes, empty > max: %q, want safe (bounded wait)", w)
	}
	if retireSafeStat.capd.Load() != c0+1 {
		t.Fatal("the lifted inflight hold was not counted")
	}
}

// l530: an empty retiring link whose socket always shows unacked bytes is
// held past the quiet window but closed once empty for retireSafeMax; with
// HS2_L508_RETIRESAFE_MAX_MS=0 it is held for as long as the bytes stay.
func TestL530RetireSafeEdgeMax(t *testing.T) {
	setRetireSafe(t, true)
	oldS, oldM := retireSafeEdgeStats, retireSafeMax
	defer func() { retireSafeEdgeStats, retireSafeMax = oldS, oldM }()
	retireSafeEdgeStats = func(Link) (tcpStat, bool) { return tcpStat{unacked: 1}, true }
	retireSafeMax = 30 * time.Second
	ml := &managedLink{link: &fakeLink{}}
	t0 := time.Now()
	for _, d := range []time.Duration{0, retireSafeQuiet, 10 * time.Second, retireSafeMax - time.Millisecond} {
		if retireSafeEdgeOK(ml, t0.Add(d)) {
			t.Fatalf("closed with unacked bytes %v after it went empty (max %v)", d, retireSafeMax)
		}
	}
	c0 := retireSafeEdge.capd.Load()
	if !retireSafeEdgeOK(ml, t0.Add(retireSafeMax)) {
		t.Fatal("still held after retireSafeMax: the wait is unbounded")
	}
	if retireSafeEdge.capd.Load() != c0+1 {
		t.Fatal("the lifted hold was not counted")
	}
	retireSafeMax = 0
	ml2 := &managedLink{link: &fakeLink{}}
	if retireSafeEdgeOK(ml2, t0) || retireSafeEdgeOK(ml2, t0.Add(time.Hour)) {
		t.Fatal("max 0: the inflight hold must stay")
	}
}

// l508h: an empty retiring link is closed only after the quiet window (key on).
func TestL508RetireSafeEdge(t *testing.T) {
	old := retireSafeOn
	defer func() { retireSafeOn = old }()
	retireSafeOn = true
	ml := &managedLink{link: &fakeLink{}}
	t0 := time.Now()
	if retireSafeEdgeOK(ml, t0) {
		t.Fatal("closed at the first empty tick")
	}
	if retireSafeEdgeOK(ml, t0.Add(retireSafeQuiet/2)) {
		t.Fatal("closed inside the quiet window")
	}
	if !retireSafeEdgeOK(ml, t0.Add(retireSafeQuiet)) {
		t.Fatal("not closed after the quiet window")
	}
	retireSafeOn = false
	ml2 := &managedLink{link: &fakeLink{}}
	if !retireSafeEdgeOK(ml2, t0) {
		t.Fatal("key off: the old rule must close at once")
	}
}

// setRetireSafe: HS2_L508_RETIRESAFE for one test (default on since rc15p8).
func setRetireSafe(t *testing.T, on bool) {
	old := retireSafeOn
	retireSafeOn = on
	t.Cleanup(func() { retireSafeOn = old })
}
