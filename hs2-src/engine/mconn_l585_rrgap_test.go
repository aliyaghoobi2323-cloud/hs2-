package engine

import (
	"testing"
	"time"
)

// l585Setup: Iran's conn of a two-sub call, its primary p and the other sub o,
// both dark, an open on its way (the rescue is refused), gap as given.
func l585Setup(t *testing.T, on bool, gap time.Duration) (iran *mConn, p, o *msub, f *dcFake, end func()) {
	t.Helper()
	setDarkcall(t)
	holdDarkcallLoop(t)
	old := l585RRGap.Load()
	l585RRGap.Store(on)
	t.Cleanup(func() { l585RRGap.Store(old) })
	darkcallGapNs.Store(int64(gap))
	_, iran, exit := darkswPairDC(t)
	f = newDcFake()
	darkcallReadSet(f.read)
	darkcallMarksSet(func(*msub) (uint32, uint32, bool) { return 0, 0, true })
	iran.mu.Lock()
	p = iran.primary.Load()
	for _, s := range iran.rrLiveSubsLocked() {
		if s != p {
			o = s
		}
	}
	iran.lightOpening = true
	iran.mu.Unlock()
	if p == nil || o == nil {
		t.Fatal("setup: two subs")
	}
	return iran, p, o, f, func() {
		iran.mu.Lock()
		iran.lightOpening = false
		iran.mu.Unlock()
		closeAndWait(t, iran, exit)
	}
}

func l585Primary(m *mConn) *msub {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.primary.Load()
}

// A refused rescue must not hold the switch to a sub that is sound now.
func TestL585SwitchAfterRefusedRescue(t *testing.T) {
	for _, on := range []bool{true, false} {
		iran, p, o, f, end := l585Setup(t, on, time.Hour)
		f.set(p, "dark")
		f.set(o, "dark")
		no0 := darkcallStat.rrNo.Load()
		dcVisit(iran, 4)
		if darkcallStat.rrNo.Load() == no0 {
			t.Fatal("setup: no refused rescue")
		}
		f.set(o, "")
		dcVisit(iran, 3)
		if got := l585Primary(iran) == o; got != on {
			t.Fatalf("key %v: switched to the sound sub = %v", on, got)
		}
		end()
	}
}

// The refused rescue is tried once per gap, not at every tick.
func TestL585RescueNotEveryTick(t *testing.T) {
	iran, p, o, f, end := l585Setup(t, true, time.Hour)
	f.set(p, "dark")
	f.set(o, "dark")
	no0, nc0 := darkcallStat.rrNo.Load(), darkcallStat.noCand.Load()
	dcVisit(iran, 10)
	if n, c := darkcallStat.rrNo.Load()-no0, darkcallStat.noCand.Load()-nc0; n != 1 || c != 1 {
		t.Fatalf("10 ticks: %d refused rescues, %d no-candidate counts, want 1 and 1", n, c)
	}
	iran.mu.Lock()
	iran.dc.rrNoAt = time.Now().Add(-2 * time.Hour)
	iran.mu.Unlock()
	dcVisit(iran, 3)
	if n := darkcallStat.rrNo.Load() - no0; n != 2 {
		t.Fatalf("after the gap: %d refused rescues, want 2", n)
	}
	end()
}

// Switches stay one per gap; a dark target alone lifts it, and a refused
// rescue in between does not use that up.
func TestL585NoFlapping(t *testing.T) {
	iran, p, o, f, end := l585Setup(t, true, time.Hour)
	f.set(p, "dark")
	f.set(o, "dark")
	dcVisit(iran, 4) // refused
	f.set(o, "")
	sw0 := darkcallStat.switched.Load()
	dcVisit(iran, 3)
	if n := darkcallStat.switched.Load() - sw0; n != 1 || l585Primary(iran) != o {
		t.Fatalf("switches %d, want 1 to the sound sub", n)
	}
	// the old primary heals, the new one is lossy, not dark: stay
	f.set(p, "")
	f.set(o, "lossy")
	dcVisit(iran, 8)
	if n := darkcallStat.switched.Load() - sw0; n != 1 {
		t.Fatalf("switches %d inside the gap, want 1", n)
	}
	// both dark: nowhere to go, and the rescue is still refused
	f.set(p, "dark")
	f.set(o, "dark")
	iran.mu.Lock()
	iran.dc.rrNoAt = time.Time{}
	iran.mu.Unlock()
	dcVisit(iran, 6)
	if n := darkcallStat.switched.Load() - sw0; n != 1 {
		t.Fatalf("switches %d with both subs dark, want 1", n)
	}
	f.set(p, "")
	dcVisit(iran, 6)
	if n := darkcallStat.switched.Load() - sw0; n != 2 || l585Primary(iran) != p {
		t.Fatalf("switches %d, want 2 and back on the healed sub", n)
	}
	end()
}
