package engine

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"slices"
	"sync"
	"testing"
	"time"
)

// Tests of l562 HS2_L562_RAWUP (mconn_l562_rawup.go).

func setL562RawUp(t *testing.T, on bool) {
	t.Helper()
	old := l562RawUp.Load()
	l562RawUp.Store(on)
	t.Cleanup(func() { l562RawUp.Store(old) })
	setDeadlineFix(t, true)
	setUpgSafe(t, true)
	o1, o2, o3 := mconnSubResend.Load(), stripeResend.Load(), keepStallOn.Load() // production's sub resend
	t.Cleanup(func() { mconnSubResend.Store(o1); stripeResend.Store(o2); keepStallOn.Store(o3) })
	mconnSubResend.Store(true)
	stripeResend.Store(true)
	keepStallOn.Store(true)
}

// l562Buf: a buffer the test may look at while the sink still writes.
type l562Buf struct {
	mu sync.Mutex
	b  []byte
}

func (b *l562Buf) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.b = append(b.b, p...)
	return len(p), nil
}

func (b *l562Buf) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.b)
}

func (b *l562Buf) Len() int { return len(b.Bytes()) }

// l562Sink reads a side to its end and keeps what it got.
func l562Sink(m *mConn) (*l562Buf, chan error) {
	b, e := &l562Buf{}, make(chan error, 1)
	go func() {
		_, err := io.Copy(b, m)
		e <- err
	}()
	return b, e
}

// l562Half: the HB14/da994d state. 300 raw bytes went each way (the exit's
// vanish on the way with lostRaw), the exit answered the UPGRADE, and Iran's
// UPACK vanished on both subs. Iran then has a live third sub.
func l562Half(t *testing.T, on, lostRaw bool, up, down []byte) (n *tNet, iran, exit *mConn, iBuf, xBuf *l562Buf, iErr chan error) {
	setL562RawUp(t, on)
	n, iran, exit = newRawPair(t)
	iBuf, iErr = l562Sink(iran)
	xBuf, _ = l562Sink(exit)
	n.link(0).exit.drop.Store(lostRaw)
	if _, err := iran.Write(up[:300]); err != nil {
		t.Fatal(err)
	}
	if _, err := exit.Write(down[:300]); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "the raw bytes", 2*time.Second, func() bool {
		return exit.rawRecvd.Load() == 300 && (lostRaw || iran.rawRecvd.Load() == 300)
	})
	hold := make(chan struct{})
	n.hook = func(l *tLink) {
		if l.key == 1 {
			l.exit.gate.Store(&hold) // the exit's reply waits until the cut
		}
	}
	forceUpgrade(iran)
	mWaitFor(t, "UPGRADE at the exit", 2*time.Second, func() bool {
		exit.mu.Lock()
		defer exit.mu.Unlock()
		return exit.upgraded && !exit.rawW.Load() && !exit.rawR.Load()
	})
	n.link(0).iran.drop.Store(true) // the cut, Iran -> exit
	n.link(1).iran.drop.Store(true)
	close(hold) // the reply was already past it
	mWaitFor(t, "Iran's step 3", 2*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return !iran.handshaking && !iran.rawW.Load()
	})
	iran.mu.Lock()
	iran.lightOpening = true
	iran.mu.Unlock()
	iran.openLight(nil)
	mWaitFor(t, "the third sub", 2*time.Second, func() bool { return liveSubs(exit) == 3 })
	exit.mu.Lock()
	hs := exit.handshaking
	exit.mu.Unlock()
	if !hs {
		t.Fatal("the exit's handshake is over: the test no longer shows the state")
	}
	return
}

func l562Next(m *mConn) uint64 {
	m.r.mu.Lock()
	defer m.r.mu.Unlock()
	return m.r.next
}

func l562Ended(m *mConn) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ended
}

// The raw first sub dies while the exit waits for an UPACK that was lost:
// key off the connection ends with a live sub left, key on every byte comes.
func TestL562RawUpFirstSubDies(t *testing.T) {
	for _, on := range []bool{false, true} {
		up, down := randBytes(60000, 5622), randBytes(90000, 5623)
		n, iran, exit, iBuf, xBuf, _ := l562Half(t, on, false, up, down)
		k0 := l562RawStat.kept.Load()
		n.link(0).exit.Close() // the link's timeout ends the subs on it
		n.link(1).exit.Close()
		if !on {
			mWaitFor(t, "the exit's end (key off)", 2*time.Second, func() bool { return l562Ended(exit) })
			continue
		}
		for end := time.Now().Add(2 * time.Second); l562RawStat.kept.Load() == k0; time.Sleep(5 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("not survived: refused %d, exit %s | iran %s", l562RawStat.refused.Load(), rawStateOf(exit), rawStateOf(iran))
			}
		}
		// both sides know both deaths
		mWaitFor(t, "both deaths on both sides", 2*time.Second, func() bool {
			for _, m := range []*mConn{iran, exit} {
				m.mu.Lock()
				dead := true
				for _, x := range m.subs {
					dead = dead && x.idx > 1
				}
				m.mu.Unlock()
				if !dead {
					return false
				}
			}
			return true
		})
		if l562Ended(iran) || l562Ended(exit) {
			t.Fatalf("ended after the deaths: iran %v, exit %v", l562Ended(iran), l562Ended(exit))
		}
		both(t, func() error { return xfer(iran, up[300:], 3000, 0) }, func() error { return xfer(exit, down[300:], 5000, 0) })
		mWaitFor(t, "all bytes both ways", 5*time.Second, func() bool {
			return l562Next(iran) == uint64(len(down)) && l562Next(exit) == uint64(len(up)) || l562Ended(iran) || l562Ended(exit)
		})
		iran.Close()
		mWaitFor(t, "the end", 3*time.Second, func() bool { return l562Ended(iran) && l562Ended(exit) })
		time.Sleep(50 * time.Millisecond)
		if !bytes.Equal(iBuf.Bytes(), down) || !bytes.Equal(xBuf.Bytes(), up) {
			t.Fatalf("got %d of %d down, %d of %d up", iBuf.Len(), len(down), xBuf.Len(), len(up))
		}
	}
}

// The exit's raw bytes never reached Iran: the exit cannot know, Iran must
// end without having delivered one wrong byte.
func TestL562RawUpLostRawBytes(t *testing.T) {
	up, down := randBytes(3000, 5624), randBytes(30000, 5625)
	n, _, exit, iBuf, _, iErr := l562Half(t, true, true, up, down)
	n.link(0).exit.Close()
	n.link(1).exit.Close()
	xfer(exit, down[300:], 5000, 0)
	select {
	case <-iErr:
	case <-time.After(5 * time.Second):
		t.Fatal("Iran goes on although 300 raw bytes are gone")
	}
	if iBuf.Len() != 0 {
		t.Fatalf("Iran delivered %d bytes past a hole", iBuf.Len())
	}
}

// Refused while Iran's raw bytes are not all read, and before our reply; a
// repeated UPGRADE is still answered with the same boundary afterwards.
func TestL562RawUpRules(t *testing.T) {
	setL562RawUp(t, true)
	mk := func() (*mConn, *msub, *msub) {
		m := newMConnExitRaw(56)
		a, b := ksSubN(m, 0), ksSubN(m, 1)
		m.subs = []*msub{b}
		m.raw1, m.upgraded, m.handshaking = a, true, true
		m.hsBi, m.hsBk = 300, 70
		m.rLimit.Store(300)
		m.rawRecvd.Store(300)
		m.rawW.Store(false)
		m.rawR.Store(false)
		return m, a, b
	}
	for name, set := range map[string]func(m *mConn){
		"raw bytes unread": func(m *mConn) { m.rawRecvd.Store(299) },
		"reader still raw": func(m *mConn) { m.rawR.Store(true) },
		"no reply yet":     func(m *mConn) { m.rawW.Store(true) },
		"closing":          func(m *mConn) { m.closing = true },
		"iran":             func(m *mConn) { m.iran = true },
	} {
		m, a, _ := mk()
		set(m)
		m.mu.Lock()
		if m.l562RawUpLocked(a) || !m.handshaking {
			t.Errorf("%s: kept", name)
		}
		m.mu.Unlock()
	}
	m, a, b := mk()
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.l562RawUpLocked(b) {
		t.Error("the second sub's death taken for the first's")
	}
	if !m.l562RawUpLocked(a) || m.handshaking {
		t.Fatal("not kept")
	}
	if m.upgSafeRepeatLocked(b, 300) || len(b.q) != 1 || b.q[0].kind != mRecUpgrade || b.q[0].off != 70 {
		t.Fatalf("repeated UPGRADE not answered with Bk (%d queued)", len(b.q))
	}
}

// Iran's repeat of a lost UPGRADE asks for a link that is heard.
func TestL562RawUpReopenLive(t *testing.T) {
	for _, on := range []bool{false, true} {
		setL562RawUp(t, on)
		n, iran, exit := newRawPair(t)
		l562Sink(iran)
		l562Sink(exit)
		n.hook = func(l *tLink) {
			if l.key == 1 {
				l.iran.failW.Store(true) // the UPGRADE's sub dies
			}
		}
		forceUpgrade(iran)
		mWaitFor(t, "the repeat's sub", 3*time.Second, func() bool { return n.link(2) != nil })
		if _, got := l480TakeLive(n.link(2).avoid); got != on {
			t.Fatalf("key %v: live link asked for %v", on, got)
		}
	}
}

// Iran's raw first sub ends before the exit's Bk came (HR44: silent ends
// after the cut). Key on: with every raw byte here the records go on; with
// raw bytes lost, or key off, the old end and never a wrong byte.
func TestL562RawUpIranWaitsForBk(t *testing.T) {
	for _, c := range []struct{ on, lost bool }{{false, false}, {true, false}, {true, true}} {
		up, down := randBytes(60000, 5626), randBytes(90000, 5627)
		setL562RawUp(t, c.on)
		n, iran, exit := newRawPair(t)
		iBuf, iErr := l562Sink(iran)
		xBuf, _ := l562Sink(exit)
		n.link(0).exit.drop.Store(c.lost)
		if _, err := iran.Write(up[:300]); err != nil {
			t.Fatal(err)
		}
		if _, err := exit.Write(down[:300]); err != nil {
			t.Fatal(err)
		}
		mWaitFor(t, "the raw bytes", 2*time.Second, func() bool {
			return exit.rawRecvd.Load() == 300 && (c.lost || iran.rawRecvd.Load() == 300)
		})
		hold := make(chan struct{})
		n.hook = func(l *tLink) {
			if l.key == 1 {
				l.exit.gate.Store(&hold)
			}
		}
		forceUpgrade(iran)
		mWaitFor(t, "UPGRADE at the exit", 2*time.Second, func() bool {
			exit.mu.Lock()
			defer exit.mu.Unlock()
			return exit.upgraded && !exit.rawW.Load() && !exit.rawR.Load()
		})
		w0 := l562RawStat.wait.Load()
		n.link(0).iran.Close()
		if !c.on {
			mWaitFor(t, "Iran's end (key off)", 2*time.Second, func() bool { return l562Ended(iran) })
			close(hold)
			continue
		}
		mWaitFor(t, "Iran waits", 2*time.Second, func() bool { return l562RawStat.wait.Load() == w0+1 })
		close(hold)
		if c.lost {
			select {
			case <-iErr:
			case <-time.After(5 * time.Second):
				t.Fatal("Iran goes on although 300 raw bytes are gone")
			}
			if iBuf.Len() != 0 {
				t.Fatalf("Iran delivered %d bytes past a hole", iBuf.Len())
			}
			continue
		}
		mWaitFor(t, "the handshake", 2*time.Second, func() bool {
			iran.mu.Lock()
			defer iran.mu.Unlock()
			return !iran.handshaking && !iran.rawR.Load()
		})
		both(t, func() error { return xfer(iran, up[300:], 3000, 0) }, func() error { return xfer(exit, down[300:], 5000, 0) })
		mWaitFor(t, "all bytes", 5*time.Second, func() bool {
			return iBuf.Len() == len(down) && xBuf.Len() == len(up) || l562Ended(iran) || l562Ended(exit)
		})
		if !bytes.Equal(iBuf.Bytes(), down) || !bytes.Equal(xBuf.Bytes(), up) {
			t.Fatalf("got %d of %d down, %d of %d up; iran %s | exit %s", iBuf.Len(), len(down), xBuf.Len(), len(up), rawStateOf(iran), rawStateOf(exit))
		}
	}
}

// MR55: the UPGRADE is lost on a cut link that stays up. Iran's raw sub ends:
// Iran asks again on a fresh sub at once, not after the first ask's sub died.
func TestL562RawUpAsksAgain(t *testing.T) {
	up, down := randBytes(40000, 5628), randBytes(50000, 5629)
	setL562RawUp(t, true)
	n, iran, exit := newRawPair(t)
	xBuf, _ := l562Sink(exit)
	if _, err := iran.Write(up[:300]); err != nil {
		t.Fatal(err)
	}
	go exit.Write(down[:300]) // the pipe blocks until Iran reads
	first := make([]byte, 300)
	if _, err := io.ReadFull(iran, first); err != nil || !bytes.Equal(first, down[:300]) {
		t.Fatal("the raw bytes", err)
	}
	mWaitFor(t, "the raw bytes at the exit", 2*time.Second, func() bool { return exit.rawRecvd.Load() == 300 })
	n.hook = func(l *tLink) {
		if l.key == 1 {
			l.iran.drop.Store(true) // the UPGRADE vanishes, the sub lives
		}
	}
	forceUpgrade(iran)
	mWaitFor(t, "Iran's step 1", 2*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return iran.handshaking
	})
	a0 := l562RawStat.ask.Load()
	raw := n.link(0).iran
	raw.drop.Store(true)
	raw.Conn = l562DeadRead{raw.Conn} // no reader is on it: Iran's end of the link fails, the exit sees nothing
	iBuf, _ := l562Sink(iran)
	mWaitFor(t, "the second ask", 2*time.Second, func() bool { return l562RawStat.ask.Load() == a0+1 })
	mWaitFor(t, "the handshake", 3*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return !iran.handshaking && !iran.rawR.Load()
	})
	n.link(1).iran.Close() // the cut link's timeout: what rode only there is resent
	mWaitFor(t, "the dead subs gone", 2*time.Second, func() bool {
		for _, m := range []*mConn{iran, exit} {
			m.mu.Lock()
			bad := len(m.subs) == 0
			for _, x := range m.subs {
				bad = bad || x.idx == 1 || m == iran && x == m.raw1
			}
			m.mu.Unlock()
			if bad {
				return false
			}
		}
		return true
	})
	both(t, func() error { return xfer(iran, up[300:], 3000, 0) }, func() error { return xfer(exit, down[300:], 5000, 0) })
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if iBuf.Len() == len(down)-300 && xBuf.Len() == len(up) || l562Ended(iran) || l562Ended(exit) {
			break
		}
	}
	if !bytes.Equal(iBuf.Bytes(), down[300:]) || !bytes.Equal(xBuf.Bytes(), up) {
		t.Fatalf("got %d of %d down, %d of %d up; iran %s | exit %s", iBuf.Len(), len(down)-300, xBuf.Len(), len(up), rawStateOf(iran), rawStateOf(exit))
	}
}

type l562DeadRead struct{ net.Conn }

func (l562DeadRead) Read([]byte) (int, error) { return 0, io.ErrUnexpectedEOF }

func TestL562RawUpAskDelay(t *testing.T) {
	for _, c := range []struct {
		srtt time.Duration
		ok   bool
		want time.Duration
	}{
		{0, false, l562AskDef}, {0, true, l562AskDef}, {75 * time.Millisecond, true, 1500 * time.Millisecond},
		{10 * time.Millisecond, true, l562AskMin}, {time.Second, true, l562AskMax},
	} {
		if d := l562AskDelay(c.srtt, c.ok); d != c.want {
			t.Errorf("srtt %v ok %v: %v, want %v", c.srtt, c.ok, d, c.want)
		}
	}
}

// l562Ask: a raw pair with 300 raw bytes each way; hook sees every later link.
func l562Ask(t *testing.T, on, exitOld bool, up, down []byte, hook func(*tLink)) (n *tNet, iran, exit *mConn, iBuf, xBuf *l562Buf) {
	setL562RawUp(t, on)
	n, iran, exit = newRawPair(t)
	exit.mu.Lock()
	exit.upgOld = exitOld
	exit.mu.Unlock()
	iBuf, _ = l562Sink(iran)
	xBuf, _ = l562Sink(exit)
	if _, err := iran.Write(up[:300]); err != nil {
		t.Fatal(err)
	}
	if _, err := exit.Write(down[:300]); err != nil {
		t.Fatal(err)
	}
	mWaitFor(t, "the raw bytes", 2*time.Second, func() bool { return exit.rawRecvd.Load() == 300 && iran.rawRecvd.Load() == 300 })
	n.hook = hook
	forceUpgrade(iran)
	mWaitFor(t, "Iran's step 1", 2*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return iran.handshaking
	})
	return
}

func l562Asks(m *mConn) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.hsAsks
}

// l562AllBytes sends the rest both ways and wants exactly up and down.
func l562AllBytes(t *testing.T, iran, exit *mConn, iBuf, xBuf *l562Buf, up, down []byte) {
	t.Helper()
	both(t, func() error { return xfer(iran, up[300:], 3000, 0) }, func() error { return xfer(exit, down[300:], 5000, 0) })
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if iBuf.Len() == len(down) && xBuf.Len() == len(up) || l562Ended(iran) || l562Ended(exit) {
			break
		}
	}
	time.Sleep(50 * time.Millisecond) // nothing extra comes
	if !bytes.Equal(iBuf.Bytes(), down) || !bytes.Equal(xBuf.Bytes(), up) {
		t.Fatalf("got %d of %d down, %d of %d up; iran %s | exit %s", iBuf.Len(), len(down), xBuf.Len(), len(up), rawStateOf(iran), rawStateOf(exit))
	}
}

// The UPGRADE vanishes on a cut link and no sub dies: Iran asks again within
// 1.5 s on a link heard lately. Key off: still in the handshake after 2.2 s.
func TestL562RawUpEarlyLostUpgrade(t *testing.T) {
	for _, on := range []bool{false, true} {
		up, down := randBytes(40000, 5630), randBytes(50000, 5631)
		n, iran, exit, iBuf, xBuf := l562Ask(t, on, false, up, down, func(l *tLink) {
			if l.key == 1 {
				l.iran.drop.Store(true)
			}
		})
		if !on {
			time.Sleep(2200 * time.Millisecond)
			if hsOver(iran) || n.link(2) != nil {
				t.Fatal("key off: something asked again")
			}
			iran.Close()
			continue
		}
		mWaitFor(t, "the handshake", 2500*time.Millisecond, func() bool { return hsOver(iran) && hsOver(exit) })
		if _, live := l480TakeLive(n.link(2).avoid); !live || l562Asks(iran) != 1 {
			t.Fatalf("live link asked for %v, asks %d", live, l562Asks(iran))
		}
		n.link(1).iran.Close() // what rode only there is resent
		mWaitFor(t, "sub 1 gone on both sides", 2*time.Second, func() bool { return liveSubs(iran) == 2 && liveSubs(exit) == 2 })
		l562AllBytes(t, iran, exit, iBuf, xBuf, up, down)
	}
}

// The first UPGRADE was only late: it reaches the exit after the second one
// finished the handshake. With an exit that knows b449j's repeat and one that
// does not.
func TestL562RawUpEarlyBothLate(t *testing.T) {
	for _, old := range []bool{false, true} {
		up, down := randBytes(40000, 5632), randBytes(50000, 5633)
		hold := make(chan struct{})
		n, iran, exit, iBuf, xBuf := l562Ask(t, true, old, up, down, func(l *tLink) {
			if l.key == 1 {
				l.iran.gate.Store(&hold)
			}
		})
		mWaitFor(t, "the handshake by the second UPGRADE", 2500*time.Millisecond, func() bool { return hsOver(iran) && hsOver(exit) })
		close(hold)
		time.Sleep(50 * time.Millisecond)
		if l562Ended(iran) || l562Ended(exit) || n.link(2) == nil {
			t.Fatalf("exit old %v: ended by the late UPGRADE: iran %s | exit %s", old, rawStateOf(iran), rawStateOf(exit))
		}
		l562AllBytes(t, iran, exit, iBuf, xBuf, up, down)
	}
}

// Both UPGRADEs reach the exit in its handshake, and both of its answers
// reach Iran late: the second Bk changes nothing.
func TestL562RawUpEarlyDuplicateBk(t *testing.T) {
	up, down := randBytes(40000, 5634), randBytes(50000, 5635)
	hold := make(chan struct{})
	r0 := b449jStat.reply.Load()
	_, iran, exit, iBuf, xBuf := l562Ask(t, true, false, up, down, func(l *tLink) { l.exit.gate.Store(&hold) })
	mWaitFor(t, "the exit's second answer", 2500*time.Millisecond, func() bool { return b449jStat.reply.Load() > r0 })
	if hsOver(iran) {
		t.Fatal("no answer was let through yet")
	}
	close(hold)
	mWaitFor(t, "the handshake", 2*time.Second, func() bool { return hsOver(iran) && hsOver(exit) })
	l562AllBytes(t, iran, exit, iBuf, xBuf, up, down)
}

// The UPGRADE is lost, the early one is answered, and then every UPACK is
// lost and the raw sub dies at the exit: the connection lives on a fresh sub.
func TestL562RawUpEarlyLostUpAck(t *testing.T) {
	up, down := randBytes(40000, 5636), randBytes(50000, 5637)
	hold := make(chan struct{})
	n, iran, exit, iBuf, xBuf := l562Ask(t, true, false, up, down, func(l *tLink) {
		if l.key == 1 {
			l.iran.drop.Store(true)
		} else if l.key == 2 {
			l.exit.gate.Store(&hold)
		}
	})
	mWaitFor(t, "the exit's step 2", 2500*time.Millisecond, func() bool {
		exit.mu.Lock()
		defer exit.mu.Unlock()
		return exit.upgraded && !exit.rawW.Load() && !exit.rawR.Load()
	})
	n.link(0).iran.drop.Store(true)
	n.link(2).iran.drop.Store(true)
	close(hold)
	mWaitFor(t, "Iran's step 3", 2*time.Second, func() bool { return hsOver(iran) })
	iran.mu.Lock()
	iran.lightOpening = true
	iran.mu.Unlock()
	iran.openLight(nil)
	mWaitFor(t, "a fresh sub", 2*time.Second, func() bool { return liveSubs(exit) == 4 })
	if hsOver(exit) {
		t.Fatal("the exit got an UPACK: the test no longer shows the state")
	}
	k0 := l562RawStat.kept.Load()
	for i := 0; i < 3; i++ {
		n.link(i).exit.Close()
	}
	mWaitFor(t, "the raw sub's death kept", 2*time.Second, func() bool { return l562RawStat.kept.Load() == k0+1 })
	mWaitFor(t, "the dead subs gone", 2*time.Second, func() bool { // Iran may have opened others
		for _, m := range []*mConn{iran, exit} {
			m.mu.Lock()
			bad := len(m.subs) == 0
			for _, x := range m.subs {
				bad = bad || x.idx <= 2
			}
			m.mu.Unlock()
			if bad {
				return false
			}
		}
		return true
	})
	l562AllBytes(t, iran, exit, iBuf, xBuf, up, down)
}

// l569: the UPGRADE was only late, so the early repeat leaves three healthy
// subs. IDLEKEEP and CUTLOOP (both on) would keep the third for 10 min; it
// goes at the idle limit and two stay, with no reopen, idle or with a trickle
// both ways.
func TestL569ExtraSubGoes(t *testing.T) {
	for _, c := range []string{"idle", "trickle"} {
		t.Run(c, func(t *testing.T) {
			setL560(t, true, 1500*time.Millisecond)
			o := l568On.Load()
			l568On.Store(true)
			t.Cleanup(func() { l568On.Store(o) })
			up, down := randBytes(40000, 5690), randBytes(50000, 5691)
			hold := make(chan struct{})
			n, iran, exit, iBuf, xBuf := l562Ask(t, true, false, up, down, func(l *tLink) {
				if l.key == 1 {
					l.iran.gate.Store(&hold)
				}
			})
			l560FeedBudget(t, 0)
			mWaitFor(t, "the handshake by the second UPGRADE", 2500*time.Millisecond, func() bool { return hsOver(iran) && hsOver(exit) })
			close(hold)
			mWaitFor(t, "three subs", 2*time.Second, func() bool { return liveSubs(iran) == 3 && liveSubs(exit) == 3 })
			x0, up0, down0 := l562RawStat.extra.Load(), 300, 300
			for end := time.Now().Add(7 * time.Second); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
				if c != "trickle" {
					continue
				}
				if _, err := iran.Write(up[up0 : up0+50]); err != nil {
					t.Fatal(err)
				}
				if _, err := exit.Write(down[down0 : down0+50]); err != nil {
					t.Fatal(err)
				}
				up0, down0 = up0+50, down0+50
			}
			if a, b, k := liveSubs(iran), liveSubs(exit), n.link(2) != nil && n.link(3) == nil; a != 2 || b != 2 || !k {
				t.Fatalf("live subs %d/%d three opens only: %v, want 2/2 and true; iran %s", a, b, k, l569State(iran))
			}
			if l562RawStat.extra.Load() != x0+1 {
				t.Fatalf("%d extra closes, want 1", l562RawStat.extra.Load()-x0)
			}
			both(t, func() error { return xfer(iran, up[up0:], 3000, 0) }, func() error { return xfer(exit, down[down0:], 5000, 0) })
			mWaitFor(t, "every byte", 5*time.Second, func() bool { return iBuf.Len() == len(down) && xBuf.Len() == len(up) })
			if !bytes.Equal(iBuf.Bytes(), down) || !bytes.Equal(xBuf.Bytes(), up) {
				t.Fatal("wrong bytes")
			}
		})
	}
}

// l569, rc15p17: the rule for extra subs is for the handshake's own ones only.
// A connection that asked again, came down to two live subs and gets a third
// one later (a replacement: here a plain light open, or l511's for two silent
// links) must keep it: closing the newest is an open/close loop.
func TestL569ExtraOnce(t *testing.T) {
	for _, c := range []string{"open", "idlemove"} {
		t.Run(c, func(t *testing.T) {
			setL560(t, true, 1500*time.Millisecond)
			o, o5 := l568On.Load(), l511On.Load()
			l568On.Store(true)
			l511On.Store(true)
			t.Cleanup(func() { l568On.Store(o); l511On.Store(o5) })
			up, down := randBytes(40000, 5695), randBytes(50000, 5696)
			hold := make(chan struct{})
			n, iran, exit, iBuf, xBuf := l562Ask(t, true, false, up, down, func(l *tLink) {
				if l.key == 1 {
					l.iran.gate.Store(&hold)
				}
			})
			l560FeedBudget(t, 0)
			mWaitFor(t, "the handshake by the second UPGRADE", 2500*time.Millisecond, func() bool { return hsOver(iran) && hsOver(exit) })
			close(hold)
			up0, down0, most := 300, 300, 0
			step := func(d time.Duration) {
				for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
					if _, err := iran.Write(up[up0 : up0+50]); err != nil {
						t.Fatal(err)
					}
					if _, err := exit.Write(down[down0 : down0+50]); err != nil {
						t.Fatal(err)
					}
					up0, down0, most = up0+50, down0+50, max(most, liveSubs(iran))
				}
			}
			x0 := l562RawStat.extra.Load()
			step(6 * time.Second)
			if a := liveSubs(iran); a != 2 || l562RawStat.extra.Load() != x0+1 {
				t.Fatalf("first phase: %d live, %d extra closes, want 2 and 1; iran %s", a, l562RawStat.extra.Load()-x0, l569State(iran))
			}
			opens, most0 := n.count(planeLight), most
			if c == "open" {
				iran.openLight(nil)
			} else {
				old := map[mSub]bool{}
				iran.mu.Lock()
				for _, s := range iran.subs {
					old[s.rw] = true
				}
				iran.mu.Unlock()
				h := func(s *msub, _ int64) bool { return old[s.rw] }
				l511SilentHook.Store(&h)
				t.Cleanup(func() { l511SilentHook.Store(nil) })
				iran.kickMgr()
			}
			mWaitFor(t, "a third sub", 3*time.Second, func() bool { return liveSubs(iran) == 3 || l562RawStat.extra.Load() > x0+1 })
			step(6 * time.Second)
			t.Logf("later: opens +%d extra closes +%d live %d (most before %d)", n.count(planeLight)-opens, l562RawStat.extra.Load()-x0-1, liveSubs(iran), most0)
			if l562RawStat.extra.Load() != x0+1 {
				t.Fatalf("a later third sub closed by the handshake's rule (%d times); iran %s", l562RawStat.extra.Load()-x0-1, l569State(iran))
			}
			both(t, func() error { return xfer(iran, up[up0:], 3000, 0) }, func() error { return xfer(exit, down[down0:], 5000, 0) })
			mWaitFor(t, "every byte", 5*time.Second, func() bool { return iBuf.Len() == len(down) && xBuf.Len() == len(up) })
			if !bytes.Equal(iBuf.Bytes(), down) || !bytes.Equal(xBuf.Bytes(), up) {
				t.Fatal("wrong bytes")
			}
		})
	}
}

// Which sub goes: the one on a cut link, then on a lowered one, then the
// newest; never the primary, never with two live, no repeat, a call or the key
// off.
func TestL569ExtraRules(t *testing.T) {
	setL562RawUp(t, true)
	m := newMConnExitRaw(569)
	m.iran = true
	a, b, c := ksSubN(m, 0), ksSubN(m, 1), ksSubN(m, 2)
	a.key, b.key, c.key = 5690, 5691, 5692
	a.stripe, b.stripe, c.stripe = false, false, false
	m.subs = []*msub{a, b, c}
	who := func() (g []int) {
		m.mu.Lock()
		defer m.mu.Unlock()
		for _, s := range m.subs {
			if s != a && m.l562ExtraLocked(s, a) {
				g = append(g, s.idx)
			}
		}
		return
	}
	is := func(name string, want ...int) {
		t.Helper()
		if g := who(); !slices.Equal(g, want) {
			t.Errorf("%s: closes %v, want %v", name, g, want)
		}
	}
	is("no repeat")
	m.hsAsks = 1
	is("newest", c.idx)
	rescueLow.Store(b.key, true)
	t.Cleanup(func() { rescueLow.Delete(b.key) })
	is("lowered", b.idx)
	t.Run("cut", func(t *testing.T) {
		l569SetCut(t, c.key)
		is("cut", c.idx)
	})
	m.callOn = true
	is("a call")
	m.callOn = false
	l562RawUp.Store(false)
	is("key off")
	l562RawUp.Store(true)
	is("key on again", b.idx)
	c.retired = true
	is("two live")
	c.retired = false
	is("three again: once only")
	m.mu.Lock()
	defer m.mu.Unlock()
	m.hsExtraOff = false
	m.l562ExtraAddLocked()
	if m.hsExtraOff {
		t.Error("a sub added to three live ones ended the rule")
	}
	c.dead, m.handshaking = true, true
	if m.l562ExtraAddLocked(); m.hsExtraOff {
		t.Error("a sub added in the handshake ended the rule")
	}
	m.handshaking = false
	if m.l562ExtraAddLocked(); !m.hsExtraOff {
		t.Error("a sub added to two live ones did not end the rule")
	}
}

// l569SetCut marks a test link cut (and lowered).
func l569SetCut(t *testing.T, key any) {
	o := lbRescueCut
	lbRescueCut = true
	rescueLow.Store(key, true)
	rescueCutLinks.Store(key, true)
	t.Cleanup(func() { lbRescueCut = o; rescueLow.Delete(key); rescueCutLinks.Delete(key) })
}

func l569State(m *mConn) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := time.Now()
	o := fmt.Sprintf("lite=%v mode=%v hs=%v asks=%d stN=%d timer extra=%d kept=%d idleEnd=%d shaky=%d", m.lite, m.mode, m.handshaking, m.hsAsks, m.stN, l562RawStat.extra.Load(), l560Stat.kept.Load(), l560Stat.idleEnd.Load(), l568Stat.shaky.Load())
	for _, x := range m.subs {
		o += fmt.Sprintf(" [%d key=%v prim=%v ret=%v closeHS=%v can=%v idle=%v q=%d cur=%v kept=%v gated=%v]", x.idx, x.key, x == m.primary.Load(), x.retired, x.closeHS, subCloseHS(x.rw), l560IdleFor(x, now).Round(time.Millisecond), len(x.q), x.cur != nil, x.l560Kept, x.gated)
	}
	return o
}
