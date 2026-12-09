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
