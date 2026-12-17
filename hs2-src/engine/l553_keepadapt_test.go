package engine

import "testing"

func TestL553KeepAdapt(t *testing.T) {
	old, oldMax, oldMem := l553Adapt.Load(), l543Max.Load(), l543Stat.mem.Load()
	t.Cleanup(func() { l553Adapt.Store(old); l543Max.Store(oldMax); l543Stat.mem.Store(oldMem) })
	l543Max.Store(1 << 30)
	l543Stat.mem.Store(0)
	need := 10 << 20 // in flight past the 6 MB cap
	l553Adapt.Store(false)
	if w := l543WantFor(need); w != l543KeepB {
		t.Fatalf("off: want %d, got %d", l543KeepB, w)
	}
	l553Adapt.Store(true)
	if w := l543WantFor(need); w <= l543KeepB || w > l553MaxB || w < need {
		t.Fatalf("on: want need x5/4 (<= %d), got %d", l553MaxB, w)
	}
	if w := l543WantFor(64 << 20); w != l553MaxB {
		t.Fatalf("on: hard cap %d, got %d", l553MaxB, w)
	}
	if w := l543WantFor(2 << 20); w != (2<<20*5/4+64<<10-1)&^(64<<10-1) {
		t.Fatalf("small need changed: %d", w)
	}
	if w := l543WantFor(rrRingCap); w != 0 {
		t.Fatalf("need within base ring: %d", w)
	}
	l543Stat.mem.Store(l543Max.Load() / 2) // budget half spent: back to the fixed cap
	if w := l543WantFor(need); w != l543KeepB {
		t.Fatalf("half budget: want %d, got %d", l543KeepB, w)
	}
}
