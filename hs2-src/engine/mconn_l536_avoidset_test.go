package engine

import (
	"math/rand/v2"
	"slices"
	"testing"
)

type l536Mark struct{ n int }
type l536IfMark struct{ v any }

// TestL536AvoidIndexMatchesAvoided: has() == avoided() for random pools and
// avoid lists (link pointers, avoid keys, marks, unhashable entries, nil),
// above and below avoidSetMin, with the key on and off.
func TestL536AvoidIndexMatchesAvoided(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 36))
	ls := make([]*mcLink, 600)
	for i := range ls {
		ls[i] = newMCLink(capPortTags | capMConn)
	}
	for _, on := range []bool{true, false} {
		l536AvoidSet.Store(on)
		for round := 0; round < 300; round++ {
			n := r.IntN(520)
			if round%4 == 0 {
				n = r.IntN(avoidSetMin + 2)
			}
			avoid := make([]any, 0, n+4)
			for i := 0; i < n; i++ {
				switch r.IntN(10) {
				case 0:
					avoid = append(avoid, l536Mark{r.IntN(3)})
				case 1:
					avoid = append(avoid, l536IfMark{[]int{1}}) // unhashable value inside
				case 2:
					avoid = append(avoid, nil)
				default:
					avoid = append(avoid, avoidKey(ls[r.IntN(len(ls))]))
				}
			}
			x := newAvoidIndex(avoid)
			if on && n >= avoidSetMin && x.set == nil {
				t.Fatalf("round %d: no set for %d entries", round, n)
			}
			for _, l := range ls {
				if got, want := x.has(l), avoided(l, avoid); got != want {
					t.Fatalf("on=%v round %d n=%d: has=%v avoided=%v", on, round, n, got, want)
				}
			}
		}
	}
	l536AvoidSet.Store(true)
}

// TestL536PickSameWithAvoidSet: with a long avoid list (half the pool)
// pickPlaneTiersFP0 never picks an avoided link, with the key on and off.
func TestL536PickSameWithAvoidSet(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 536))
	m, ls := fpPool(r, 500, false)
	defer l536AvoidSet.Store(true)
	for round := 0; round < 50; round++ {
		var avoid []any
		for _, l := range ls {
			if r.IntN(2) == 0 {
				avoid = append(avoid, avoidKey(l))
			}
		}
		for _, on := range []bool{false, true} {
			l536AvoidSet.Store(on)
			for k := 0; k < 30; k++ {
				m.mu.Lock()
				ml, _ := m.pickPlaneTiersFP0(planeLight, avoid, m.exitInfo.Load(), nil)
				m.mu.Unlock()
				if ml == nil {
					t.Fatalf("round %d on=%v: no pick", round, on)
				}
				if avoided(ml.link, avoid) {
					t.Fatalf("round %d on=%v: picked an avoided link", round, on)
				}
			}
		}
	}
}

func BenchmarkL536PickAvoid500(b *testing.B) {
	r := rand.New(rand.NewPCG(1, 2))
	m, ls := fpPool(r, 500, false)
	var avoid []any
	for _, l := range ls[:450] {
		avoid = append(avoid, avoidKey(l))
	}
	for _, on := range []bool{false, true} {
		name := "list"
		if on {
			name = "set"
		}
		b.Run(name, func(b *testing.B) {
			l536AvoidSet.Store(on)
			for i := 0; i < b.N; i++ {
				m.mu.Lock()
				m.pickPlaneTiersFP0(planeLight, avoid, m.exitInfo.Load(), nil)
				m.mu.Unlock()
			}
		})
	}
	l536AvoidSet.Store(true)
}

// TestL536SkipIndexMatchesContains: skipIndex.has == slices.Contains.
func TestL536SkipIndexMatchesContains(t *testing.T) {
	r := rand.New(rand.NewPCG(9, 536))
	ls := make([]Link, 600)
	for i := range ls {
		ls[i] = newMCLink(capPortTags | capMConn)
	}
	for _, on := range []bool{true, false} {
		l536AvoidSet.Store(on)
		for round := 0; round < 200; round++ {
			var skip []Link
			for i, n := 0, r.IntN(520); i < n; i++ {
				skip = append(skip, ls[r.IntN(len(ls))])
			}
			x := newSkipIndex(skip)
			for _, l := range ls {
				if got, want := x.has(l), slices.Contains(skip, l); got != want {
					t.Fatalf("on=%v round %d: has=%v contains=%v", on, round, got, want)
				}
			}
		}
	}
	l536AvoidSet.Store(true)
}
