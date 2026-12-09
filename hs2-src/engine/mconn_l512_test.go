package engine

import (
	"testing"
	"time"
)

func setL512(t *testing.T, on bool) {
	t.Helper()
	old, of := l512Same.Load(), l512Fresh
	l512Same.Store(on)
	l512Fresh = 300 * time.Millisecond
	t.Cleanup(func() { l512Same.Store(old); l512Fresh = of })
}

// l512Live: a fresh read and no write older than the window unanswered.
func TestL512LiveProof(t *testing.T) {
	now := time.Now()
	nowc := ctrlNow()
	ms := func(n int) int64 { return int64(time.Duration(n) * time.Millisecond) }
	for _, c := range []struct {
		name string
		d    dcSub
		want bool
	}{
		{"fresh read, nothing in flight", dcSub{ok: true, lastRd: nowc - ms(100), ackAt: now.Add(-5 * time.Second)}, true},
		{"fresh read, acked recently", dcSub{ok: true, lastRd: nowc - ms(50), unacked: 900, ackAt: now.Add(-100 * time.Millisecond)}, true},
		{"read too old", dcSub{ok: true, lastRd: nowc - ms(400), ackAt: now}, false},
		{"never read", dcSub{ok: true, ackAt: now}, false},
		{"write unanswered too long", dcSub{ok: true, lastRd: nowc - ms(10), unacked: 900, ackAt: now.Add(-400 * time.Millisecond)}, false},
		{"txDark", dcSub{ok: true, lastRd: nowc, ackAt: now, txDark: true}, false},
		{"dark", dcSub{ok: true, lastRd: nowc, ackAt: now, isDark: true}, false},
		{"no socket", dcSub{lastRd: nowc, ackAt: now}, false},
	} {
		if got := l512Live(&c.d, now, nowc, 300*time.Millisecond); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// The l510b g6B shape: the dark primary's only other sub sits on the same
// path (same IP pair, another port) and its link is live. Key off: no
// switch (no candidate). Key on: one switch to it. A same-path sub whose
// link has writes unanswered (lossy: rx fresh, no ack progress) stays out.
func TestL512SamePathSwitch(t *testing.T) {
	for _, on := range []bool{false, true} {
		setDarkcall(t)
		holdDarkcallLoop(t)
		setDc254(t, false)
		setL512(t, on)
		_, iran, exit := darkswPairDC(t)
		f := newDcFake()
		darkcallReadSet(f.read)
		darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
		exit.mu.Lock()
		p := exit.primary.Load()
		var o *msub
		for _, s := range exit.rrLiveSubsLocked() {
			if s != p {
				o = s
			}
		}
		exit.mu.Unlock()
		f.mu.Lock()
		f.path[p] = "192.168.91.3>192.168.91.5"
		f.path[o] = f.path[p]
		f.mu.Unlock()
		if on {
			// lossy same-path candidate: no proof it lives
			f.set(o, "lossy")
			f.set(p, "dark")
			sw0 := darkcallStat.switched.Load()
			dcVisit(exit, 4)
			if darkcallStat.switched.Load() != sw0 || b342Primary(exit) != p {
				t.Fatal("key on: switched to a same-path sub with writes unanswered")
			}
			f.set(o, "")
		} else {
			f.set(p, "dark")
		}
		sw0, ok0 := darkcallStat.switched.Load(), l512Stat.ok.Load()
		dcVisit(exit, 3)
		got := b342Primary(exit)
		if !on && (got != p || darkcallStat.switched.Load() != sw0) {
			t.Fatal("key off: switched to a same-path sub")
		}
		if on && (got != o || darkcallStat.switched.Load() == sw0 || l512Stat.ok.Load() == ok0) {
			t.Fatalf("key on: no switch to the live same-path sub (primary is o: %v)", got == o)
		}
		closeAndWait(t, iran, exit)
	}
}

// l512AllDarkOf: every live sub dark or txDark; none live: false.
func TestL512AllDarkOf(t *testing.T) {
	a, b := &msub{}, &msub{}
	if l512AllDarkOf(nil) {
		t.Fatal("no subs counted all dark")
	}
	a.dc.isDark, b.dc.txDark = true, true
	if !l512AllDarkOf([]*msub{a, b}) {
		t.Fatal("dark + txDark not all dark")
	}
	b.dc.txDark = false
	if l512AllDarkOf([]*msub{a, b}) {
		t.Fatal("a live sub counted dark")
	}
}

// l512MeterLive: the opener's live proof on a link meter.
func TestL512MeterLive(t *testing.T) {
	ms := func(n int) int64 { return int64(time.Duration(n) * time.Millisecond) }
	now := ms(100000)
	f := 300 * time.Millisecond
	for _, c := range []struct {
		name         string
		rd, wr, pend int64
		want         bool
	}{
		{"fresh read, nothing pending", now - ms(100), now - ms(200), 0, true},
		{"fresh read, write pending briefly", now - ms(100), now - ms(50), now - ms(50), true},
		{"fresh read, write unanswered too long", now - ms(100), now - ms(50), now - ms(400), false},
		{"read too old (o4C rdAge 2705ms)", now - ms(2705), now - ms(10), now - ms(2000), false},
		{"read 400 ms ago, idle", now - ms(400), 0, 0, false},
		{"never read", 0, 0, 0, false},
	} {
		if got := l512MeterLive(c.rd, c.wr, c.pend, now, f); got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// The live mark is taken out of the avoid list without touching the caller's slice.
func TestL512TakeLiveMark(t *testing.T) {
	in := []any{1, l512LiveMark{}, 2}
	out, ok := takeL512LiveMark(in)
	if !ok || len(out) != 2 || out[0] != 1 || out[1] != 2 {
		t.Fatalf("take: %v %v", out, ok)
	}
	if _, ok := in[1].(l512LiveMark); !ok {
		t.Fatal("caller's slice changed")
	}
	if _, ok := takeL512LiveMark([]any{1, 2}); ok {
		t.Fatal("mark found where none")
	}
}
