package engine

import (
	"testing"
	"time"
)

func l103LinksMoved(t *testing.T) {
	zduLinkPaused.Store(true)
	t.Cleanup(func() { zduLinkPaused.Store(false) })
}

// A handover: the other half of a split link lands at the new Iran process, so
// the old one must not keep a connection parked from that moment on, and
// takes none that was named on one it still had.
func TestL103OldIranParksNoMore(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	dirWait(t, "two parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	l103LinksMoved(t)
	dirWait(t, "the old process parks nothing", time.Second, func() bool { return r.hub.parkedN() == 0 })
	time.Sleep(600 * time.Millisecond)
	if n := r.hub.parkedN(); n != 0 {
		t.Fatalf("%d parked again during the handover", n)
	}
	zduLinkPaused.Store(false) // the new process failed: this one goes on
	dirWait(t, "parked again", 3*time.Second, func() bool { return r.hub.parkedN() == directPark })
}

// The old Kharej process lets its parked connections go when its listener has
// moved: Iran parks at the new one at once, not when these are of age.
func TestL103OldKharejReleases(t *testing.T) {
	r := newSplitEngineRig(t, nil)
	dirWait(t, "two parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	r.hub.Release()
	if n := r.hub.parkedN(); n != 0 {
		t.Fatalf("%d still parked", n)
	}
	dirWait(t, "Iran parks anew", 2*time.Second, func() bool { return r.hub.parkedN() == directPark })
}

// The next process knows which paths are split or direct and waits for Iran on
// them instead of dialing in reverse, for a while.
func TestL103WishKept(t *testing.T) {
	now := time.Unix(1000, 0)
	h := NewDirectHub(t.Logf)
	h.now = func() time.Time { return now }
	h.m["1.1.1.1>2.2.2.2"] = &directPath{want: DirSplit, last: now}
	h.m["1.1.1.1>2.2.2.3"] = &directPath{want: DirDirect, last: now}
	h.m["1.1.1.1>2.2.2.4"] = &directPath{want: DirAuto, last: now}
	w := h.Wishes()
	if len(w) != 2 {
		t.Fatalf("wishes %v", w)
	}
	n := NewDirectHub(t.Logf)
	n.now = h.now
	n.RestoreWishes(w)
	for _, lo := range []string{"1.1.1.1", "", "*"} {
		if !n.Split(lo, "2.2.2.2") || n.Use(lo, "2.2.2.2", false) {
			t.Errorf("%q: the split path is dialed in reverse", lo)
		}
		if n.Split(lo, "2.2.2.3") || !n.Use(lo, "2.2.2.3", false) {
			t.Errorf("%q: the direct path is dialed in reverse", lo)
		}
		if n.Split(lo, "2.2.2.4") || n.Use(lo, "2.2.2.4", false) || n.Split(lo, "2.2.2.5") {
			t.Errorf("%q: a path without such a wish changed", lo)
		}
	}
	now = now.Add(l103Wait + time.Second)
	if n.Split("1.1.1.1", "2.2.2.2") || n.Use("1.1.1.1", "2.2.2.3", false) {
		t.Error("kept for ever: a path Iran offers no more has to go back to reverse")
	}
}
