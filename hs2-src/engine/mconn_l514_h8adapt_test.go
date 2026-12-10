package engine

import (
	"testing"
	"time"
)

func h8aSet(t *testing.T, on bool, links []h8aLink) {
	t.Helper()
	old, oldV, oldH8, oldW := l514H8Adapt, h8aCur.Load(), liteHedge8, hedge8Wait
	// The arithmetic below is written for a 20 ms base (the pre-rc15p9 default).
	l514H8Adapt, liteHedge8, hedge8Wait = on, true, 20*time.Millisecond
	if links == nil {
		h8aCur.Store(nil)
	} else {
		h8aCur.Store(h8aBuild(links))
	}
	t.Cleanup(func() { l514H8Adapt, liteHedge8, hedge8Wait = old, oldH8, oldW; h8aCur.Store(oldV) })
}

func h8aLinks(path string, rtt float64, n int) []h8aLink {
	var l []h8aLink
	for i := 0; i < n; i++ {
		l = append(l, h8aLink{path, rtt + float64(i)*0.1})
	}
	return l
}

// Unequal paths: the hedge on the fast v6 path (74 ms), the others v4
// (120 ms): 20 + 46 capped at 40. Hedge on a slow v4 path: 20.
func TestL514H8AdaptUnequal(t *testing.T) {
	var ls []h8aLink
	ls = append(ls, h8aLinks("a>b", 120, 40)...)
	ls = append(ls, h8aLinks("c>d", 121, 40)...)
	ls = append(ls, h8aLinks("v6a>v6b", 74, 40)...)
	h8aSet(t, true, ls)
	if w := h8aWait(&linkMeter{path: "v6a>v6b"}); w != 40*time.Millisecond {
		t.Fatalf("fast hedge: wait %v, want 40ms", w)
	}
	if w := h8aWait(&linkMeter{path: "a>b"}); w != hedge8Wait {
		t.Fatalf("slow hedge: wait %v, want %v", w, hedge8Wait)
	}
}

// A small difference adds just that: 74 vs 82 ms -> 20 + ~8.
func TestL514H8AdaptPartial(t *testing.T) {
	var ls []h8aLink
	ls = append(ls, h8aLinks("a>b", 82, 30)...)
	ls = append(ls, h8aLinks("v6a>v6b", 74, 30)...)
	h8aSet(t, true, ls)
	w := h8aWait(&linkMeter{path: "v6a>v6b"})
	if w < 27*time.Millisecond || w > 30*time.Millisecond {
		t.Fatalf("wait %v, want ~28-29ms", w)
	}
}

// Equal paths (and unknowns, and the key off) keep hedge8Wait.
func TestL514H8AdaptEqualUnknown(t *testing.T) {
	var ls []h8aLink
	ls = append(ls, h8aLinks("a>b", 74, 30)...)
	ls = append(ls, h8aLinks("v6a>v6b", 74, 30)...)
	h8aSet(t, true, ls)
	for _, p := range []string{"a>b", "v6a>v6b"} {
		if w := h8aWait(&linkMeter{path: p}); w > hedge8Wait+3*time.Millisecond {
			t.Fatalf("equal paths %s: wait %v", p, w)
		}
	}
	if w := h8aWait(&linkMeter{path: "x>y"}); w != hedge8Wait {
		t.Fatalf("unknown path: wait %v", w)
	}
	if w := h8aWait(nil); w != hedge8Wait {
		t.Fatalf("no meter: wait %v", w)
	}
	h8aSet(t, true, h8aLinks("a>b", 74, 5)) // only the hedge's own path
	if w := h8aWait(&linkMeter{path: "a>b"}); w != hedge8Wait {
		t.Fatalf("no other path: wait %v", w)
	}
	h8aSet(t, true, nil)
	if w := h8aWait(&linkMeter{path: "a>b"}); w != hedge8Wait {
		t.Fatalf("no view: wait %v", w)
	}
	var ul []h8aLink
	ul = append(ul, h8aLinks("a>b", 120, 30)...)
	ul = append(ul, h8aLinks("v6a>v6b", 74, 30)...)
	h8aSet(t, false, ul)
	if w := h8aWait(&linkMeter{path: "v6a>v6b"}); w != hedge8Wait {
		t.Fatalf("key off: wait %v", w)
	}
}

// The collector: links without TCP_INFO are skipped; an empty tick keeps the
// last view; the published view gives per-path medians.
func TestL514H8AdaptCollect(t *testing.T) {
	h8aSet(t, true, nil)
	c := h8aBegin()
	if c == nil {
		t.Fatal("collector nil with the key on")
	}
	mk := func(p string) *linkMeter { return &linkMeter{path: p} }
	rtt := func(us uint32) tcpStat { return tcpStat{minRttUs: us} }
	c.noteRtt(mk("a>b"), rtt(120000))
	c.noteRtt(mk("a>b"), rtt(122000))
	c.noteRtt(mk("a>b"), rtt(124000))
	c.noteRtt(mk("v6"), rtt(74000))
	c.noteRtt(mk(""), rtt(1000)) // no path: skipped
	c.noteRtt(nil, rtt(1000))    // no meter: skipped
	c.noteRtt(mk("v6"), rtt(0))  // no min_rtt yet: skipped
	c.publish()
	v := h8aCur.Load()
	if v == nil || v.path["a>b"] != 122 || v.path["v6"] != 74 || len(v.links) != 4 {
		t.Fatalf("view %+v", v)
	}
	(&h8aCollect{}).publish() // empty tick: view kept
	if h8aCur.Load() != v {
		t.Fatal("empty tick replaced the view")
	}
	if w := h8aWait(&linkMeter{path: "v6"}); w != 40*time.Millisecond {
		t.Fatalf("wait %v", w)
	}
	l514H8Adapt = false
	if h8aBegin() != nil {
		t.Fatal("collector with the key off")
	}
}

// The exit's hedge sub with the adaptive wait still joins the first sub's
// conn when it comes within the (longer) wait.
func TestL514H8AdaptJoin(t *testing.T) {
	var ls []h8aLink
	ls = append(ls, h8aLinks("a>b", 120, 10)...)
	ls = append(ls, h8aLinks("v6", 74, 10)...)
	h8aSet(t, true, ls)
	tbl := newMConnTable()
	stop := make(chan struct{})
	defer close(stop)
	mc := newMConnExit(77)
	defer mc.Close()
	go func() {
		time.Sleep(30 * time.Millisecond) // later than 20 ms, within 40
		tbl.reserve(77, mc)
		tbl.publish(77, mc)
	}()
	if got := exitHedge8WaitOn(tbl, 77, mconnRoleHedge, stop, &linkMeter{path: "v6"}); got != mc {
		t.Fatalf("hedge did not join at 30 ms (got %v)", got)
	}
}
