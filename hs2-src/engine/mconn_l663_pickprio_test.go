package engine

import (
	"context"
	"reflect"
	"sync"
	"testing"
	"time"
)

func setL663(t *testing.T, slots int) {
	old, cap0 := l663On.Load(), b457PickCap.Load()
	l663On.Store(true)
	sign := l668On.Swap(false) // رفتار خود l663/l666؛ نشانهٔ قطع در mconn_l668_sign_test.go
	b457SetPickCap(slots)
	t.Cleanup(func() { l668On.Store(sign); l663On.Store(old); b457PickCap.Store(cap0); l478SilHook.Store(nil) })
}

func l663Dark(dark bool) {
	f := func(*msub, int64) bool { return dark }
	l478SilHook.Store(&f)
}

func l663Conn() (*mConn, *msub, *mconnEdge) {
	s := &msub{}
	m := &mConn{iran: true, lite: true, mode: planeLight, subs: []*msub{s}}
	e := &mconnEdge{}
	e.b458MC.Store(m)
	return m, s, e
}

type l663Got struct {
	rel  func()
	dead bool
}

func l663Take(ctx context.Context, e *mconnEdge) chan l663Got {
	c := make(chan l663Got, 1)
	go func() { r, d := b457PickAcquireDG(ctx, false, e); c <- l663Got{r, d} }()
	return c
}

func l663WaitGot(t *testing.T, c chan l663Got, what string) l663Got {
	t.Helper()
	select {
	case g := <-c:
		return g
	case <-time.After(5 * time.Second):
		t.Fatal(what)
	}
	return l663Got{}
}

func l663Until(t *testing.T, what string, f func() bool) {
	t.Helper()
	for i := 0; !f(); i++ {
		if i > 2500 {
			t.Fatal(what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// ترتیب: نوبت‌های مشترک پر و ۲۰۰ عادی در صف؛ نجات همان دم نوبت می‌گیرد، تماس بی صف می‌گذرد، عادی می‌ماند.
func TestL663Order(t *testing.T) {
	setL663(t, 1)
	full := *b457PickCap.Load()
	full <- struct{}{}
	n0 := l663Norm.Load()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var norm []chan l663Got
	for i := 0; i < 200; i++ {
		_, _, e := l663Conn()
		norm = append(norm, l663Take(ctx, e))
	}
	l663Until(t, "normals not queued", func() bool { return l663Norm.Load() == n0+200 })
	m, _, e := l663Conn()
	done := m.l663Rescue()
	var held []l663Got
	for i := 0; i < l663Slots; i++ {
		held = append(held, l663WaitGot(t, l663Take(ctx, e), "rescue waits behind normals"))
	}
	third := l663Take(ctx, e) // سقف نوبت جدا هم هست
	select {
	case <-third:
		t.Fatal("past the lane's slots")
	case <-time.After(50 * time.Millisecond):
	}
	held[0].rel()
	l663WaitGot(t, third, "lane slot not passed on").rel()
	held[1].rel()
	done()
	if rel, dead := b457PickAcquireDG(ctx, true, e); dead {
		t.Fatal("call refused")
	} else {
		rel()
	}
	for _, c := range norm {
		if len(c) != 0 {
			t.Fatal("a normal pick passed a full queue")
		}
	}
	cancel()
	for _, c := range norm {
		l663WaitGot(t, c, "ctx end did not free the waiter").rel()
	}
	l663Until(t, "normal count leaked", func() bool { return l663Norm.Load() == n0 })
	if len(full) != 1 || len(l663Lane) != 0 {
		t.Fatalf("slots leaked: shared %d lane %d", len(full), len(l663Lane))
	}
}

// گرسنگی: زیر سیل پیوستهٔ نجات، عادی‌ها از نوبت مشترک می‌گذرند.
func TestL663NoStarve(t *testing.T) {
	setL663(t, 2)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m, _, e := l663Conn()
			defer m.l663Rescue()()
			for ctx.Err() == nil {
				rel, _ := b457PickAcquireDG(ctx, false, e)
				time.Sleep(200 * time.Microsecond)
				rel()
			}
		}()
	}
	time.Sleep(20 * time.Millisecond)
	for i := 0; i < 50; i++ {
		_, _, e := l663Conn()
		l663WaitGot(t, l663Take(ctx, e), "a normal pick starves").rel()
	}
	cancel()
	wg.Wait()
	if len(l663Lane) != 0 || len(*b457PickCap.Load()) != 0 {
		t.Fatal("slots leaked")
	}
}

// سقف صف عادی با هر رد شدن بالا می‌رود؛ لینک تاریک و تماس رد نمی‌شوند.
func TestL663Hold(t *testing.T) {
	setL663(t, 2)
	l663Dark(false)
	n0 := l663Norm.Load()
	defer l663Norm.Store(n0)
	m, s, _ := l663Conn()
	now := time.Now()
	try := func(n int64) bool {
		l663Norm.Store(n)
		m.mu.Lock()
		defer m.mu.Unlock()
		return m.l663HoldLocked(s, now)
	}
	if try(l663Max - 1) {
		t.Fatal("held below the bound")
	}
	if !try(l663Max) || try(l663Max) {
		t.Fatal("the bound does not grow with a hold")
	}
	if !try(l663Top) || !try(l663Top) || !try(l663Top) || try(l663Top-1) {
		t.Fatal("the top bound")
	}
	m.b458Stamp(now)
	if try(l663Top) {
		t.Fatal("a call held")
	}
	m.b458LatAt.Store(0)
	l663Dark(true)
	if try(l663Top) {
		t.Fatal("a dark conn held")
	}
	l663On.Store(false)
	l663Dark(false)
	if try(1 << 20) {
		t.Fatal("key off")
	}
}

// فهرست‌های یک‌باره همان فهرست‌های l517WidenNLocked‌اند.
func TestL663WidenSame(t *testing.T) {
	m := &LinkManager{}
	for i := 0; i < 3; i++ {
		for _, p := range []string{"10.0.0.1>9.0.0.1", "10.0.0.2>9.0.0.1", "10.0.0.2>9.0.0.2", "10.0.0.3>9.0.0.3", ""} {
			m.links = append(m.links, &managedLink{link: &fakeLink{}, mtr: &linkMeter{path: p}})
		}
	}
	for i := range m.links {
		mk := &l517DivMark{keys: []any{avoidKey(m.links[i].link), avoidKey(m.links[(i+4)%len(m.links)].link)}}
		avoid := []any{"x"}
		wb, nb := m.l517WidenNLocked(avoid, mk, true)
		wi, ni := m.l517WidenNLocked(avoid, mk, false)
		b, w, n, k := m.l663WidenRLocked(avoid, mk)
		if !reflect.DeepEqual(wb, b) || !reflect.DeepEqual(wi, w) || n != nb || k != ni {
			t.Fatalf("link %d: %d/%d %d/%d", i, n, nb, k, ni)
		}
	}
}
