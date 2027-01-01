package tou

import (
	"math/rand"
	"net/netip"
	"testing"
	"time"
)

// wayEvent: when the loss begins; the other ways have a history by then.
const wayEvent = 6 * time.Minute

type wayRun struct {
	moves int
	bad   time.Duration // on the way asked about
	left  time.Duration // it was first left at, -1: never
	last  From
}

// waysAt: the way in use at the start is from; loss is of one packet on a way.
func waysAt(t *testing.T, seed int64, d time.Duration, from, bad From, loss func(at time.Duration, f From) float64, load func(at time.Duration, f From) float64) (res wayRun) {
	r := rand.New(rand.NewSource(seed))
	i, p, now := splitPair(t)
	w := i.ways.Load()
	w.set(innerPair(i.p), []From{{A: netip.MustParseAddr("192.0.2.7")}, {Raw: true}})
	for k, x := range w.l {
		if x.addr == from {
			w.cur = k
		}
	}
	res.left = -1
	cur, tick := from, time.Duration(0)
	drive(i, p, now, d, func(at time.Duration, f From) bool { return r.Float64()*100 >= loss(at, f) }, func(at time.Duration, c From) {
		if c != cur {
			res.moves++
			cur = c
		}
		if c == bad {
			res.bad += 40 * time.Millisecond
		} else if at > wayEvent && res.left < 0 {
			res.left = at - wayEvent
		}
		if at >= tick && load != nil { // the peer's count, each 5 s
			tick = at + 5*time.Second
			n, l := 0, load(at, c)
			for range 1000 {
				if r.Float64()*100 < l {
					n++
				}
			}
			w.data(now.Add(at).Sub(i.start), 1000, uint64(n))
		}
		res.last = c
	})
	return
}

// A way that loses is left within 15 s for a clean one and seldom tried again;
// equal ways are stayed on.
func TestWayLoss(t *testing.T) {
	own, raw := From{A: netip.MustParseAddr("192.0.2.1")}, From{Raw: true}
	const min1, hour = wayEvent, time.Hour
	shut := func(f From) bool { return f == own }
	for _, c := range []struct {
		name  string
		start From
		loss  func(at time.Duration, f From) float64
		load  func(at time.Duration, f From) float64
		leave bool
		moves int
	}{
		{"raw 40 %, own shut", raw, func(at time.Duration, f From) float64 {
			if shut(f) {
				return 100
			} else if f == raw && at > min1 {
				return 40
			}
			return 0
		}, nil, true, 1},
		{"raw 3 % of the data only", raw, func(at time.Duration, f From) float64 {
			if shut(f) {
				return 100
			}
			return 0
		}, func(at time.Duration, f From) float64 {
			if f == raw && at > min1 {
				return 3
			}
			return 0
		}, true, 14},
		{"raw 40 %, own clean", raw, func(at time.Duration, f From) float64 {
			if f == own && at < 30*time.Second {
				return 100
			} else if f == raw && at > min1 {
				return 40
			}
			return 0
		}, nil, true, 2},
		{"all 5 %", own, func(at time.Duration, f From) float64 { return 5 }, func(time.Duration, From) float64 { return 2.5 }, false, 12}, // 80 before
	} {
		slow, moves, n := 0, 0, 20
		for s := range n {
			x := waysAt(t, int64(s), hour, c.start, c.start, c.loss, c.load)
			if c.leave && (x.left < 0 || x.left > 15*time.Second) {
				slow++
			}
			if moves = max(moves, x.moves); s == 0 {
				t.Logf("%s: %+v", c.name, x)
			}
		}
		t.Logf("%s: slow %d of %d, at most %d moves an hour", c.name, slow, n, moves)
		if slow > n/10 {
			t.Errorf("%s: %d of %d not left within 15 s", c.name, slow, n)
		}
		if moves > c.moves {
			t.Errorf("%s: %d moves in an hour", c.name, moves)
		}
	}
}
