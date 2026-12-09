package engine

import (
	"testing"
)

func withL517(t *testing.T, on bool) {
	t.Helper()
	old := l517Div.Load()
	l517Div.Store(on)
	t.Cleanup(func() { l517Div.Store(old) })
}

func l517Avoid(first Link) []any {
	return []any{avoidKey(first), &l517DivMark{keys: []any{avoidKey(first)}}}
}

// CALLDIV: primary on a>x; the extra sub goes off Iran IP a AND Kharej IP
// x (b>y) even when b>y is busier; with no b>y, off a at least (b>x); with
// one IP only, today's pick. Off: today's pick lands on a>y (lighter).
func TestL517CallDivBoth(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, false)
	for _, call := range []bool{false, true} {
		withCs286(t, call)
		withL517(t, true)
		m, ls := pathLinks("a>x", "a>y", "a>y", "b>x", "b>x", "b>y")
		m.links[5].heavy = 1
		for i := 0; i < 20; i++ {
			l, rel, ok := m.pickPlaneCall(planeLight, l517Avoid(Link(ls[0])))
			if !ok || linkIndex(ls, l) != 5 {
				t.Fatalf("call=%v: want b>y (5), got %d ok=%v", call, linkIndex(ls, l), ok)
			}
			rel()
		}
		m, ls = pathLinks("a>x", "a>y", "a>y", "b>x")
		for i := 0; i < 10; i++ {
			l, rel, ok := m.pickPlaneCall(planeLight, l517Avoid(Link(ls[0])))
			if !ok || linkIndex(ls, l) != 3 {
				t.Fatalf("iran-only: want b>x (3), got %d", linkIndex(ls, l))
			}
			rel()
		}
		m, ls = pathLinks("a>x", "a>y")
		fall := l517Stat.fall.Load()
		l, rel, ok := m.pickPlaneCall(planeLight, l517Avoid(Link(ls[0])))
		if !ok || linkIndex(ls, l) != 1 || l517Stat.fall.Load() != fall+1 {
			t.Fatalf("one IP: got %d ok=%v", linkIndex(ls, l), ok)
		}
		rel()
	}
}

// Off: no mark from the mConn and the pick ignores a stray mark's IPs only
// through the plain avoid (a>y is allowed).
func TestL517CallDivOff(t *testing.T) {
	withDupPaths(t, false)
	withL491(t, false)
	withL517(t, false)
	m := &mConn{iran: true}
	if a := m.l517DivAvoidLocked([]any{1}); len(a) != 1 {
		t.Fatalf("off: mark added")
	}
	withL517(t, true)
	if a := m.l517DivAvoidLocked([]any{1}); len(a) != 1 {
		t.Fatalf("no live subs: mark added")
	}
	// raw conn (calls start raw): the raw sub is the primary
	_, ls := pathLinks("a>x")
	r := &mConn{iran: true, raw1: &msub{key: Link(ls[0])}}
	if a := r.l517DivAvoidLocked(nil); len(a) != 1 {
		t.Fatalf("raw: no mark")
	} else if mk, _ := a[0].(*l517DivMark); mk == nil || len(mk.keys) != 1 || mk.keys[0] != avoidKey(Link(ls[0])) {
		t.Fatalf("raw: mark %v", a[0])
	}
	k := (&mConn{iran: false}).l517DivAvoidLocked(nil)
	if len(k) != 0 {
		t.Fatalf("kharej: mark added")
	}
	if pathPeer("a>x") != "x" || pathPeer("a") != "" {
		t.Fatal("pathPeer")
	}
	// mark removal keeps the other entries
	a, mk := takeL517DivMark([]any{1, &l517DivMark{}, 2})
	if mk == nil || len(a) != 2 || a[0] != 1 || a[1] != 2 {
		t.Fatalf("take: %v", a)
	}
}
