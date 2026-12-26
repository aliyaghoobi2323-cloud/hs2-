package engine

import "testing"

func hasHedgeMark(a []any) bool { _, ok := takeHedgeMark(a); return ok }

// The dark open goes as first-or-join only with the key, on an Iran
// hedge3-capable connection that has received nothing; never twice.
func TestL499FirstRescueMark(t *testing.T) {
	o666 := l666On.Swap(false) // l666: its extra mark is TestL666MarkOnlyRescue's
	t.Cleanup(func() { l666On.Store(o666) })
	old := l499FirstRescueOn.Load()
	t.Cleanup(func() { l499FirstRescueOn.Store(old) })
	m := &mConn{iran: true, h3: true}
	base := []any{"k1"}

	l499FirstRescueOn.Store(false)
	if hasHedgeMark(m.l499FirstRescueLocked(base)) {
		t.Fatal("key off: marked")
	}
	l499FirstRescueOn.Store(true)
	n0 := l499FirstRescueN.Load()
	got := m.l499FirstRescueLocked(base)
	if !hasHedgeMark(got) || len(got) != 2 || got[0] != "k1" || l499FirstRescueN.Load()-n0 != 1 {
		t.Fatalf("nothing received: %v", got)
	}
	if got2 := m.l499FirstRescueLocked(got); len(got2) != 2 {
		t.Fatalf("marked twice: %v", got2)
	}
	m.r.next = 1
	if hasHedgeMark(m.l499FirstRescueLocked(base)) {
		t.Fatal("received bytes: marked")
	}
	m.r.next = 0
	m.h3 = false
	if hasHedgeMark(m.l499FirstRescueLocked(base)) {
		t.Fatal("no hedge3 exit: marked")
	}
	m.h3, m.iran = true, false
	if hasHedgeMark(m.l499FirstRescueLocked(base)) {
		t.Fatal("Kharej: marked")
	}
}
