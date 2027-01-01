package engine

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// The tests leave l78On to the environment: HS2_L78_HALFBORN=0 is the code
// before the fix and fails the ones that say so.

func l78Setup(t *testing.T) (*LB, *time.Time, *linkPeers) {
	t.Helper()
	setZDU(t, true)
	withAuto2(t)
	setLite(t, false)
	was := rescueOn.Swap(true)
	now := time.Unix(9000, 0)
	b := seedTestLB(t, &now)
	l592Reg(t, b)
	p := &linkPeers{}
	ep := zduExitPeers.Swap(p)
	t.Cleanup(func() { rescueOn.Store(was); zduExitPeers.Store(ep) })
	return b, &now, p
}

// l78Meter: an exit link without an answer, up for age, last read rdAgo ago
// (0: never).
func l78Meter(p *linkPeers, age, rdAgo time.Duration) *linkMeter {
	m := &linkMeter{}
	p.add(m)
	m.l78Born.Store(ctrlNow() - int64(age))
	if rdAgo > 0 {
		m.lastRd.Store(ctrlNow() - int64(rdAgo))
	}
	return m
}

func l78Want(t *testing.T, what, line string) {
	t.Helper()
	if s := ZDUPeerLine(); s != line {
		t.Fatalf("%s: %q, want %q", what, s, line)
	}
	if ok, _, _ := ZDUPeerCheck(); ok != strings.HasPrefix(line, "ZDU-OK") {
		t.Fatalf("%s: ok %v", what, ok)
	}
}

// Fails before the fix: three half-born links on bad paths held every sample.
func TestZDUL78ExitHalfBorn(t *testing.T) {
	b, now, p := l78Setup(t)
	for i := 0; i < 5; i++ {
		p.add(zduLink(zduInstNew).mtr)
	}
	l78Want(t, "all announced", "ZDU-OK links=5 zdu=5") // the line of before

	silent := l78Meter(p, 20*time.Second, 15*time.Second)
	never := l78Meter(p, 20*time.Second, 0)
	onCut := l78Meter(p, 20*time.Second, time.Second) // 30 % loss: something gets through
	b.mu.Lock()
	b.held["x"] = 1
	b.mu.Unlock()
	b.attach("x", lbHooks{mtr: onCut})
	l78Want(t, "a talking link on a path not cut", "ZDU-NO links=8 zdu=5 half=2")
	seedFeed(b, now, 3, 0.003, 0.4, 0.003)
	l78Want(t, "its path cut", "ZDU-OK links=8 zdu=5 half=3")

	// key off: as before
	was := l78On
	l78On = false
	l78Want(t, "key off", "ZDU-NO links=8 zdu=5")
	l78On = was

	// a user on it, now or before: refused
	silent.users.Add(1)
	l78Want(t, "a user", "ZDU-NO links=8 zdu=5 half=2")
	silent.users.Add(-1)
	retireSafeNoteZero(silent)
	l78Want(t, "had a user", "ZDU-NO links=8 zdu=5 half=2")
	silent.usersZeroAt.Store(0)

	// half-born no more
	never.peerInfo.Store(zduLink(zduInstNew).mtr.peerInfo.Load())
	l78Want(t, "its answer came", "ZDU-OK links=8 zdu=6 half=2")
}

// A healthy link whose kindInfo is on its way is waited for, also on a cut path.
func TestZDUL78YoungLinkWaits(t *testing.T) {
	_, _, p := l78Setup(t)
	p.add(zduLink(zduInstNew).mtr)
	p.add(zduLink(zduInstNew).mtr)
	m := l78Meter(p, l78After-2*time.Second, 0)
	l78Want(t, "young", "ZDU-NO links=3 zdu=2")
	now := ctrlNow()
	if l78HalfBorn(m, now-int64(l78CutAfter)+1, now, true) {
		t.Fatal("just up on a cut path: left out")
	}
	if l78On && !l78HalfBorn(m, now-int64(l78CutAfter), now, true) {
		t.Fatal("on a cut path for l78CutAfter: held")
	}
}

// A peer without ZDU is refused as before, whatever its link looks like.
func TestZDUL78OldPeerRefused(t *testing.T) {
	_, _, p := l78Setup(t)
	for i := 0; i < 3; i++ {
		p.add(zduLink(zduInstNew).mtr)
	}
	// an answer without ZDU, on a silent link
	m := l78Meter(p, time.Minute, 50*time.Second)
	m.peerInfo.Store(zduLink(zduInst{}).mtr.peerInfo.Load())
	l78Want(t, "pre-ZDU answer", "ZDU-NO links=4 zdu=3")
	p.remove(m)
	// an edge that never opens kindInfo: its link talks
	m = l78Meter(p, time.Hour, 2*time.Second)
	l78Want(t, "no kindInfo at all", "ZDU-NO links=4 zdu=3")
	p.remove(m)
	// more unknown links than proven ones, and none proven
	for i := 0; i < 4; i++ {
		l78Meter(p, time.Minute, 0)
	}
	l78Want(t, "unknown majority", "ZDU-NO links=7 zdu=3")
	zduExitPeers.Store(&linkPeers{})
	l78Meter(zduExitPeers.Load(), time.Minute, 0)
	l78Want(t, "none proven", "ZDU-NO links=1 zdu=0")
	zduExitPeers.Store(nil)

	// Iran: an exit that refused the exchange, or answered without ZDU
	mg, _ := zduPool(0, 3)
	l := l78IranLink(mg, time.Minute)
	zduLMs.mu.Lock()
	zduLMs.l = []*LinkManager{mg}
	zduLMs.mu.Unlock()
	l.mtr.infoRefused.Store(true)
	l78Want(t, "refused exchange", "ZDU-NO links=4 zdu=3")
	l.mtr.infoRefused.Store(false)
	l.mtr.peerInfo.Store(zduLink(zduInst{}).mtr.peerInfo.Load())
	l78Want(t, "iran pre-ZDU answer", "ZDU-NO links=4 zdu=3")
}

// l78IranLink adds a link without an answer, up for age, to the pool.
func l78IranLink(m *LinkManager, age time.Duration) *mcLink {
	l := newMCLink(0)
	l.mtr.peerInfo.Store(nil)
	zduAddLinks(m, l)
	m.mu.Lock()
	m.links[len(m.links)-1].born = m.now().Add(-age)
	m.mu.Unlock()
	return l
}

// Fails before the fix: the Iran side of the same.
func TestZDUL78IranHalfBorn(t *testing.T) {
	l78Setup(t)
	zduExitPeers.Store(nil)
	m, _ := zduPool(0, 3)
	zduLMs.mu.Lock()
	zduLMs.l = []*LinkManager{m}
	zduLMs.mu.Unlock()
	l := l78IranLink(m, time.Second)
	l78Want(t, "young", "ZDU-NO links=4 zdu=3")
	m.mu.Lock()
	ml := m.links[3]
	ml.born = m.now().Add(-time.Minute)
	m.mu.Unlock()
	l78Want(t, "silent", "ZDU-OK links=4 zdu=3 half=1")
	l.mtr.lastRd.Store(ctrlNow())
	l78Want(t, "talking", "ZDU-NO links=4 zdu=3")
	m.steer = newSteerState()
	m.mu.Lock()
	m.steer.judge.path(mlPath(ml)).cut = true
	m.mu.Unlock()
	l78Want(t, "talking on a cut path", "ZDU-OK links=4 zdu=3 half=1")
	ml.users.Add(1)
	l78Want(t, "a user", "ZDU-NO links=4 zdu=3")
}

// Iran during a Kharej hand-off: no mconn sub, of an old or a new conn, lands
// on the half-born link, before or after the new exit's links are up.
func TestZDUL78HalfBornTakesNoSub(t *testing.T) {
	for _, lite := range []bool{false, true} {
		t.Run(fmt.Sprintf("lite=%v", lite), func(t *testing.T) { l78NoSub(t, lite) })
	}
}

func l78NoSub(t *testing.T, lite bool) {
	l78Setup(t)
	setLite(t, lite)
	x0 := zduStat.crossgen.Load()
	m, _ := zduPool(3, 0)
	half := l78IranLink(m, time.Minute)
	open := func(e *mconnEdge, n int) {
		t.Helper()
		for i := 0; i < n; i++ {
			for _, p := range []mPlane{planeLight, planeBulk} {
				_, l, err := e.open(p, nil)
				if err != nil {
					t.Fatal(err)
				}
				if l == Link(half) {
					t.Fatal("a sub on the half-born link")
				}
			}
		}
	}
	var es []*mconnEdge
	for i := 0; i < 20; i++ {
		e := zduNewEdge(m, uint64(900+i))
		open(e, 2)
		es = append(es, e)
	}
	zduAddLinks(m, zduLink(zduInstNew), zduLink(zduInstNew), zduLink(zduInstNew))
	for i := 0; i < 20; i++ {
		es = append(es, zduNewEdge(m, uint64(950+i)))
	}
	for _, e := range es {
		open(e, 2)
	}
	// It comes alive in the middle: an old link like the others.
	half.mtr.peerInfo.Store(zduLink(zduInstOld).mtr.peerInfo.Load())
	m.zduNoteInfo(half.mtr.peerInfo.Load())
	for _, e := range es[20:] {
		open(e, 2)
	}
	if n := len(half.streams()); n != 0 {
		t.Fatalf("%d subs of new conns on it", n)
	}
	if d := zduStat.crossgen.Load() - x0; d != 0 {
		t.Fatalf("crossgen %d", d)
	}
}

// The draining exit closes its half-born links, and only those.
func TestZDUL78DrainCloses(t *testing.T) {
	_, _, p := l78Setup(t)
	dr := zduDraining.Load()
	t.Cleanup(func() { zduDraining.Store(dr) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	sock := func(m *linkMeter) net.Conn {
		c, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		a, err := ln.Accept()
		if err != nil {
			t.Fatal(err)
		}
		m.tcp = a.(*net.TCPConn)
		t.Cleanup(func() { c.Close(); a.Close() })
		return c
	}
	good := zduLink(zduInstNew).mtr
	p.add(good)
	good.l78Born.Store(ctrlNow() - int64(time.Minute))
	half, young := l78Meter(p, time.Minute, 0), l78Meter(p, time.Second, 0)
	user, tun := l78Meter(p, time.Minute, 0), l78Meter(p, time.Minute, 0)
	user.users.Add(1)
	tun.zduL3At.Store(ctrlNow())
	hc := sock(half)
	var rest []net.Conn
	for _, m := range []*linkMeter{good, young, user, tun} {
		rest = append(rest, sock(m))
	}
	zduDraining.Store(false)
	if n := ZDUCloseHalfBorn(); n != 0 {
		t.Fatalf("not draining: closed %d", n)
	}
	zduDraining.Store(true)
	if n := ZDUCloseHalfBorn(); n != 1 {
		t.Fatalf("closed %d, want 1", n)
	}
	hc.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := hc.Read(make([]byte, 1)); err == nil || isTimeout78(err) {
		t.Fatalf("the half-born link is open: %v", err)
	}
	for i, c := range rest {
		c.SetReadDeadline(time.Now().Add(20 * time.Millisecond))
		if _, err := c.Read(make([]byte, 1)); err == nil || !isTimeout78(err) {
			t.Fatalf("link %d closed: %v", i, err)
		}
	}
}

func isTimeout78(err error) bool {
	ne, ok := err.(net.Error)
	return ok && ne.Timeout()
}
