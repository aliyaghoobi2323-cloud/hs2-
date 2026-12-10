package engine

import (
	"testing"
	"time"
)

// l529 SLOWH8: a hedge on the slow v4 path (v6 much faster) waits 2 ms; on
// the fast path, on equal paths, unknown paths or with the key off the wait
// is unchanged.
func TestL529SlowH8(t *testing.T) {
	old, oldMs := l529SlowH8, l529SlowH8Ms
	t.Cleanup(func() { l529SlowH8, l529SlowH8Ms = old, oldMs })
	l529SlowH8, l529SlowH8Ms = true, 2*time.Millisecond
	var ls []h8aLink
	ls = append(ls, h8aLinks("a>b", 120, 40)...)
	ls = append(ls, h8aLinks("c>d", 121, 40)...)
	ls = append(ls, h8aLinks("v6a>v6b", 74, 40)...)
	h8aSet(t, true, ls)
	w8 := 8 * time.Millisecond
	if w := l529SlowWait(w8, &linkMeter{path: "a>b"}); w != 2*time.Millisecond {
		t.Fatalf("slow hedge: %v, want 2ms", w)
	}
	if w := l529SlowWait(40*time.Millisecond, &linkMeter{path: "v6a>v6b"}); w != 40*time.Millisecond {
		t.Fatalf("fast hedge: %v", w)
	}
	if w := l529SlowWait(w8, &linkMeter{path: "x>y"}); w != w8 {
		t.Fatalf("unknown path: %v", w)
	}
	if w := l529SlowWait(w8, nil); w != w8 {
		t.Fatalf("no meter: %v", w)
	}
	if w := l529SlowWait(time.Millisecond, &linkMeter{path: "a>b"}); w != time.Millisecond {
		t.Fatalf("shorter wait kept: %v", w)
	}
	l529SlowH8 = false
	if w := l529SlowWait(w8, &linkMeter{path: "a>b"}); w != w8 {
		t.Fatalf("key off: %v", w)
	}
	l529SlowH8 = true
	// equal paths (and a 10 ms gap): no cut
	h8aSet(t, true, append(h8aLinks("a>b", 74, 30), h8aLinks("v6a>v6b", 74, 30)...))
	if w := l529SlowWait(w8, &linkMeter{path: "a>b"}); w != w8 {
		t.Fatalf("equal paths: %v", w)
	}
	h8aSet(t, true, append(h8aLinks("a>b", 84, 30), h8aLinks("v6a>v6b", 74, 30)...))
	if w := l529SlowWait(w8, &linkMeter{path: "a>b"}); w != w8 {
		t.Fatalf("10 ms gap: %v", w)
	}
}
