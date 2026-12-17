package engine

import (
	"errors"
	"testing"
	"time"
)

// l538: deterministic end-to-end reproduction of the l537 stall (lab2 t2b /
// q1A): every sub of a heavy conn leaves Iran by retire while bytes are in
// flight both ways. A retired sub's end is clean on Iran (closedCleanLocked),
// so without HS2_L537_LASTSUB the conn keeps 0 subs, never ends and never
// opens another: the reader waits forever. With the key the every-sub-died
// branch runs: rr156 rescue on a fresh link (both directions byte-exact,
// once) or, with no link, the end with an error.

// l538RetireAll: every link swallows what is written on it, req/resp are
// written, every Iran sub is marked retired (as the lite tick / link retire
// does), then every link resets.
func l538RetireAll(t *testing.T, n *tNet, iran, exit *mConn, req, resp []byte) {
	t.Helper()
	n.mu.Lock()
	ls := append([]*tLink(nil), n.links...)
	n.mu.Unlock()
	for _, l := range ls {
		l.iran.drop.Store(true)
		l.exit.drop.Store(true)
	}
	if _, err := iran.Write(req); err != nil {
		t.Fatal(err)
	}
	if _, err := exit.Write(resp); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	iran.mu.Lock()
	for _, s := range iran.subs {
		s.retired = true
	}
	iran.mu.Unlock()
	for _, l := range ls {
		l.iran.Close()
		l.exit.Close()
	}
}

func l538Subs(m *mConn) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.subs)
}

// Key off (rc15p9): the bug. Iran sits with 0 subs, no end, no new sub.
func TestL538LastRetireStallOff(t *testing.T) {
	rstBigRing(t)
	rstShortGrace(t, time.Second)
	setRst(t, true, true)
	setL537(t, false)
	n, iran, exit := newRstPair(t)
	l538RetireAll(t, n, iran, exit, randBytes(20000, 91), randBytes(30000, 92))
	time.Sleep(3 * time.Second) // > rstGrace: the exit has given up by now
	if rstEnded(iran) || l538Subs(iran) != 0 {
		t.Fatalf("expected the l537 stall (0 subs, no end): ended %v err %v subs %d", rstEnded(iran), iran.err, l538Subs(iran))
	}
	t.Logf("key off: iran stuck with 0 subs and no end after 3 s (exit ended %v: %v)", rstEnded(exit), exit.err)
	iran.Close()
	exit.Close()
}

// Key on, a fresh link there: the rescue joins, both directions arrive
// byte-exact and once, the conn goes on.
func TestL538LastRetireRescued(t *testing.T) {
	rstBigRing(t)
	setRst(t, true, true)
	setL537(t, true)
	n, iran, exit := newRstPair(t)
	ls0, all0, join0 := l537Stat.lastSub.Load(), rstStat.allDied.Load(), rstStat.join.Load()
	req, resp := randBytes(20000, 93), randBytes(30000, 94)
	l538RetireAll(t, n, iran, exit, req, resp)
	more, more2 := randBytes(40000, 95), randBytes(50000, 96)
	seq := func(fs ...func() error) func() error {
		return func() error {
			for _, f := range fs {
				if err := f(); err != nil {
					return err
				}
			}
			return nil
		}
	}
	both(t,
		seq(func() error { return readN(exit, req) }, func() error { return readN(exit, more) }),
		seq(func() error { return readN(iran, resp) }, func() error { return readN(iran, more2) }),
		func() error { return xfer(iran, more, 2000, 0) },
		func() error { return xfer(exit, more2, 2000, 0) },
	)
	if rstEnded(iran) || rstEnded(exit) {
		t.Fatalf("conn ended: iran %v exit %v", iran.err, exit.err)
	}
	noExtra(t, iran, exit)
	if l537Stat.lastSub.Load() == ls0 || rstStat.allDied.Load() == all0 || rstStat.join.Load() == join0 {
		t.Fatalf("lastsub %d->%d, no all-died rescue: %s", ls0, l537Stat.lastSub.Load(), rescueRstLogLine())
	}
	if l538Subs(iran) == 0 {
		t.Fatal("rescued conn has no sub")
	}
	t.Logf("key on: rescued on a fresh sub (%d subs) | %s", l538Subs(iran), rescueRstLogLine())
	closeAndWait(t, iran, exit)
}

// Key on, no link can be opened: Iran ends at once with an error (the app
// reconnects), not a silent stall.
func TestL538LastRetireNoLinkEnds(t *testing.T) {
	rstBigRing(t)
	rstShortGrace(t, time.Second)
	setRst(t, true, true)
	setL537(t, true)
	n, iran, exit := newRstPair(t)
	n.fail.Store(true)
	t0 := time.Now()
	l538RetireAll(t, n, iran, exit, randBytes(20000, 97), randBytes(20000, 98))
	mWaitFor(t, "iran end", 2*time.Second, func() bool { return rstEnded(iran) })
	if !errors.Is(iran.err, errMConnSubsDied) {
		t.Fatalf("iran err %v, want every sub died", iran.err)
	}
	t.Logf("key on, no link: iran ended after %v: %v", time.Since(t0).Round(time.Millisecond), iran.err)
	mWaitFor(t, "exit end", rstGrace+2*time.Second, func() bool { return rstEnded(exit) })
}

// Key on, rr156 off (HS2_MCONN_RESCUE_RST=0): no rescue, the end with an error.
func TestL538LastRetireNoRescueEnds(t *testing.T) {
	rstBigRing(t)
	rstShortGrace(t, time.Second)
	setRst(t, false, true)
	setL537(t, true)
	n, iran, exit := newRstPair(t)
	l538RetireAll(t, n, iran, exit, randBytes(20000, 99), randBytes(20000, 100))
	mWaitFor(t, "iran end", 2*time.Second, func() bool { return rstEnded(iran) })
	t.Logf("key on, rescue off: iran ended: %v", iran.err)
	exit.Close()
}
