package engine

import (
	"io"
	"testing"
	"time"
)

func l528Key(t *testing.T, on bool) {
	old := l528RstFlush.Load()
	l528RstFlush.Store(on)
	t.Cleanup(func() { l528RstFlush.Store(old) })
}

// l528: an exit conn aborted (rst) with live subs: every sub's peer reads the
// RST record before the stream's EOF (b322Died no longer closes the streams
// under the writer), each sub's bookkeeping runs once, every stream closes.
// Repeated: with the key off the close raced the writer and often won.
func TestL528RstReachesPeer(t *testing.T) {
	b322Key(t, true)
	l528Key(t, true)
	for round := 0; round < 30; round++ {
		cs, ss := smuxPair(t)
		tr := newExitTraffic(nil)
		g0 := mconnStat.exitSubs.Load()
		k0 := l528Stat.kept.Load()
		mc := newMConnExit(uint64(100 + round))
		cl, sv := b322Streams(t, cs, ss, 3)
		for _, s := range sv {
			attachExitSub(s, mc, mconnRoleJoin, tr, nil)
		}
		mc.abort()
		for i, c := range cl {
			c.SetReadDeadline(time.Now().Add(3 * time.Second))
			b, err := io.ReadAll(c)
			if err != nil {
				t.Fatalf("round %d sub %d: %v after %d bytes", round, i, err, len(b))
			}
			if len(b) == 0 || b[len(b)-1] != mRecRst {
				t.Fatalf("round %d sub %d: stream ended without the RST record (%x)", round, i, b)
			}
		}
		b322WaitFor(t, "bookkeeping", func() bool { return b322Conns(tr) == 0 && mconnStat.exitSubs.Load() == g0 })
		for _, s := range sv {
			b322WaitFor(t, "stream closed", func() bool { return streamDead(s) })
		}
		if l528Stat.kept.Load()-k0 != 3 {
			t.Fatalf("round %d: kept %d, want 3", round, l528Stat.kept.Load()-k0)
		}
	}
}

// Key off: the rc15p8 path (b322Died closes every unfired stream); nothing
// is kept, every sub's bookkeeping still runs once.
func TestL528KeyOff(t *testing.T) {
	b322Key(t, true)
	l528Key(t, false)
	cs, ss := smuxPair(t)
	tr := newExitTraffic(nil)
	g0 := mconnStat.exitSubs.Load()
	k0 := l528Stat.kept.Load()
	mc := newMConnExit(99)
	_, sv := b322Streams(t, cs, ss, 3)
	for _, s := range sv {
		attachExitSub(s, mc, mconnRoleJoin, tr, nil)
	}
	mc.abort()
	b322WaitFor(t, "bookkeeping", func() bool { return b322Conns(tr) == 0 && mconnStat.exitSubs.Load() == g0 })
	if l528Stat.kept.Load() != k0 {
		t.Fatal("key off kept a stream")
	}
}

// l528 finding 2: a lost end after both FINs with the peer's sub ending in a
// plain EOF is filed as tun_finrace; any missing condition keeps tun_lost.
func TestL528FinRace(t *testing.T) {
	type tc struct {
		peerFin, wclosed, rfin bool
		cause                  error
		key                    string
	}
	cases := []tc{
		{true, true, true, io.EOF, "tun_finrace/lt4k/lite"},
		{false, true, true, io.EOF, "tun_lost/lt4k/lite"},
		{true, false, true, io.EOF, "tun_lost/lt4k/lite"},
		{true, true, false, io.EOF, "tun_lost/lt4k/lite"},
		{true, true, true, io.ErrUnexpectedEOF, "tun_lost/lt4k/lite"},
		{true, true, true, nil, "tun_lost/lt4k/lite"},
	}
	for i, c := range cases {
		before := l527Get(true, c.key)
		mc := newMConnExit(uint64(528 + i))
		mc.mu.Lock()
		mc.lite, mc.peerFin, mc.wclosed = true, c.peerFin, c.wclosed
		mc.mu.Unlock()
		mc.r.mu.Lock()
		mc.r.fin = c.rfin
		mc.r.mu.Unlock()
		mc.mu.Lock()
		mc.l528FinRace = mc.l528FinRaceLocked(c.cause)
		mc.mu.Unlock()
		mc.end(errMConnLost, true)
		if got := l527Get(true, c.key) - before; got != 1 {
			t.Fatalf("case %d: %s +%d, want +1", i, c.key, got)
		}
	}
}

// l528Settle: tests that snapshot the global exit-sub gauge wait out the
// RST-pending subs earlier tests left (with HS2_L528_RSTFLUSH their
// bookkeeping runs when the writer closes them, at most mRSTWait later,
// instead of at once from b322Died).
func l528Settle() { time.Sleep(mRSTWait + 200*time.Millisecond) }
