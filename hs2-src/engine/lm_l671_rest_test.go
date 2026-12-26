package engine

import (
	"testing"
	"time"
)

// لینکی که جایگزین شد، به خدمت برگشت و باز ایستاد: نشان می‌خورد ولی تا l655Rest پس از بازگشت دوباره خواسته نمی‌شود؛ پس از آن می‌شود.
func TestL671ReplaceRest(t *testing.T) {
	setL655(t, true)
	a, b := newL576Link("10.0.0.1"), newL576Link("10.0.0.2")
	lm, add := l576Pool(a, b)
	add()
	ml := lm.links[0]
	bad := tcpStat{bytesAcked: 1, unacked: 9, rtoUs: 22e6, minRttUs: 80e3}
	good := tcpStat{bytesAcked: 1, rtoUs: 300e3, minRttUs: 80e3}
	sts := map[*managedLink]*l655St{}
	now := ctrlNow()
	run := func(d time.Duration, st tcpStat) {
		for e := now + int64(d); now < e; {
			now += int64(l655Tick)
			a.mtr.lastRd.Store(now)
			b.mtr.lastRd.Store(now)
			lm.l655Pass(sts, now, func(l Link) (tcpStat, bool) {
				if l == Link(a) {
					return st, true
				}
				return good, true
			})
		}
	}
	r0, k0, s0 := l655Stat.replaced.Load(), l655Stat.back.Load(), l655Stat.rest.Load()
	n := func() uint64 { return l655Stat.replaced.Load() - r0 }
	run(5*time.Second, bad)
	if n() != 1 || !ml.degraded {
		t.Fatalf("تعویض نخست: %d", n())
	}
	run(time.Second, good)
	if l655Stat.back.Load()-k0 != 1 || ml.degraded {
		t.Fatal("به خدمت برنگشت")
	}
	ml.retiring = false // چرخهٔ health کنار رفتن را تمام کرد
	run(l655Rest-2*time.Second, bad)
	if n() != 1 || ml.degraded {
		t.Fatalf("در زمان آرامش دوباره خواسته شد: %d", n())
	}
	if !l655Stuck(a.mtr) {
		t.Fatal("نشان باید در زمان آرامش هم بنشیند")
	}
	if g := l655Stat.rest.Load() - s0; g != 1 {
		t.Fatalf("شمارندهٔ rest %d، انتظار ۱", g)
	}
	run(3*time.Second, bad)
	if n() != 2 || !ml.degraded {
		t.Fatalf("پس از زمان آرامش: %d", n())
	}
	lm.links = nil
	lm.l655Pass(sts, now, func(Link) (tcpStat, bool) { return good, true })
}
