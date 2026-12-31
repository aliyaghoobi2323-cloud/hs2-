package engine

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_P55_SLOWPAIR (هر دو سو، بی تغییر سیم؛ روشن از rc15p33، =0 خاموش).
//
// مرحلهٔ ۵۵ (lab3، ردپای HS2_R55_TRACE): پس از افت ۲۰٪ روی v6 پیام یا پاسخ ۱۶۰ بایتی یک اتصال آرام ۳ ثانیه و بیشتر پشت صف
// لینک v6 می‌ماند (نویسنده در smux ایستاده یا بایت در صف هسته). لینک کند است نه خاموش: هر چند ده میلی‌ثانیه
// می‌خواند و bytes_acked پیش می‌رود، پس l596Silent هرگز درست نمی‌شود. زیراتصال دوم روی مسیری سالم ظرف یک ثانیه
// می‌پیوندد و اتصال در فهرست l596 است، ولی هیچ کس بایت را به آن نمی‌دهد.
//
// اکنون در همان نگاه فهرست: اگر از واپسین تکهٔ آن زیراتصال p55After گذشته و هنوز نوشته نشده، یا نوشته شده و از همتا
// چیزی پس از آن نرسیده، یک نسخه از آن به زیراتصالی روی مسیر دیگر می‌رود که لینکش شنیده می‌شود و خودش صفی ندارد. هر بایت
// یک بار (l596End) و گیرنده نسخهٔ دوم را با offset می‌اندازد، همان راه l596. اصلی عوض نمی‌شود. تماس، سنگین و نواری نه.
//
// نیمهٔ دوم (ایران، l597Look): ۴۲٪ مکث‌ها تنها همان یک زیراتصال v6 را داشتند. نگاه LONEDARK با نخستین خواندن لینک تمام می‌شد
// («تاریک نیست») و زیراتصال دوم هرگز باز نمی‌شد. rtt پینگ همان لینک در آن دم میانهٔ ۵٫۶ث بود و srtt هسته ۸۸ms. اکنون
// اگر پاسخی نرسیده و این rtt دست‌کم p55LoneRTT است، همان راه l597 (با سقف نرخ l573Take) زیراتصال دوم را باز می‌کند.
//
// مرحلهٔ ۵۸: آن نگاه یک بار و در ۳۰۰ms بود و rtt ذخیره‌شده تا پاسخ پینگ کهنه می‌ماند. چهار گشایش ۴٫۶ث مرحلهٔ ۵۵ در آن دم ۱۶۸ms
// دیدند و کمتر از ۰٫۵ث پس از گام ۱ث عدد ۱۶۸۳ شد؛ از ۱۶ تک‌زیراتصال رهاشده که به ۱٫۵ث رسیدند ۱۵ تا rtt دست‌کم ۱ث داشتند. اکنون پینگی
// که هنوز بی پاسخ مانده هم سن خود را می‌دهد (ctrlWaitOf) و نگاه تا l597Until تکرار می‌شود، مگر پاسخ برسد.
//
// سقف کل (مرحلهٔ ۵۶، p55Take): وقتی همهٔ مسیرها کندند هر اتصال سبک نامزد نسخهٔ دوم است و خود نسخه‌ها صف را درازتر می‌کنند.
// کل پردازه بیش از p55Rate بایت در ثانیه (یا p55PerConn برای هر اتصال باز، هر کدام بیشتر) با انبار p55Burst ثانیه نمی‌فرستد؛
// نیمهٔ دوم انبار تنها برای نسخه‌های کوچک (تا p55Small) است تا تکه‌های بزرگ جای پیام‌ها را نگیرند.
var p55On atomic.Bool

func init() { p55On.Store(envBoolDefault("HS2_P55_SLOWPAIR", true)) }

const (
	p55AfterMin = 400 * time.Millisecond
	p55AfterMax = time.Second
	p55LoneRTT  = time.Second
	p55TgtRd    = 5 * time.Second // لینک آرام دیر می‌خواند؛ نسخهٔ گم‌شده چیزی را خراب نمی‌کند
)

const (
	p55Rate    = 512 << 10
	p55PerConn = 64
	p55Burst   = 4
	p55Small   = 4 << 10
)

// p55Bucket: قفل برگ؛ زیر m.mu گرفته می‌شود و زیر آن هیچ قفلی نه.
type p55Bucket struct {
	mu   sync.Mutex
	at   time.Time
	left float64
}

var p55B p55Bucket

func (k *p55Bucket) take(n int, open int64, now time.Time) bool {
	rate := float64(max(p55Rate, open*p55PerConn))
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.at.IsZero() {
		k.at, k.left = now, rate*p55Burst
	} else if d := now.Sub(k.at); d > 0 {
		k.at, k.left = now, min(k.left+d.Seconds()*rate, rate*p55Burst)
	}
	low := 0.0
	if n > p55Small {
		low = rate * p55Burst / 2
	}
	if k.left-float64(n) < low {
		return false
	}
	k.left -= float64(n)
	return true
}

func p55Take(n int, now time.Time) bool {
	if !p55B.take(n, mconnStat.open.Load(), now) {
		p55Stat.capped.Add(1)
		return false
	}
	p55Stat.bytes.Add(uint64(n))
	return true
}

var p55Stat struct{ blocked, unanswered, noTgt, lone, capped, bytes atomic.Uint64 }

func p55LogPart() string {
	t := &p55Stat
	return fmt.Sprintf(" · p55 slowpair %v blocked %d unanswered %d notgt %d lone %d capped %d (%d B)", p55On.Load(), t.blocked.Load(), t.unanswered.Load(), t.noTgt.Load(), t.lone.Load(), t.capped.Load(), t.bytes.Load())
}

// p55SlowLocked (l596VisitLocked، لینک s خاموش نیست).
func (m *mConn) p55SlowLocked(s *msub, now time.Time, nowc int64) {
	if !p55On.Load() || m.callOn || s.p32Heavy() || s.lastPush.IsZero() ||
		now.Sub(s.lastPush) < min(max(p55AfterMin, 3*s.subSrtt), p55AfterMax) ||
		!l683AnyFrom(s, max(m.l596Off, s.l596End, s.l595End)) {
		return
	}
	blocked := s.cur != nil && s.cur.seq() || len(s.q) > 0
	if !blocked {
		for _, x := range m.subs {
			if x.lastRecv.Load() > monoNano(s.lastPush) {
				return // همتا پس از آن چیزی گفته است
			}
		}
	}
	var b *msub
	for _, x := range m.subs {
		if p55TargetOK(x, s, nowc) && (b == nil || x.lastRecv.Load() > b.lastRecv.Load()) {
			b = x
		}
	}
	if b == nil {
		p55Stat.noTgt.Add(1)
		return
	}
	if m.l596ResendToLocked(s, b, now, func(n int) bool { return p55Take(n, now) }) {
		if blocked {
			p55Stat.blocked.Add(1)
		} else {
			p55Stat.unanswered.Add(1)
		}
	}
}

func p55TargetOK(x, s *msub, nowc int64) bool {
	if x == s || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.rrAband || x.b449Kill || x.bulk.Load() ||
		x.dc.isDark || x.dc.txDark || x.cur != nil || len(x.q) > 0 || l596Silent(x, nowc) {
		return false
	}
	mx, ms := dcMeterOf(x), dcMeterOf(s)
	return mx != nil && ms != nil && mx.path != ms.path && mx.l664At.Load() == 0 && x.p32TxDead(mx) == 0 && time.Duration(nowc-mx.lastRd.Load()) < p55TgtRd
}

// p55LoneSlow (l597Look، لینک خاموش نیست): پیام لحظهٔ at بی پاسخ مانده و پینگ لینک پشت صف است.
func p55LoneSlow(s *msub, at, nowc int64) bool {
	if !p55On.Load() {
		return false
	}
	mtr := dcMeterOf(s)
	if mtr == nil || max(time.Duration(mtr.rttMicros.Load())*time.Microsecond, ctrlWaitOf(mtr)) < p55LoneRTT || !p55LoneOpen(s, at, nowc) {
		return false
	}
	p55Stat.lone.Add(1)
	return true
}

// p55LoneOpen: پیام لحظهٔ at هنوز بی پاسخ است؛ l597Look تا l597Until دوباره نگاه می‌کند.
func p55LoneOpen(s *msub, at, nowc int64) bool {
	return p55On.Load() && s.lastRecv.Load() <= monoNano(time.Now())-(nowc-at)
}
