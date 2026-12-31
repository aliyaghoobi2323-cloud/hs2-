package engine

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// r39Rig: یک اتصال با یک زیراتصال ساکن روی هر لینک.
type r39Rig struct {
	m     *LinkManager
	clk   func() time.Time
	c     *mConn
	mls   []*managedLink
	cs    []*countedStream
	asked atomic.Int32
}

func newR39Rig(t *testing.T, on bool, drain ...bool) *r39Rig {
	t.Helper()
	old := r39On.Load()
	r39On.Store(on)
	t.Cleanup(func() { r39On.Store(old) })
	m, clk, _ := newV2Manager(nil, 1, 8, false)
	r := &r39Rig{m: m, clk: clk.Now}
	r.c = &mConn{iran: true, mode: planeLight}
	r.c.open = func(mPlane, []any) (mSub, any, error) {
		r.asked.Add(1)
		return nil, nil, errors.New("no link")
	}
	for _, d := range drain {
		r.add(t, d)
	}
	return r
}

func (r *r39Rig) add(t *testing.T, drain bool) *msub {
	pl := newV2PipeLink(t)
	cs := pl.open(t)
	now := r.clk()
	pl.flowMu.Lock()
	cs.link = pl.mtcpLink
	cs.lastActive = now.Add(-drainStall - time.Second)
	pl.flowMu.Unlock()
	ml := addManaged(r.m, pl)
	r.m.mu.Lock()
	ml.users.Store(1)
	if drain {
		ml.degraded, ml.draining, ml.drainSince = true, true, now.Add(-maxDrain-time.Second)
	}
	r.m.mu.Unlock()
	s := &msub{m: r.c, rw: &mconnSub{stream: cs}, dcSet: true, done: make(chan struct{})}
	s.l485Join = monoNano(time.Now().Add(-time.Minute))
	r.c.mu.Lock()
	r.c.subs = append(r.c.subs, s)
	r.c.mu.Unlock()
	cs.r39Sub.Store(s)
	r.mls, r.cs = append(r.mls, ml), append(r.cs, cs)
	return s
}

// tick: یک دور heal و پایان بستن‌هایش.
func (r *r39Rig) tick(t *testing.T) {
	t.Helper()
	r.m.heal(context.Background())
	within(t, 3*time.Second, "the reclaim round ends", func() bool {
		for _, ml := range r.mls {
			if ml.drainReclaim.Load() {
				return false
			}
		}
		return true
	})
}

func (r *r39Rig) closed() (n int) {
	for _, c := range r.cs {
		if c.done.Load() {
			n++
		}
	}
	return n
}

func (r *r39Rig) links() int {
	r.m.mu.RLock()
	defer r.m.mu.RUnlock()
	return len(r.m.links)
}

// هر دو همتا روی لینک فرسوده: بی کلید هر دو بسته می‌شوند و اتصال می‌میرد؛ با کلید
// هیچ‌کدام، پیوستن خواسته می‌شود، و با رسیدن همتای سالم هر دو بسته می‌شوند.
func TestR39BothSubsOnDegradedLinks(t *testing.T) {
	off := newR39Rig(t, false, true, true)
	off.tick(t)
	if off.closed() != 2 {
		t.Fatalf("key off: closed %d, want 2", off.closed())
	}
	r := newR39Rig(t, true, true, true)
	r.tick(t)
	if r.closed() != 0 || r.asked.Load() == 0 {
		within(t, time.Second, "a join is asked for", func() bool { return r.asked.Load() == 1 })
	}
	if r.closed() != 0 {
		t.Fatalf("closed %d subs of a connection without a healthy mate", r.closed())
	}
	s := r.add(t, false)
	s.l485Join = monoNano(time.Now()) // تازه پیوسته: هنوز همتا نیست
	r.tick(t)
	if r.closed() != 0 {
		t.Fatal("a sub that just joined counted as a healthy mate")
	}
	r.c.mu.Lock()
	s.l485Join = monoNano(time.Now().Add(-r39Settle))
	r.c.mu.Unlock()
	r.tick(t)
	if r.closed() != 2 || r.cs[2].done.Load() {
		t.Fatalf("closed %d, fresh sub closed %v; want the two old ones", r.closed(), r.cs[2].done.Load())
	}
}

// یک همتا سالم است: زیراتصال فرسوده مانند پیش بسته می‌شود، بی پیوستن تازه.
func TestR39HealthyMate(t *testing.T) {
	r := newR39Rig(t, true, true, false)
	r.tick(t)
	if !r.cs[0].done.Load() || r.cs[1].done.Load() || r.asked.Load() != 0 {
		t.Fatalf("closed %v %v asked %d", r.cs[0].done.Load(), r.cs[1].done.Load(), r.asked.Load())
	}
}

// همتایی که خودش در حال بسته شدن است همتا نیست.
func TestR39ClosingMate(t *testing.T) {
	r := newR39Rig(t, true, true, false)
	r.c.subs[1].r39Close = true
	r.tick(t)
	if r.closed() != 0 {
		t.Fatal("closed the last sub that is not closing")
	}
}

// سقف: لینک پس از maxDrainActive برای زیراتصال بی‌همتا می‌ماند، ولی نه تا ابد.
func TestR39HoldIsBounded(t *testing.T) {
	r := newR39Rig(t, true, true)
	r.tick(t)
	set := func(age time.Duration, stuck bool) {
		r.m.mu.Lock()
		r.mls[0].drainSince, r.mls[0].stuck = r.clk().Add(-age), stuck
		r.m.mu.Unlock()
	}
	set(maxDrainActive+time.Second, false)
	r.tick(t)
	if r.links() != 1 || r.closed() != 0 {
		t.Fatalf("links %d closed %d: want the link held", r.links(), r.closed())
	}
	set(maxDrainActive+r39Extra+time.Second, false)
	r.tick(t)
	if r.links() != 0 {
		t.Fatal("the link outlived the cap")
	}
	r = newR39Rig(t, true, true)
	set(r39Stuck+time.Second, true)
	r.tick(t)
	if r.closed() != 1 {
		t.Fatal("a stuck link's sub was held past its cap")
	}
}
