package engine

import (
	"log"
	"sync/atomic"
	"time"
)

// HS2_L98_SILENTPICK (سوی ایران؛ بی تغییر سیم): واپسین داور لینک نخستین یک اتصال تازه.
//
// گام‌های pickFirstLite هر کدام تنها نشانهٔ خود را می‌بینند و گام بعدی کار پیشین را پس می‌گیرد. ردگیری با یک مسیر
// صف‌پر (lab/st98):
//   - l499FirstPick تنها لینک‌های با پینگ کهنه را کنار می‌گذارد. l480 لینکی شنوا ولی پرصف می‌داد و l499 آن را با
//     لینکی بی پینگ عوض می‌کرد که ۱ تا ۴ ثانیه ساکت بود: هر هشت مکث ۷ ثانیه‌ای اجرای b0 همین است؛
//   - l526FirstPick (litefast) اتصال را از لینک زنده به «بهترین مسیر» برمی‌گرداند که RTT آن از پیش از ایستادن مانده
//     است: حدود ۴۲۰ بار در ۴ اجرا، روی لینکی با ۳ تا ۱۴ ثانیه سکوت؛
//   - l573FirstPick از مسیری با ۳۰۰ میلی‌ثانیه ایست به لینکی با بیش از ۳ ثانیه سکوت رفت (۸ بار در ۲۴ اجرا، بی مکث بزرگ).
//
// اتصال تازه آن‌جا پشت صف می‌ماند و چون mConn ساخته نشده، جز l627 هیچ نجاتی آن را نمی‌بیند.
//
// این گام سن بایت بی‌پاسخ (l98Age) را می‌سنجد: لینکی که l98After یا بیشتر پاسخ نداده جای خود را به لینکی می‌دهد
// که سنش نصف یا کمتر است. لینک بی‌کار کنار نمی‌رود، حتی وقتی واپسین نوشتنش پاسخی نمی‌خواست (TCP چیزی بی‌تأیید
// ندارد)؛ اگر همه به یک اندازه ساکت باشند گزینش می‌ماند. تنها نخستین زیراتصال یک اتصال تازه؛ هیچ اتصال برپایی
// جابه‌جا نمی‌شود و چیزی فرستاده نمی‌شود.
var l98On atomic.Bool

func init() { l98On.Store(envBoolDefault("HS2_L98_SILENTPICK", false)) }

const (
	l98After = l478SilMin
	l98Near  = 300 * time.Millisecond // نامزدها: تا این اندازه از جوان‌ترین بیشتر
)

var l98Stat struct{ moved, kept, logAt atomic.Int64 }

// l98Age: سن کهنه‌ترین بایت یا پینگ بی‌پاسخ لینک، از واپسین پیشرفت؛ ۰ وقتی چیزی بی‌پاسخ نیست.
func l98Age(m *linkMeter) time.Duration {
	if m == nil {
		return 0
	}
	d := ctrlWaitOf(m)
	if rd, wr, ps := m.marks(); rd != 0 && wr > rd {
		d = max(d, time.Duration(ctrlNow()-max(rd, ps)))
	}
	return d
}

// l98FirstPick (pickFirstLite، پس از همهٔ گام‌ها).
func (e *mconnEdge) l98FirstPick(l Link, rel func()) (Link, func()) {
	if !l98On.Load() {
		return l, rel
	}
	mtr := linkMeterOf(l)
	age := l98Age(mtr)
	if age < l98After {
		return l, rel
	}
	if st, ok := linkTCPStatsOf(l); ok && st.unacked == 0 && st.notsent == 0 {
		if age = ctrlWaitOf(mtr); age < l98After { // همه تأیید شده: بی‌کار است، نه ساکت
			return l, rel
		}
	}
	failed := l539SkipIdx(e.failed)
	ok := func(ml *managedLink) bool {
		return ml.link != l && ml.mtr != nil && ml.mtr.lastRd.Load() != 0 && ml.aliveCheap() && ml.up() && !l655Stuck(ml.mtr) && !failed(ml.link)
	}
	e.lm.mu.RLock()
	best := age
	for _, ml := range e.lm.links {
		if ok(ml) {
			best = min(best, l98Age(ml.mtr))
		}
	}
	var skip []Link
	if best <= age/2 {
		for _, ml := range e.lm.links {
			if !ok(ml) || l98Age(ml.mtr) > best+l98Near {
				skip = append(skip, ml.link)
			}
		}
	}
	e.lm.mu.RUnlock()
	if best <= age/2 {
		if ol, orel, got := e.lm.pickSkip(append(skip, e.failed...)); got {
			rel()
			l98Log(l98Stat.moved.Add(1), l98Stat.kept.Load(), age, best)
			return ol, orel
		}
	}
	l98Log(l98Stat.moved.Load(), l98Stat.kept.Add(1), age, best)
	return l, rel
}

func l98Log(moved, kept int64, age, best time.Duration) {
	n := ctrlNow()
	if o := l98Stat.logAt.Load(); o != 0 && n-o < int64(10*time.Second) || !l98Stat.logAt.CompareAndSwap(o, n) {
		return
	}
	log.Printf("l98 silentpick: first subs moved off a silent link %d, no fresher link %d; last %v -> %v", moved, kept, age.Round(time.Millisecond), best.Round(time.Millisecond))
}
