package engine

import (
	"errors"
	"testing"
	"time"
)

// l540 LASTOPEN: l538's l538RetireAll with a light open in flight at the
// moment the last retired sub goes (lightOpening true), and that open then
// failing (lightOpening false + kick, as openLight does on an error).
func l540RetireAllOpening(t *testing.T, n *tNet, iran, exit *mConn, req, resp []byte) {
	t.Helper()
	iran.mu.Lock()
	iran.lightOpening = true
	iran.mu.Unlock()
	l538RetireAll(t, n, iran, exit, req, resp)
	mWaitFor(t, "iran 0 subs", 2*time.Second, func() bool { return l538Subs(iran) == 0 })
	time.Sleep(200 * time.Millisecond) // the "open" runs on
	iran.mu.Lock()
	iran.lightOpening = false // ... and fails
	iran.mu.Unlock()
	iran.kickMgr()
}

func setL540Open(t *testing.T, on bool) {
	t.Helper()
	o := l540LastOpen.Load()
	t.Cleanup(func() { l540LastOpen.Store(o) })
	l540LastOpen.Store(on)
}

// LASTSUB on, LASTOPEN off: the l538 edge — 0 subs, no end, no new sub.
func TestL540LastOpenStallOff(t *testing.T) {
	rstBigRing(t)
	rstShortGrace(t, time.Second)
	setRst(t, true, true)
	setL537(t, true)
	setL540Open(t, false)
	n, iran, exit := newRstPair(t)
	ls0 := l537Stat.lastSub.Load()
	l540RetireAllOpening(t, n, iran, exit, randBytes(20000, 191), randBytes(30000, 192))
	time.Sleep(2 * time.Second)
	if rstEnded(iran) || l538Subs(iran) != 0 || l537Stat.lastSub.Load() != ls0 {
		t.Fatalf("expected the edge stall: ended %v err %v subs %d lastsub %d->%d", rstEnded(iran), iran.err, l538Subs(iran), ls0, l537Stat.lastSub.Load())
	}
	t.Log("LASTOPEN off: 0 subs, no end after the failed open (the l538 edge)")
	iran.Close()
	exit.Close()
}

// LASTOPEN on, a fresh link there: the rescue joins, both ways byte-exact, once.
func TestL540LastOpenRescued(t *testing.T) {
	rstBigRing(t)
	setRst(t, true, true)
	setL537(t, true)
	setL540Open(t, true)
	n, iran, exit := newRstPair(t)
	r0, all0, join0 := l540OpenStat.ran.Load(), rstStat.allDied.Load(), rstStat.join.Load()
	req, resp := randBytes(20000, 193), randBytes(30000, 194)
	l540RetireAllOpening(t, n, iran, exit, req, resp)
	more, more2 := randBytes(40000, 195), randBytes(50000, 196)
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
	if l540OpenStat.ran.Load() == r0 || rstStat.allDied.Load() == all0 || rstStat.join.Load() == join0 {
		t.Fatalf("lastopen %d->%d, no all-died rescue: %s", r0, l540OpenStat.ran.Load(), rescueRstLogLine())
	}
	t.Logf("LASTOPEN on: rescued after the failed open (%d subs) | %s", l538Subs(iran), rescueRstLogLine())
	closeAndWait(t, iran, exit)
}

// LASTOPEN on, no link: Iran ends with an error instead of the silent stall.
func TestL540LastOpenNoLinkEnds(t *testing.T) {
	rstBigRing(t)
	rstShortGrace(t, time.Second)
	setRst(t, true, true)
	setL537(t, true)
	setL540Open(t, true)
	n, iran, exit := newRstPair(t)
	n.fail.Store(true)
	l540RetireAllOpening(t, n, iran, exit, randBytes(20000, 197), randBytes(20000, 198))
	mWaitFor(t, "iran end", 2*time.Second, func() bool { return rstEnded(iran) })
	if !errors.Is(iran.err, errMConnSubsDied) {
		t.Fatalf("iran err %v, want every sub died", iran.err)
	}
	t.Logf("LASTOPEN on, no link: iran ended: %v", iran.err)
	mWaitFor(t, "exit end", rstGrace+2*time.Second, func() bool { return rstEnded(exit) })
}

// An open that succeeds: the note is dropped, nothing runs.
func TestL540LastOpenNoteDropped(t *testing.T) {
	setL537(t, true)
	setL540Open(t, true)
	m := &mConn{iran: true, lite: true, mode: planeLight, kick: make(chan struct{}, 1)}
	s := &msub{m: m, idx: 3, retired: true}
	m.lightOpening = true
	if m.l537LastRetireLocked(s) || m.l540Pend != s {
		t.Fatal("no note while an open runs")
	}
	if run, d := m.l540LastOpenTickLocked(); run || d != l540PendPoll {
		t.Fatalf("run %v d %v while the open runs", run, d)
	}
	m.subs = []*msub{{m: m, idx: 4}} // the open worked
	m.lightOpening = false
	if run, _ := m.l540LastOpenTickLocked(); run || m.l540Pend != nil {
		t.Fatal("note kept or run with a live sub")
	}
}
