package engine

import (
	"testing"
	"time"
)

func TestL103AckWatch(t *testing.T) {
	t0 := time.Unix(1000, 0)
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	L := func(k int, acked uint64, waits bool) quietLink {
		return quietLink{key: k, path: "p", acked: acked, waits: waits}
	}
	w := &AckWatch{}
	w.step([]quietLink{L(1, 10, true), L(2, 5, false)}, at(0))
	for ms := 500; ms <= 3000; ms += 500 { // link 2 is idle: no witness either way
		if d := w.step([]quietLink{L(1, 10, true), L(2, 5, false)}, at(ms))["p"]; d != time.Duration(ms)*time.Millisecond {
			t.Fatalf("at %d ms: quiet %v", ms, d)
		}
	}
	if d, ok := w.step([]quietLink{L(1, 10, true), L(2, 9, true)}, at(3500))["p"]; ok {
		t.Fatalf("one link moves and the path is quiet for %v", d)
	}
	if d := w.step([]quietLink{L(1, 10, true), L(2, 9, true)}, at(4000))["p"]; d > time.Second {
		t.Fatalf("a link moved half a second ago and the path is quiet for %v", d)
	}
	if d := w.step([]quietLink{L(1, 10, false), L(2, 9, false)}, at(9000)); len(d) != 0 {
		t.Fatalf("nothing waits: %v", d)
	}
	if d := w.step([]quietLink{L(1, 10, true)}, at(9500))["p"]; d > time.Second {
		t.Fatalf("waiting began just now, quiet %v", d)
	}
}

func TestL103FastTurn(t *testing.T) {
	now := time.Unix(1000, 0)
	h := NewDirectHub(t.Logf)
	h.now = func() time.Time { return now }
	p := &directPath{want: DirAuto, last: now}
	h.m["k>i"] = p
	if h.FastTurn("k", "i", "x") {
		t.Fatal("turned with no connection from Iran to turn to")
	}
	p.q = []parkedConn{{at: now, probe: true}}
	if can, probe := h.FastCan("k", "i"); !can || !probe {
		t.Fatal("cannot turn")
	}
	if !h.FastTurn("k", "i", "x") || !p.direct || !h.Use("k", "i", false) {
		t.Fatal("not turned")
	}
	if h.FastTurn("k", "i", "x") {
		t.Fatal("turned twice")
	}
	p.direct = false // reverse again, just now
	if h.FastTurn("k", "i", "x") {
		t.Fatal("back and forth within 30 s")
	}
	for _, w := range []string{DirDirect, DirSplit, dirFall} {
		now = now.Add(time.Hour)
		if p.want = w; h.FastTurn("k", "i", "x") {
			t.Fatalf("a %s path was turned", w)
		}
	}
}
