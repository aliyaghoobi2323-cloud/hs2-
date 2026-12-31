package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_P31_PAIRWATCH (هر دو سو، بی تغییر سیم، ‎=0 خاموش): فهرست l596 پیش از خاموش شمرده شدن لینک رها نمی‌کند.
//
// lab3 مرحلهٔ ۲۸: در قطع ۷ از ۸ لینک، اتصال‌هایی تا ۱۰ ثانیه گیر می‌کردند. بیشترشان سه زیراتصال داشتند، دو تا روی
// لینک مرده و سومی زنده. کاربر منتظر پاسخ دیگر نمی‌نوشت و چون یک لینک زنده بود b449 باز نمی‌کرد؛ تنها فهرست l596
// بایت لینک خاموش را به لینک زنده می‌دهد. l596 پس از l596Calm (۱٫۵ث) رها می‌کرد، ولی آستانهٔ خاموشی 3*rtt است؛ با
// rtt بالای ۵۰۰ms پیش از آن‌که لینک خاموش شمرده شود. اکنون تا لینک بایت در راه دارد دست‌کم تا آستانهٔ خود آن لینک
// (حداکثر l596Max) می‌ماند. گیر در هشت بلوک: ۷۱ به ۶.
var p31PairWatch atomic.Bool

func init() { p31PairWatch.Store(envBoolDefault("HS2_P31_PAIRWATCH", true)) }

// p31PairCalmN: بازدیدهایی که لینکی کند فهرست را بیش از l596Calm نگه داشت.
var p31PairCalmN atomic.Uint64

func p31PairLogPart() string {
	return fmt.Sprintf(" · p31 pairwatch %v longcalm %d", p31PairWatch.Load(), p31PairCalmN.Load())
}

// p31PairCalm (l596VisitLocked، لینک s هنوز خاموش شمرده نشده): تا کی باید پایید. صفر: همان l596Calm.
func p31PairCalm(s *msub) time.Duration {
	mtr := dcMeterOf(s)
	if !p31PairWatch.Load() || mtr == nil || !l596InFlight(s) {
		return 0
	}
	d := l596Th(s, mtr) + l596ResMin
	if p32JoinWatch.Load() {
		d = max(d, p32JoinCalm+l596Th(s, mtr)) // HS2_P32_JOINWATCH: تا حکم بی تأیید بودن هم برسد
	}
	if d > l596Calm {
		p31PairCalmN.Add(1)
	}
	return min(d, l596Max)
}
