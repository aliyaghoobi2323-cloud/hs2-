package engine

import (
	"runtime"
	"testing"
	"time"
)

func l642Keys(t *testing.T, on bool, max int) {
	o, f, m := l641Tomb.Load(), l502TombFor, l642TombMax
	t.Cleanup(func() { l641Tomb.Store(o); l502TombFor, l642TombMax = f, m })
	l641Tomb.Store(on)
	l642TombMax = max
	l502TombFor = l642TombMin
	if on {
		l502TombFor = l641TombFor
	}
}

// سقف: نسل پر زودتر می‌چرخد ولی هیچ شناسه‌ای پیش از ۳۰ ثانیه فراموش نمی‌شود؛ بی سقف عمر ۱۷۰ ثانیه است.
func TestL642TombCap(t *testing.T) {
	const per = 100
	l642Keys(t, true, per*mconnShards)
	var tb l502Tombs
	t0, at, top := time.Now(), map[uint64]time.Duration{}, 0
	for i := uint64(0); i < 60000; i++ { // ۱۰۰ پایان در ثانیه در یک تکه، ۶۰۰ ثانیه
		d := time.Duration(i) * 10 * time.Millisecond
		tb.add(i, t0.Add(d), true)
		tb.clean[i] = 1
		at[i] = d
		top = max(top, len(tb.cur)+len(tb.old))
		if d > 30*time.Second && !tb.has(i-2990, t0.Add(d)) {
			t.Fatalf("شناسه پس از ۲۹٫۹ ثانیه فراموش شد (در %v)", d)
		}
	}
	if top > 2*3001 {
		t.Fatalf("بیشینهٔ شناسه %d، انتظار حداکثر دو نسل ۳۰ ثانیه‌ای", top)
	}
	var lo l502Tombs // بار سبک، زیر سقف: ۱۷۰ ثانیه
	lo.add(1, t0, true)
	if !lo.has(1, t0.Add(169*time.Second)) || !lo.has(1, t0.Add(339*time.Second)) || lo.has(1, t0.Add(700*time.Second)) {
		t.Fatal("عمر سنگ‌قبر بلند درست نیست")
	}
}

// کلید خاموش: سقف هیچ اثری ندارد و عمر همان ۳۰ تا ۶۰ ثانیه است.
func TestL642TombOff(t *testing.T) {
	l642Keys(t, false, 1)
	var tb l502Tombs
	t0 := time.Now()
	tb.add(1, t0, true)
	tb.add(2, t0.Add(29*time.Second), true)
	if !tb.has(1, t0.Add(29*time.Second)) || tb.l642Full(t0.Add(40*time.Second)) || !tb.has(1, t0.Add(59*time.Second)) || tb.has(1, t0.Add(95*time.Second)) {
		t.Fatal("کلید خاموش رفتار پیشین را عوض کرد")
	}
}

// اتصالی که بی هیچ بایتی مرد، با عمر بلند هم دوباره پذیرفته می‌شود؛ شناسهٔ دیگر هرگز رد نمی‌شود.
func TestL642LegitNotRefused(t *testing.T) {
	l606Keys(t, true)
	l642Keys(t, true, l642TombMax)
	_, tbl, _ := l577Exit(t)
	now := time.Now()
	for id, used := range map[uint64]bool{7001: false, 7002: true} {
		sh := tbl.shard(id)
		sh.mu.Lock()
		sh.tomb.add(id, now.Add(-120*time.Second), used)
		sh.mu.Unlock()
	}
	for _, c := range []struct {
		id  uint64
		ok  bool
		why string
	}{{7001, true, "بی بایت"}, {7002, false, "پاسخ‌داده"}, {7003, true, "تازه"}} {
		mc := newMConnExit(c.id)
		ok, _ := tbl.l577Reserve(c.id, mc)
		if ok != c.ok {
			t.Errorf("شناسهٔ %s: پذیرفته %v، انتظار %v", c.why, ok, c.ok)
		}
		if ok {
			tbl.remove(c.id, mc)
		}
		mc.Close()
	}
}

// حافظهٔ هر سنگ‌قبر (دو نقشه، ۶۴ تکه) در چند اندازه؛ تنها گزارش و یک مرز گشاد.
func TestL642TombBytes(t *testing.T) {
	l642Keys(t, true, 1<<30)
	for _, n := range []int{50_000, 170_000, 500_000, 1_000_000} {
		var a, b runtime.MemStats
		tbl := newMConnTable()
		runtime.GC() // دو بار: زبالهٔ آزمون‌های پیشین و sync.Pool در میانهٔ سنجش آزاد نشود
		runtime.GC()
		runtime.ReadMemStats(&a)
		now, t0 := time.Now(), time.Now()
		for i := 0; i < n; i++ {
			id := newMConnID()
			sh := tbl.shard(id)
			sh.tomb.add(id, now, true)
			sh.tomb.clean[id] = 1
		}
		el := time.Since(t0)
		runtime.GC()
		runtime.ReadMemStats(&b)
		per := float64(int64(b.HeapAlloc)-int64(a.HeapAlloc)) / float64(n)
		t.Logf("شناسه %d: %.1f بایت برای هر کدام، جمع %.1f MB، %.0f نانوثانیه برای هر افزودن", n, per, per*float64(n)/1e6, float64(el.Nanoseconds())/float64(n))
		if per > 120 {
			t.Errorf("بیش از ۱۲۰ بایت برای هر شناسه: %.1f", per)
		}
		runtime.KeepAlive(tbl)
	}
}
