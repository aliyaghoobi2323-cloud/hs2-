package engine

import (
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// lateFirst: the first RESCUE stands on its link, the retry's is served, then
// the first one arrives. before (if set) runs between the two.
func lateFirst(t *testing.T, before func(*tNet, *mConn, *mConn)) (*tNet, *mConn, *mConn, []byte, []byte, []byte) {
	t.Helper()
	gate := make(chan struct{})
	n, iran, exit, req, resp := rs169Setup(t, &joinHooks{})
	first := n.link(1) == nil
	n.join = func(s *tSub) { // the join itself stands with its link: Kharej numbers it late
		if s == n.link(1).exit {
			<-gate
		}
		exit.attach(s, mconnRoleJoin)
	}
	if !first {
		t.Fatal("a join before the rescue")
	}
	rescueNow(t, iran)
	mid := randBytes(6000, 5)
	if _, err := iran.Write(mid); err != nil {
		t.Fatal(err)
	}
	time.Sleep(30 * time.Millisecond)
	silentRetry(t, iran)
	mWaitFor(t, "the retry served", 2*time.Second, func() bool { return exitServed(exit) })
	mWaitFor(t, "the answer", 2*time.Second, func() bool {
		iran.mu.Lock()
		defer iran.mu.Unlock()
		return iran.rscPhase == 2
	})
	if before != nil {
		before(n, iran, exit)
	}
	rep0 := rs169Stat.repeat.Load()
	close(gate)
	mWaitFor(t, "the late RESCUE", 2*time.Second, func() bool { return rs169Stat.repeat.Load() > rep0 })
	time.Sleep(50 * time.Millisecond)
	return n, iran, exit, req, mid, resp
}

// lateLink holds what s receives until gate opens, then hands it on, its end too.
func lateLink(s *tSub, gate chan struct{}) *tSub {
	a, b := net.Pipe()
	var mu sync.Mutex
	var buf []byte
	end := make(chan struct{})
	go func() {
		defer close(end)
		p := make([]byte, 4096)
		for {
			k, err := s.Read(p)
			mu.Lock()
			buf = append(buf, p[:k]...)
			mu.Unlock()
			if err != nil {
				return
			}
		}
	}()
	<-gate
	go func() { _, _ = io.Copy(s, a); s.Close() }()
	go func() {
		defer a.Close()
		for {
			mu.Lock()
			q := buf
			buf = nil
			mu.Unlock()
			if len(q) > 0 {
				if _, err := a.Write(q); err != nil {
					return
				}
				continue
			}
			select {
			case <-end:
				mu.Lock()
				left := len(buf)
				mu.Unlock()
				if left == 0 {
					return
				}
			case <-time.After(5 * time.Millisecond):
			}
		}
	}()
	return newTSub(b)
}

func rescueLateKey(t *testing.T, on bool) {
	old := rescueLateOn.Swap(on)
	t.Cleanup(func() { rescueLateOn.Store(old) })
}

// Eight connections, each with its first RESCUE after its retry: all go on, byte-exact.
func TestRescueLateFirst8(t *testing.T) {
	rescueLateKey(t, true)
	for i := 0; i < 8; i++ {
		n, iran, exit, req, mid, resp := lateFirst(t, nil)
		if n.link(2).exit.closed.Load() {
			t.Fatalf("conn %d: the join Iran is on was closed", i)
		}
		rs169Finish(t, iran, exit, req, mid, resp)
	}
}

// Key off: the old behaviour, the join Iran is on is closed.
func TestRescueLateOff(t *testing.T) {
	rescueLateKey(t, false)
	n, _, _, _, _, _ := lateFirst(t, nil)
	mWaitFor(t, "Iran's join closed", 2*time.Second, func() bool { return n.link(2).exit.closed.Load() })
}

// Told apart by what each carries: the join Iran is on leads again, and the
// late one's death ends nothing.
func TestRescueLateToldApart(t *testing.T) {
	rescueLateKey(t, true)
	n, iran, exit, req, mid, resp := lateFirst(t, nil)
	l0 := rescueLateStat.late.Load()
	time.Sleep(rescueLateLook + 50*time.Millisecond)
	x := randBytes(500, 9)
	both(t, func() error { return xfer(iran, x, 500, 0) },
		seqF(func() error { return readN(exit, req) }, func() error { return readN(exit, mid) }, func() error { return readN(exit, x) }))
	if rescueLateStat.late.Load() != l0+1 {
		t.Fatal("not told apart")
	}
	exit.mu.Lock()
	p, live := exit.primary.Load(), false
	for _, s := range exit.subs {
		live = live || s == p && s.rw != mSub(n.link(1).exit) && !s.rrAband
	}
	exit.mu.Unlock()
	if !live {
		t.Fatal("the join Iran is on does not lead")
	}
	n.link(1).exit.Close()
	rs169Finish(t, iran, exit, nil, nil, resp)
}

// The late join dies before it is told apart.
func TestRescueLateDies(t *testing.T) {
	rescueLateKey(t, true)
	n, iran, exit, req, mid, resp := lateFirst(t, nil)
	n.link(1).exit.Close()
	mWaitFor(t, "back", 2*time.Second, func() bool { return exit.rscLate.Load() == nil })
	rs169Finish(t, iran, exit, req, mid, resp)
}

// A true retry (the first answer lost): the repeat leads, the earlier join's death ends nothing.
func TestRescueLateTrueRetry(t *testing.T) {
	rescueLateKey(t, true)
	jh := &joinHooks{fs: []func(*tLink){func(l *tLink) { l.exit.drop.Store(true) }}}
	n, iran, exit, req, resp := rs169Setup(t, jh)
	jh.arm.Store(true)
	rescueNow(t, iran)
	mWaitFor(t, "served", 2*time.Second, func() bool { return exitServed(exit) })
	mid := randBytes(6000, 5)
	if _, err := iran.Write(mid); err != nil {
		t.Fatal(err)
	}
	k0 := rescueLateStat.kept.Load()
	silentRetry(t, iran)
	mWaitFor(t, "kept", 2*time.Second, func() bool { return rescueLateStat.kept.Load() > k0 })
	n.link(1).exit.Close()
	n.link(1).iran.Close()
	rs169Finish(t, iran, exit, req, mid, resp)
}

// The same for the records rescue: the first RREC arrives after the retry's was
// served. mid: bytes written between the two (their offsets tell the first one
// apart), or none (the offsets are equal).
func TestRescueLateRec(t *testing.T) {
	for _, c := range []struct {
		name     string
		mid      int
		on, want bool
	}{{"newer", 6000, true, true}, {"equal", 0, true, true}, {"newer-off", 6000, false, false}, {"equal-off", 0, false, false}} {
		t.Run(c.name, func(t *testing.T) {
			rescueLateKey(t, c.on)
			setKey145(t, &rescueRetryOn, true)
			n, iran, exit := newRRPair(t)
			set := rrLiveKeys(iran)
			blackhole(n, set)
			req, resp, mid := randBytes(7000, 15), randBytes(9000, 16), randBytes(c.mid, 17)
			if _, err := iran.Write(req); err != nil {
				t.Fatal(err)
			}
			if _, err := exit.Write(resp); err != nil {
				t.Fatal(err)
			}
			gate, first := make(chan struct{}), 0
			for n.link(first) != nil {
				first++
			}
			n.join = func(s *tSub) {
				if s == n.link(first).exit {
					// Iran closes this join at the answer: what it sent arrives, then the end
					s = lateLink(s, gate)
				}
				exit.attach(s, mconnRoleJoin)
			}
			rrNow(t, iran, set)
			if c.mid > 0 {
				if _, err := iran.Write(mid); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(30 * time.Millisecond)
			r0 := rs145Stat.retry.Load()
			iran.mu.Lock()
			iran.rescueRetrySilentLocked(map[any]bool{iran.rrSub.key: true})
			iran.mu.Unlock()
			mWaitFor(t, "retry", 2*time.Second, func() bool { return rs145Stat.retry.Load() > r0 })
			mWaitFor(t, "the answer", 2*time.Second, func() bool {
				iran.mu.Lock()
				defer iran.mu.Unlock()
				return iran.rrPhase == 2
			})
			k := n.link(first + 1)
			close(gate)
			time.Sleep(300 * time.Millisecond)
			if live := !k.exit.closed.Load(); live != c.want {
				t.Fatalf("the join Iran is on open: %v, want %v", live, c.want)
			}
			if c.want {
				rs169Finish(t, iran, exit, req, mid, resp)
			}
		})
	}
}
