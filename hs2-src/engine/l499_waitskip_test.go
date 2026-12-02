package engine

import (
	"testing"
	"time"
)

func withL499Wait(t *testing.T, d time.Duration) {
	t.Helper()
	old := l499WaitNs.Load()
	l499SetWait(d)
	t.Cleanup(func() { l499WaitNs.Store(old) })
}

// A light placement leaves out the links whose oldest control ping has
// waited WAITMS+ while another link can take it; with every link waiting the
// old choice stands; key off: no change.
func TestL499WaitSkipPlane(t *testing.T) {
	withDupPaths(t, false)
	withL499Wait(t, time.Second)
	m, ls := pathLinks("a>x", "a>x", "a>x", "a>x")
	ls[1].mtr.ctrlWait.Store(ctrlNow() - int64(3*time.Second))
	ls[2].mtr.ctrlWait.Store(ctrlNow() - int64(3*time.Second))
	ls[3].mtr.ctrlWait.Store(ctrlNow() - int64(200*time.Millisecond)) // under the threshold
	pick := func(n int) []int {
		got := make([]int, len(ls))
		for i := 0; i < n; i++ {
			l, rel, ok := m.pickPlane(planeLight, nil)
			if !ok {
				t.Fatal("no link picked")
			}
			got[linkIndex(ls, l)]++
			rel()
		}
		return got
	}
	m0 := l499Stat.planeMoved.Load()
	if got := pick(80); got[1]+got[2] != 0 || got[0] == 0 || got[3] == 0 {
		t.Fatalf("waiting links picked: %v", got)
	}
	if l499Stat.planeMoved.Load()-m0 != 80 {
		t.Fatal("planeMoved not counted")
	}
	// every link waiting: the old choice stands
	ls[0].mtr.ctrlWait.Store(ctrlNow() - int64(3*time.Second))
	ls[3].mtr.ctrlWait.Store(ctrlNow() - int64(3*time.Second))
	s0 := l499Stat.planeSame.Load()
	if got := pick(40); got[0]+got[1]+got[2]+got[3] != 40 {
		t.Fatalf("all waiting: %v", got)
	}
	if l499Stat.planeSame.Load()-s0 != 40 {
		t.Fatal("planeSame not counted")
	}
	// key off: waiting links take placements again
	l499SetWait(0)
	ls[0].mtr.ctrlWait.Store(0)
	ls[3].mtr.ctrlWait.Store(0)
	if got := pick(200); got[1]+got[2] == 0 {
		t.Fatalf("key off still skips: %v", got)
	}
}

// The first sub (pickWait's pool order) moves off a waiting link onto one
// that is not; a link that is not waiting is kept.
func TestL499WaitSkipFirst(t *testing.T) {
	withL499Wait(t, time.Second)
	m, ls := pathLinks("a>x", "a>x", "a>x")
	ls[0].mtr.ctrlWait.Store(ctrlNow() - int64(5*time.Second))
	ls[1].mtr.ctrlWait.Store(ctrlNow() - int64(5*time.Second))
	e := &mconnEdge{lm: m}
	released := 0
	m0 := l499Stat.firstMoved.Load()
	l, rel := e.l499FirstPick(ls[0], func() { released++ })
	if l != Link(ls[2]) || released != 1 {
		t.Fatalf("got link %d released %d, want link 2 and the old placement released", linkIndex(ls, l), released)
	}
	rel()
	if l499Stat.firstMoved.Load()-m0 != 1 {
		t.Fatal("firstMoved not counted")
	}
	released = 0
	if l, _ := e.l499FirstPick(ls[2], func() { released++ }); l != Link(ls[2]) || released != 0 {
		t.Fatal("a link that is not waiting was moved")
	}
	// all waiting: kept
	ls[2].mtr.ctrlWait.Store(ctrlNow() - int64(5*time.Second))
	s0 := l499Stat.firstSame.Load()
	if l, _ := e.l499FirstPick(ls[1], func() { released++ }); l != Link(ls[1]) || released != 0 {
		t.Fatal("all waiting: the first pick was moved")
	}
	if l499Stat.firstSame.Load()-s0 != 1 {
		t.Fatal("firstSame not counted")
	}
}
