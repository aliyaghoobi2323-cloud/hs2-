package engine

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func setL539(t *testing.T, on bool) {
	t.Helper()
	o := l539SkipFast.Load()
	l539SkipFast.Store(on)
	t.Cleanup(func() { l539SkipFast.Store(o) })
}

// TestL539SkipFastEquivalence: serially, pickSkip on the read-lock path
// chooses only links the old write-locked pickSkip could have chosen from the
// same state (every tie-break / steer draw walked), never a skipped link, and
// counts the placement the same way (curPicks +1, users +1), folds included;
// short and long (>= avoidSetMin) skip lists, steer on and off, key on/off.
func TestL539SkipFastEquivalence(t *testing.T) {
	setFastPick(t, true)
	for _, on := range []bool{true, false} {
		setL539(t, on)
		r := rand.New(rand.NewPCG(539, uint64(len(fmt.Sprint(on)))))
		for trial := 0; trial < 60; trial++ {
			m, ls := fpPool(r, 2+r.IntN(60), trial%2 == 1)
			for step := 0; step < 40; step++ {
				var skip []Link
				frac := 8
				if step%3 == 0 {
					frac = 2 // long skip list (set index)
				}
				for _, l := range ls {
					if r.IntN(frac) == 0 {
						skip = append(skip, l)
					}
				}
				allowed := oldChoices(t, m, func() *managedLink { ml, _ := m.pickLockedSkipFP(0, skip); return ml })
				before := map[*managedLink][2]int{}
				for _, ml := range m.links {
					before[ml] = [2]int{ml.curPicks(), int(ml.users.Load())}
				}
				l, rel, ok := m.pickSkip(skip)
				if !ok {
					if len(allowed) != 0 {
						t.Fatalf("on=%v trial %d step %d: no link, old had %d", on, trial, step, len(allowed))
					}
					continue
				}
				if slices.Contains(skip, l) {
					t.Fatalf("on=%v trial %d step %d: picked a skipped link", on, trial, step)
				}
				var got *managedLink
				for _, ml := range m.links {
					b := before[ml]
					if ml.link == l {
						got = ml
						b[0]++
						b[1]++
					}
					if ml.curPicks() != b[0] || int(ml.users.Load()) != b[1] {
						t.Fatalf("on=%v trial %d step %d link %d: picks/users %d/%d, want %v", on, trial, step, ml.id, ml.curPicks(), ml.users.Load(), b)
					}
				}
				if !allowed[got] {
					t.Fatalf("on=%v trial %d step %d: chose link %d, old chooses only %v", on, trial, step, got.id, ids(allowed))
				}
				if r.IntN(4) == 0 {
					rel()
				}
				if r.IntN(10) == 0 {
					sampleFold(m)
				}
			}
		}
	}
}

// TestL539SkipFastBurstSpread: a concurrent burst of skip picks spreads
// exactly as serial picks (no two land on a link that only looked free).
func TestL539SkipFastBurstSpread(t *testing.T) {
	setFastPick(t, true)
	setL539(t, true)
	ls := make([]*mcLink, 10)
	for i := range ls {
		ls[i] = newMCLink(capPortTags | capMConn)
	}
	m := mcManager(ls...)
	skip := []Link{ls[8], ls[9]}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 8*12; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if _, _, ok := m.pickSkip(skip); !ok {
				t.Error("no link")
			}
		}()
	}
	close(start)
	wg.Wait()
	for _, ml := range m.links {
		want := int32(12)
		if ml.link == Link(ls[8]) || ml.link == Link(ls[9]) {
			want = 0
		}
		if n := ml.curPicks(); n != int(want) || ml.users.Load() != want {
			t.Fatalf("link %d: %d picks %d users, want %d", ml.id, n, ml.users.Load(), want)
		}
	}
}

// TestL539SkipFastConcurrentChurn (run with -race): skip picks, held and
// plane picks and releases, while the pool folds and changes tiers under the
// write lock; every placement released once and the counts balance.
func TestL539SkipFastConcurrentChurn(t *testing.T) {
	setFastPick(t, true)
	setL539(t, true)
	r := rand.New(rand.NewPCG(7, 539))
	m, ls := fpPool(r, 40, true)
	for _, ml := range m.links {
		m.users.Add(-ml.users.Load())
		ml.users.Store(0)
	}
	var stop atomic.Bool
	var wg sync.WaitGroup
	for g := 0; g < 24; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			rr := rand.New(rand.NewPCG(uint64(g), 539))
			var rels []func()
			for !stop.Load() {
				var rel func()
				var ok bool
				switch rr.IntN(3) {
				case 0:
					var skip []Link
					for _, l := range ls {
						if rr.IntN(2) == 0 {
							skip = append(skip, l)
						}
					}
					_, rel, ok = m.pickSkip(skip)
				case 1:
					_, rel, ok = m.pickPlane(planeLight, nil)
				default:
					var w *holdWaiter
					_, rel, ok, w = m.pickHeld()
					if w != nil {
						m.cancelHeld(w)
					}
				}
				if ok {
					rels = append(rels, rel)
				}
				if len(rels) > 8 {
					rels[0]()
					rels = rels[1:]
				}
			}
			for _, f := range rels {
				f()
			}
		}(g)
	}
	// l669: under load the 300 folds were over before any goroutine ran
	// ("no fast skip pick", new code and rc15p26 alike): go on until one picked
	f0, t0 := l539Stat.fast.Load(), time.Now()
	for i := 0; i < 300 || l539Stat.fast.Load() == f0 && time.Since(t0) < 30*time.Second; i++ {
		m.mu.Lock()
		for _, ml := range m.links {
			ml.degraded = r.IntN(8) == 0
			ml.pressed = r.IntN(4) == 0
		}
		m.mu.Unlock()
		sampleFold(m)
	}
	stop.Store(true)
	wg.Wait()
	var users int64
	for _, ml := range m.links {
		users += int64(ml.users.Load())
	}
	if users != 0 || m.users.Load() != 0 {
		t.Fatalf("users left: links %d pool %d", users, m.users.Load())
	}
	if l539Stat.fast.Load() == f0 {
		t.Fatal("no fast skip pick")
	}
}

// TestL539SkipIdxMatchesContains: l539SkipIdx == slices.Contains, key on/off.
func TestL539SkipIdxMatchesContains(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 539))
	ls := make([]Link, 300)
	for i := range ls {
		ls[i] = newMCLink(capPortTags | capMConn)
	}
	for _, on := range []bool{true, false} {
		setL539(t, on)
		for round := 0; round < 100; round++ {
			var skip []Link
			for i, n := 0, r.IntN(320); i < n; i++ {
				skip = append(skip, ls[r.IntN(len(ls))])
			}
			in := l539SkipIdx(skip)
			for _, l := range ls {
				if in(l) != slices.Contains(skip, l) {
					t.Fatalf("on=%v round %d: mismatch", on, round)
				}
			}
		}
	}
}

func BenchmarkL539SkipPick500(b *testing.B) {
	r := rand.New(rand.NewPCG(1, 539))
	m, ls := fpPool(r, 500, false)
	var skip []Link
	for _, l := range ls[:450] {
		skip = append(skip, l)
	}
	lmFastPick.Store(true)
	for _, on := range []bool{false, true} {
		b.Run(fmt.Sprint("fast=", on), func(b *testing.B) {
			l539SkipFast.Store(on)
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					if _, rel, ok := m.pickSkip(skip); ok {
						rel()
					}
				}
			})
		})
	}
	l539SkipFast.Store(false)
}
