package engine

import (
	"context"
	"testing"
	"time"
)

func turnLink(m *LinkManager, path string, direct bool, open int) *managedLink {
	f := newMeteredFake()
	f.m.path, f.m.direct = path, direct
	ml := addManaged(m, f)
	m.mu.Lock()
	ml.open = open
	m.mu.Unlock()
	return ml
}

// Busy links of a path that changed direction give way one at a time, each
// replaced; the other paths' links are left alone; when the path changes its
// mind they serve again.
func TestL689TurnBusyLinks(t *testing.T) {
	m, clk, _ := newV2Manager(nil, 1, 24, true)
	direct := map[string]bool{"i1>k1": true}
	m.wantTurn = func(p string, d bool) bool { return direct[p] != d }
	var a, b []*managedLink
	for i := 0; i < 12; i++ {
		a = append(a, turnLink(m, "i1>k1", false, 20+i))
		b = append(b, turnLink(m, "i2>k1", false, 1))
	}
	ctx := context.Background()
	for i := 0; i < 5; i++ { // the ceiling is reached: 10 % at a time, no more
		clk.Advance(time.Second)
		m.reconcile(ctx, 24)
	}
	S, R := poolCounts(m)
	if R != 1 && R != 2 || S+R != 24 || !isRetiring(m, a[0]) {
		t.Fatalf("%d serving, %d retiring; want one or two of i1 going, the emptiest first", S, R)
	}
	m.mu.Lock()
	rep := m.replacingLocked()
	m.mu.Unlock()
	if rep != R {
		t.Fatalf("replacements asked: %d, want %d", rep, R)
	}
	for range R { // they come up the other way
		turnLink(m, "i1>k1", true, 0)
	}
	clk.Advance(time.Second)
	m.reconcile(ctx, 24)
	for _, ml := range b {
		if isRetiring(m, ml) {
			t.Fatal("a link of an unchanged path retired")
		}
	}
	direct["i1>k1"] = false
	m.reconcile(ctx, 24+R)
	if isRetiring(m, a[0]) {
		t.Fatal("reverse again: its link should serve")
	}
}

// Default: no path has a direction; nothing is ever turned.
func TestL689TurnOff(t *testing.T) {
	k := &DirectKeeper{}
	k.note(nil)
	if k.WantTurn("i1>k1", false) || !k.WantTurn("i1>k1", true) {
		t.Fatal("an unset path is reverse")
	}
	x := DirectTarget{Local: "10.0.0.1", Addr: "10.0.0.9:443"}
	k.note(map[string]DirectTarget{"x": x})
	if k.WantTurn("10.0.0.1>10.0.0.9", false) {
		t.Fatal("no turn to direct before the exit accepted one")
	}
	k.accepted(x)
	if !k.WantTurn("10.0.0.1>10.0.0.9", false) || k.WantTurn("10.0.0.1>10.0.0.9", true) || k.WantTurn("10.0.0.1>10.0.0.8", false) {
		t.Fatal("turn to direct")
	}
	x.Auto = true
	k.note(map[string]DirectTarget{"x": x})
	if k.WantTurn("10.0.0.1>10.0.0.9", false) || k.WantTurn("10.0.0.1>10.0.0.9", true) {
		t.Fatal("auto is the exit's choice")
	}
}

// The links of a path a reload removed give way the same with no dir setting
// anywhere, and do not come back while it is gone.
func TestTurnGonePath(t *testing.T) {
	m, clk, _ := newV2Manager(nil, 1, 24, true)
	ow, og := LBUDPWant, LBPathGone
	defer func() { LBUDPWant, LBPathGone = ow, og }()
	gone := true
	LBUDPWant = func(string) (bool, bool) { return false, true }
	LBPathGone = func(p string) bool { return gone && p == "i1>k2" }
	var a []*managedLink
	for range 12 {
		a = append(a, turnLink(m, "i1>k2", false, 5))
		turnLink(m, "i1>k1", false, 1)
	}
	ctx := context.Background()
	for range 60 {
		clk.Advance(time.Second)
		_, before := poolCounts(m)
		m.reconcile(ctx, 24)
		_, r := poolCounts(m)
		if r < before {
			t.Fatal("a retired link of the removed path serves again")
		}
		for range r - before { // the exit dials what is missing
			turnLink(m, "i1>k1", false, 0)
		}
		for _, ml := range a { // its users end
			if isRetiring(m, ml) {
				m.mu.Lock()
				ml.open = 0
				m.mu.Unlock()
			}
		}
		m.drainTick()
	}
	for i, ml := range a {
		if ml.link.Alive() && !isRetiring(m, ml) {
			t.Fatalf("link %d of the removed path still serves", i)
		}
	}
}
