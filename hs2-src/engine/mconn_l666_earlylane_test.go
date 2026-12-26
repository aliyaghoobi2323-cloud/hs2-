package engine

import (
	"context"
	"testing"
	"time"
)

func setL666(t *testing.T, on bool) {
	setL663(t, 1)
	old := l666On.Load()
	l666On.Store(on)
	t.Cleanup(func() { l666On.Store(old) })
}

func hasL666(a []any) bool { _, ok := takeL666Mark(a); return ok }

// نشان تنها برای نجات بی‌پاسخ، تنها با هر دو کلید، تنها در ایران.
func TestL666MarkOnlyRescue(t *testing.T) {
	setL666(t, true)
	old := l499FirstRescueOn.Load()
	l499FirstRescueOn.Store(true)
	t.Cleanup(func() { l499FirstRescueOn.Store(old) })
	m := &mConn{iran: true, h3: true}
	base := []any{"k"}
	got := m.l499FirstRescueLocked(base)
	if !hasHedgeMark(got) || !hasL666(got) {
		t.Fatalf("rescue not marked: %v", got)
	}
	if rest, _ := takeL666Mark(got); len(rest) != 2 || rest[0] != "k" || !hasHedgeMark(rest) {
		t.Fatalf("mark not taken out: %v", rest)
	}
	m.r.next = 1
	if hasL666(m.l499FirstRescueLocked(base)) {
		t.Fatal("a conn that received bytes: marked")
	}
	m.r.next = 0
	l663On.Store(false)
	if hasL666(m.l499FirstRescueLocked(base)) {
		t.Fatal("marked without PICKPRIO")
	}
	l663On.Store(true)
	l666On.Store(false)
	if hasL666(m.l499FirstRescueLocked(base)) {
		t.Fatal("key off: marked")
	}
	l666On.Store(true)
	if hasL666((&mConn{h3: true}).l666MarkAvoid(nil)) {
		t.Fatal("Kharej: marked")
	}
}

// نوبت مشترک پر: hedge معمول رد می‌شود، نجات از نوبت جدا می‌رود، با نقش hedge؛ کلید خاموش مانند امروز.
func TestL666OpenLane(t *testing.T) {
	if !rc15HedgeNoWait {
		t.Skip("HEDGE_NOWAIT off")
	}
	setLite(t, true)
	setHedge3(t, true)
	setL666(t, true)
	full := *b457PickCap.Load()
	full <- struct{}{}
	open := func(avoid []any) error {
		l := newMCLink(capPortTags | capMConn)
		l.mtr.peerInfo.Store(&peerInfo{V2: true, Caps: capPortTags | capMConn, Ext: capExtLiteHedge})
		e := &mconnEdge{ctx: context.Background(), lm: mcManager(l), port: 443, id: 78, first: true}
		_, _, err := e.open(planeLight, avoid)
		if err == nil {
			if h := l.firstWrite(t); len(h) < 12 || h[11] != mconnRoleHedge {
				t.Fatalf("role: %v", h)
			}
		}
		return err
	}
	n0, l0 := rc15bStat.noWait.Load(), l666Stat.lane.Load()
	if open([]any{hedgeMark{}}) == nil || rc15bStat.noWait.Load() != n0+1 {
		t.Fatal("an ordinary hedge waited")
	}
	m := &mConn{iran: true}
	if err := open(m.l666MarkAvoid([]any{hedgeMark{}})); err != nil || l666Stat.lane.Load() != l0+1 {
		t.Fatalf("rescue refused: %v", err)
	}
	l666On.Store(false)
	if open(m.l666MarkAvoid([]any{hedgeMark{}})) == nil {
		t.Fatal("key off: waited")
	}
	if len(l663Lane) != 0 || len(full) != 1 {
		t.Fatal("slots leaked")
	}
}

// انتظار کران دارد: زمان، پایان اتصال، شمار منتظران.
func TestL666WaitBounds(t *testing.T) {
	setL666(t, true)
	full := *b457PickCap.Load()
	full <- struct{}{}
	for i := 0; i < l663Slots; i++ {
		l663Lane <- struct{}{}
	}
	t0 := time.Now()
	if _, ok := l666Acquire(context.Background()); ok {
		t.Fatal("a slot out of nowhere")
	}
	if d := time.Since(t0); d < l666Wait || d > l666Wait+3*time.Second {
		t.Fatalf("waited %v", d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, ok := l666Acquire(ctx); ok {
		t.Fatal("ended conn got a slot")
	}
	l666Stat.waiting.Add(l666Max)
	f0 := l666Stat.full.Load()
	if _, ok := l666Acquire(context.Background()); ok || l666Stat.full.Load() != f0+1 {
		t.Fatal("past the waiters' bound")
	}
	l666Stat.waiting.Add(-l666Max)
	c := make(chan func(), 1)
	go func() { r, _ := l666Acquire(context.Background()); c <- r }()
	l663Until(t, "not waiting", func() bool { return l666Stat.waiting.Load() == 1 })
	<-l663Lane
	r := <-c
	if r == nil {
		t.Fatal("a freed lane slot was not taken")
	}
	r()
	for len(l663Lane) > 0 {
		<-l663Lane
	}
	if l666Stat.waiting.Load() != 0 || len(full) != 1 {
		t.Fatal("leak")
	}
}
