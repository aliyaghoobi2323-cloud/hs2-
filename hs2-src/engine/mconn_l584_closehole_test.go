package engine

import (
	"bytes"
	"fmt"
	"io"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func l584Keys(t *testing.T, on bool) {
	t.Helper()
	setL612(t, false) // پیوستن l612 جدا آزموده می‌شود
	cs223Keys(t)
	setCloseHS(t, true)
	o1, o2, o3 := mconnSubResend.Load(), keepStallOn.Load(), l584On.Load()
	t.Cleanup(func() { mconnSubResend.Store(o1); keepStallOn.Store(o2); l584On.Store(o3) })
	mconnSubResend.Store(true)
	keepStallOn.Store(true)
	l584On.Store(on)
}

// l584Conn: a lite conn with two subs and no writers: what is pushed stays
// queued, so every step is exact.
func l584Conn(iran, call bool) *mConn {
	m := &mConn{lite: true, iran: iran, mode: planeLight}
	m.sendCond.L = &m.mu
	if call {
		m.callLikeAt = time.Now()
	}
	m.addSubLocked(nil, nil, false)
	m.addSubLocked(nil, nil, false)
	return m
}

func (m *mConn) l584Send(t *testing.T, n int) {
	t.Helper()
	c := getChunkN(mRecData, mDataHdr+n)
	c.n = n
	if err := m.sendLocked(c); err != nil {
		t.Fatal(err)
	}
}

func (m *mConn) l584Give(s *msub) {
	if m.iran {
		m.closeReqLocked(s)
		m.setPrimaryLocked()
		return
	}
	m.mu.Unlock()
	m.onCloseReq(s)
	m.mu.Lock()
}

func l584Offs(s *msub) (o []uint64) {
	for _, c := range s.q {
		if c.seq() {
			o = append(o, c.off)
		}
	}
	return
}

// Call 23 of lab3 l583 HQ-Q-b, step by step: sub 1 is given up, [320,480)
// goes on the mute sub 0 alone, sub 2 joins and is given up at once,
// [480,640) goes on sub 0 alone, sub 3 joins. Key off: no other sub ever gets
// the two chunks. Key on: each is on the sub that joined next, once.
func TestL584TwoCloseReqs(t *testing.T) {
	for _, on := range []bool{false, true} {
		for _, iran := range []bool{true, false} {
			for _, call := range []bool{true, false} {
				t.Run(fmt.Sprintf("on=%v/iran=%v/call=%v", on, iran, call), func(t *testing.T) {
					l584Keys(t, on)
					m := l584Conn(iran, call)
					m.mu.Lock()
					defer m.mu.Unlock()
					m.l584Send(t, 160)
					m.l584Send(t, 160)
					m.l584Give(m.subs[1])
					m.l584Send(t, 160)
					s2 := m.addSubLocked(nil, nil, false)
					m.l584Give(s2)
					m.l584Send(t, 160)
					s3 := m.addSubLocked(nil, nil, false)
					m.l584Send(t, 160)
					g2, g3 := fmt.Sprint(l584Offs(s2)), fmt.Sprint(l584Offs(s3))
					w2, w3 := "[]", "[640]"
					if on {
						w2, w3 = "[320]", "[480 640]"
					}
					if g2 != w2 || g3 != w3 {
						t.Fatalf("sub 2 has %s (want %s), sub 3 has %s (want %s)", g2, w2, g3, w3)
					}
				})
			}
		}
	}
}

// A chunk only the given-up sub had goes on the live sub at the give-up; a
// chunk with a second copy, or one the peer proved read, does not. A holder
// gone silent counts as none at the join.
func TestL584OnlyCopyAndSilent(t *testing.T) {
	for _, on := range []bool{false, true} {
		l584Keys(t, on)
		m := l584Conn(true, true)
		m.mu.Lock()
		m.l584Send(t, 100) // both
		m.subs[0].retired = true
		m.l584Send(t, 100) // sub 1 only
		m.l584Send(t, 100) // sub 1 only, proven
		m.subs[1].q[2].acked = true
		m.subs[0].retired = false
		m.l584Give(m.subs[1])
		want := "[0]"
		if on {
			want = "[100 0]"
		}
		if g := fmt.Sprint(l584Offs(m.subs[0])); g != want {
			t.Fatalf("on=%v: sub 0 has %s, want %s", on, g, want)
		}
		for _, s := range m.subs {
			s.lastRecv.Store(monoNano(time.Now().Add(-time.Second)))
		}
		want = "[]"
		if on {
			want = "[0 100]"
		}
		if g := fmt.Sprint(l584Offs(m.addSubLocked(nil, nil, false))); g != want {
			t.Fatalf("on=%v: the joining sub has %s, want %s", on, g, want)
		}
		if g := l584Offs(m.addSubLocked(nil, nil, false)); g != nil {
			t.Fatalf("on=%v: a second join took %v again", on, g)
		}
		m.mu.Unlock()
	}
}

// A FIN sent between the give-up and the join has no length and ends at the
// give-up's own offset: it goes on the joining sub too.
func TestL584Fin(t *testing.T) {
	for _, on := range []bool{false, true} {
		l584Keys(t, on)
		m := l584Conn(true, true)
		m.mu.Lock()
		m.l584Send(t, 100)
		for _, c := range m.subs[1].q {
			c.acked = true
		}
		m.l584Give(m.subs[1])
		f := getChunk(mRecFin)
		f.setOff(m.sendOff)
		m.pushAllLocked(f)
		q := m.addSubLocked(nil, nil, false).q
		if got := len(q) == 1 && q[0] == f; got != on {
			t.Fatalf("on=%v: the joining sub has the FIN: %v", on, got)
		}
		m.mu.Unlock()
	}
}

func l584Join(m *mConn, avoid ...any) {
	m.mu.Lock()
	m.lightOpening = true
	m.mu.Unlock()
	m.openLight(avoid)
}

// Both ends live, sub 0 muted on the sender's side: the bytes written after
// the give-up reach the peer over the joining sub. kill: sub 0's link dies
// before the join (a CLOSE-REQ together with another sub's death).
func TestL584EndToEnd(t *testing.T) {
	for _, call := range []bool{true, false} {
		for _, up := range []bool{true, false} {
			for _, kill := range []bool{false, true} {
				for _, on := range []bool{false, true} {
					t.Run(fmt.Sprintf("call=%v/up=%v/kill=%v/on=%v", call, up, kill, on), func(t *testing.T) {
						l584Keys(t, on)
						n, iran, exit, _ := newCrossPair(t)
						if call {
							for _, m := range []*mConn{iran, exit} {
								m.mu.Lock()
								m.callLikeAt = time.Now()
								m.mu.Unlock()
							}
						}
						from, to, end := iran, exit, n.link(0).iran
						if !up {
							from, to, end = exit, iran, n.link(0).exit
						}
						rel := end.hold()
						defer rel()
						s1 := subIdx(iran, 1)
						iran.mu.Lock()
						iran.lightRetryAt = time.Now().Add(time.Hour) // only the test opens
						iran.closeReqLocked(s1)
						iran.setPrimaryLocked()
						iran.mu.Unlock()
						mWaitFor(t, "the give-up on both sides", time.Second, func() bool { return liveSubs(iran) == 1 && liveSubs(exit) == 1 })
						for _, m := range []*mConn{iran, exit} {
							subIdx(m, 0).lastRecv.Store(monoNano(time.Now())) // mute only just: rc15f sees nothing yet
						}
						msg := randBytes(700, 584)
						if err := xfer(from, msg, 700, 0); err != nil {
							t.Fatal(err)
						}
						if kill {
							n.link(0).iran.Close()
							n.link(0).exit.Close()
						}
						l584Join(iran, 0)
						got := make(chan error, 1)
						go func() { got <- readN(to, msg) }()
						select {
						case err := <-got:
							if err != nil && !kill {
								t.Fatal(err)
							}
							if !on && !kill {
								t.Fatal("key off: arrived without sub 0: the test shows nothing")
							}
							t.Logf("read: %v", err)
						case <-time.After(700 * time.Millisecond):
							if on || kill {
								t.Fatal("stuck behind sub 0")
							}
							rel()
							if err := <-got; err != nil {
								t.Fatal(err)
							}
						}
					})
				}
			}
		}
	}
}

// Random give-ups, link deaths and stalls, often back to back: every byte
// read is the right one, at its place, once; a connection either delivers
// everything or ends, it never hangs.
func TestL584Fuzz(t *testing.T) {
	l584Keys(t, true)
	setL669(t, l669On.Load(), 2*time.Second) // l669: خارج بی‌زیراتصال پیش از مهلت ۱۵ ثانیهٔ این آزمون پایان بگیرد
	seeds := 24
	if testing.Short() {
		seeds = 6
	}
	var whole, ended atomic.Int64
	c0, a0 := l584Stat.chunks.Load(), l584Stat.arms.Load()
	s0 := envIntDef("L669_SEED0", 0) // l669: تکرار انبوه با بذرهای دیگر
	seeds = envIntDef("L669_SEEDS", seeds)
	tl := l669TraceLog(t)
	for seed := s0; seed < s0+seeds; seed++ {
		n, iran, exit := newLitePair(t)
		tl.start(iran, exit)
		r := rand.New(rand.NewPCG(uint64(seed), 584))
		ms := []*mConn{iran, exit}
		stop := make(chan struct{})
		var ww, rw sync.WaitGroup
		var data, got [2][]byte
		for i := range ms {
			data[i] = randBytes(1<<20, uint64(seed*2+i))
			sz := 100 + r.IntN(900)
			ww.Add(1)
			go func() {
				defer ww.Done()
				off := 0
				defer func() { data[i] = data[i][:off]; ms[i].CloseWrite() }()
				for off+sz < len(data[i]) {
					select {
					case <-stop:
						return
					case <-time.After(5 * time.Millisecond):
					}
					if _, err := ms[i].Write(data[i][off : off+sz]); err != nil {
						return
					}
					off += sz
				}
			}()
			rw.Add(1)
			go func() { defer rw.Done(); got[i], _ = io.ReadAll(ms[1-i]) }()
		}
		for op := 0; op < 60; op++ {
			if op%3 != 0 { // two of three ops follow at once
				time.Sleep(time.Duration(r.IntN(30)) * time.Millisecond)
			}
			for _, m := range ms {
				m.mu.Lock()
				if seed%2 == 0 {
					m.callLikeAt = time.Now()
				}
				m.mu.Unlock()
			}
			iran.mu.Lock()
			var live []*msub
			for _, s := range iran.subs {
				if !s.retired && !s.dead {
					live = append(live, s)
				}
			}
			var s *msub
			if len(live) > 0 {
				s = live[r.IntN(len(live))]
			}
			k := r.IntN(10)
			open := false
			switch {
			case len(live) < 2:
				open = !iran.lightOpening && !iran.ended
				iran.lightOpening = iran.lightOpening || open
			case k < 5:
				iran.closeReqLocked(s)
				iran.setPrimaryLocked()
				iran.refreshLiteDualLocked()
			}
			iran.mu.Unlock()
			switch {
			case open:
				go iran.openLight(nil)
			case s == nil || len(live) < 2 || k < 5:
			case k < 7:
				n.link(s.idx).iran.Close()
				n.link(s.idx).exit.Close()
			case k < 9:
				n.link(s.idx).iran.stall(time.Duration(20+r.IntN(300)) * time.Millisecond)
			default:
				n.link(s.idx).exit.stall(time.Duration(20+r.IntN(300)) * time.Millisecond)
			}
		}
		close(stop)
		done := make(chan struct{})
		go func() { ww.Wait(); rw.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(15 * time.Second):
			l669Dump(t, tl, iran, exit)
			t.Fatalf("seed %d: hangs (iran %v, exit %v)", seed, iran.err, exit.err)
		}
		all := true
		for i := range got {
			if !bytes.HasPrefix(data[i], got[i]) {
				t.Fatalf("seed %d dir %d: wrong bytes in %d of %d", seed, i, len(got[i]), len(data[i]))
			}
			all = all && len(got[i]) == len(data[i])
		}
		if all {
			whole.Add(1)
		} else {
			ended.Add(1)
			t.Logf("seed %d: ended early: iran %v, exit %v (%d/%d, %d/%d)", seed, iran.err, exit.err, len(got[0]), len(data[0]), len(got[1]), len(data[1]))
		}
		closeAndWait(t, iran, exit)
	}
	t.Logf("whole %d, ended %d, give-ups %d, chunks resent %d", whole.Load(), ended.Load(), l584Stat.arms.Load()-a0, l584Stat.chunks.Load()-c0)
	if l584Stat.chunks.Load() == c0 {
		t.Fatal("the key never resent anything")
	}
}
