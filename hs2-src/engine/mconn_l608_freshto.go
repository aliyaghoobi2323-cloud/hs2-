package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L608_FRESHTO (هر دو سو، پیش‌فرض خاموش، بی تغییر سیم): هدف بازفرست تکه‌های تماس (b270 و cs223). پرچم DARK
// پس از max(darkcallAfter، چند srtt) می‌آید؛ تا آن زمان لینک کند قطع‌شده زنده شمرده
// می‌شد و تکه‌ها روی همان می‌رفتند، با آن‌که زیراتصال دیگری همین حالا می‌خواند
// (l600 N1 تماس 2: سه بازفرست، سکوت ۲٫۲۷ ثانیه). اکنون هدفی که l608Stale چیزی
// نخوانده به زیراتصالی تازه‌خوانده می‌بازد؛ اگر چنین زیراتصالی نیست، همان هدف پیشین.
// با عوض شدن هدف، آنچه تنها به هدف پیشین داده شده بود دوباره بررسی می‌شود.
// lab3، چهار جفت قطع: بازفرست به هدف مرده 288:2، ولی تماس ساکت بیش از ۱ ثانیه 129:128؛
// پس خاموش مانده است.
var l608FreshTo atomic.Bool

const l608Stale = 300 * time.Millisecond

var l608FStat struct {
	moved atomic.Uint64 // هدف کهنه به تازه عوض شد
	noAlt atomic.Uint64 // هدف کهنه، زیراتصال تازه‌ای نبود
	again atomic.Uint64 // هدف بازفرست در میانهٔ تاریکی عوض شد
}

func init() { l608FreshTo.Store(envBoolDefault("HS2_L608_FRESHTO", false)) }

func l608LogPart() string {
	s := &l608FStat
	return fmt.Sprintf(" · l608 freshto %v moved %d noalt %d again %d", l608FreshTo.Load(), s.moved.Load(), s.noAlt.Load(), s.again.Load())
}

// l608Idle: از واپسین خواندن لینک x چه گذشته (نادرست: نامعلوم).
func l608Idle(x *msub, nowc int64) (time.Duration, bool) {
	rd := x.dc.lastRd // نگاه پیشین تایمر؛ شمارندهٔ لینک تازه‌تر است
	if mtr := dcMeterOf(x); mtr != nil {
		rd = max(rd, mtr.lastRd.Load())
	}
	return time.Duration(nowc - rd), rd != 0
}

// l608FreshLocked: b، یا زیراتصال تازه‌خوانده‌ای به جایش اگر b ساکت است.
func (m *mConn) l608FreshLocked(s, b *msub, nowc int64) *msub {
	if !l608FreshTo.Load() && !l612On.Load() || b == nil {
		return b
	}
	if d, ok := l608Idle(b, nowc); !ok || d < l608Stale {
		return b
	}
	var to *msub
	for _, x := range m.subs {
		if x == b || !b270TargetOK(x, s) || x.bulk.Load() {
			continue
		}
		if d, ok := l608Idle(x, nowc); ok && d < l608Stale && (to == nil || x.qBytes < to.qBytes) {
			to = x
		}
	}
	if to == nil {
		l608FStat.noAlt.Add(1)
		return b
	}
	l608FStat.moved.Add(1)
	return to
}
