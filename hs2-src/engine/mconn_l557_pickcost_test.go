package engine

import (
	"fmt"
	"math/rand/v2"
	"testing"
)

// l557Pool: fpPool with nIr Iran IPs and nKh Kharej IPs on the paths.
func l557Pool(r *rand.Rand, n, nIr, nKh int) (*LinkManager, []*mcLink) {
	m, ls := fpPool(r, n, true)
	for _, l := range ls {
		l.mtr.path = fmt.Sprintf("10.0.0.%d>10.1.0.%d", r.IntN(nIr), r.IntN(nKh))
		l.mtr.lastRd.Store(ctrlNow())
	}
	return m, ls
}

// l557Avoid: a lite conn's second sub: its first sub's link and the l517
// mark (plus, with marks, the l480 live / pending and l501 fast marks).
func l557Avoid(first *mcLink, marks bool) []any {
	a := []any{avoidKey(first), &l517DivMark{keys: []any{avoidKey(first)}}}
	if marks {
		a = append(a, l480LiveMark{}, l480PendMark{}, l501FastMark{})
	}
	return a
}

// BenchmarkL557PickCall: one routine light second-sub pick (pickPlaneCall,
// the work done under a HS2_B457_PICKCAP slot) on pools of 50 / 200 / 500
// links, one Kharej IP, 1 or 4 Iran IPs, HS2_L557_DIVSKIP off and on.
func BenchmarkL557PickCall(b *testing.B) {
	defer l557DivSkip.Store(l557DivSkip.Load())
	for _, n := range []int{50, 200, 500} {
		for _, nIr := range []int{1, 4} {
			r := rand.New(rand.NewPCG(5, 57))
			m, ls := l557Pool(r, n, nIr, 1)
			for _, on := range []bool{false, true} {
				b.Run(fmt.Sprintf("n%d/ir%d/skip=%v", n, nIr, on), func(b *testing.B) {
					l557DivSkip.Store(on)
					for i := 0; i < b.N; i++ {
						if _, rel, ok := m.pickPlaneCall(planeLight, l557Avoid(ls[i%n], true)); ok {
							rel()
						}
					}
				})
			}
		}
	}
}

// TestL557CoveredNeverPlaces: whenever l557CoversLocked says a list covers
// the pool, a placement on it (every branch pickPlaneCallSkip0 runs) finds
// no link: skipping it cannot change the pick.
func TestL557CoveredNeverPlaces(t *testing.T) {
	r := rand.New(rand.NewPCG(55, 7))
	covered := 0
	for round := 0; round < 300; round++ {
		n := 2 + r.IntN(120)
		m, ls := l557Pool(r, n, 1+r.IntN(3), 1+r.IntN(2))
		mk := &l517DivMark{keys: []any{avoidKey(ls[r.IntN(n)])}}
		for _, both := range []bool{true, false} {
			m.mu.Lock()
			w, nw := m.l517WidenNLocked([]any{avoidKey(ls[r.IntN(n)])}, mk, both)
			cov := w != nil && nw == len(m.links)
			if cov && !m.l557CoversLocked(w) { // the count may only err towards "not covered"
				m.mu.Unlock()
				t.Fatalf("round %d both=%v: count says covered, the oracle disagrees", round, both)
			}
			m.mu.Unlock()
			if !cov {
				continue
			}
			covered++
			for k := 0; k < 5; k++ {
				if l, _, ok := m.pickPlaneCallSkip0(planeLight, w); ok {
					t.Fatalf("round %d both=%v: covered list placed on %v", round, both, l)
				}
			}
		}
	}
	if covered < 50 {
		t.Fatalf("only %d covered lists: the test proves little", covered)
	}
}

// TestL557DivSkipSameOrder: with the key on, l517Pick keeps CALLDIV's order:
// off both IPs when such a link exists, else off the Iran IP, else any link
// outside avoid; the same class the key-off pick lands in.
func TestL557DivSkipSameOrder(t *testing.T) {
	defer l557DivSkip.Store(l557DivSkip.Load())
	r := rand.New(rand.NewPCG(9, 557))
	class := func(m *LinkManager, ls []*mcLink, first *mcLink, l Link) int {
		fp, lp := first.mtr.path, linkMeterOf(l).path
		switch {
		case pathHost(fp) != pathHost(lp) && pathPeer(fp) != pathPeer(lp):
			return 0
		case pathHost(fp) != pathHost(lp):
			return 1
		}
		return 2
	}
	for round := 0; round < 200; round++ {
		n := 2 + r.IntN(80)
		nIr, nKh := 1+r.IntN(3), 1+r.IntN(2)
		m, ls := l557Pool(r, n, nIr, nKh)
		first := ls[r.IntN(n)]
		best := 2
		for _, l := range ls {
			if l != first {
				best = min(best, class(m, ls, first, l))
			}
		}
		for _, on := range []bool{false, true} {
			l557DivSkip.Store(on)
			for k := 0; k < 3; k++ {
				l, rel, ok := m.pickPlaneCallSkip(planeLight, l557Avoid(first, false))
				if !ok {
					t.Fatalf("round %d on=%v: no pick", round, on)
				}
				rel()
				if l == Link(first) {
					t.Fatalf("round %d on=%v: picked the avoided first link", round, on)
				}
				if c := class(m, ls, first, l); c != best {
					t.Fatalf("round %d on=%v ir=%d kh=%d: class %d, want %d", round, on, nIr, nKh, c, best)
				}
			}
		}
	}
}

// l557CoversLocked (m.mu held, tests: the oracle for l517Pick's count):
// every link of the pool is in list, so no placement on it can succeed.
func (m *LinkManager) l557CoversLocked(list []any) bool {
	if len(list) < len(m.links) {
		return false // fewer entries than links: some link is outside it
	}
	ax := newAvoidIndex(list)
	for _, ml := range m.links {
		if !ax.has(ml.link) {
			return false
		}
	}
	return true
}
