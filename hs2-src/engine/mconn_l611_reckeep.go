package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l611 HS2_L611_RECKEEP (خارج، فرستندهٔ دانلود؛ بی تغییر سیم؛ پیش‌فرض خاموش تا A/B کامل، VERDICT l611).
//
// اتصال لایتی که هنگام باز شدن بودجهٔ ۵٪ جا داشت، با hedge و از آغاز رکوردی باز
// می‌شود و rescueEnable نمی‌گیرد (rscCap=false؛ l487 همین را برای تماس‌ها دید).
// پس اگر دانلود سنگین شود، نه حلقهٔ رکورد دارد نه HEAVYKEEP (l543)، و پس از
// subResendScope هیچ نسخه‌ای از بایت‌های در راه نمی‌ماند. lab2 l611، قطع هفت نشانی
// از هشت: از ۳۲ دانلود سنگین ۱۳ و ۱۵ شکست؛ همان بار با آغاز خام: صفر.
//
// با کلید، چنین دانلودی همین که از subResendScope گذشت و بیش از l611Need در راه
// داشت، همان حلقهٔ اتصال خام‌زاده را می‌گیرد، با همان سقف‌ها و بودجهٔ l543Max.
// اتصال سبک و تماس دست نمی‌خورند.
var l611On atomic.Bool

func init() { l611On.Store(envBoolDefault("HS2_L611_RECKEEP", false)) }

const l611Need = 64 << 10

var l611Stat struct{ kept atomic.Uint64 }

func l611LogPart() string {
	return fmt.Sprintf(" · l611 reckeep %v kept %d", l611On.Load(), l611Stat.kept.Load())
}

// l611KeepLocked (زیر m.mu، write0 پیش از rrKeepLocked).
func (m *mConn) l611KeepLocked() {
	if m.rscCap || m.iran || m.sendOff <= subResendScope || !l611On.Load() || !l543On.Load() || !rescueOn.Load() || !rescueRecOn.Load() ||
		!m.lite || m.mode != planeLight || m.stN > 0 || m.handshaking || m.wantBulk || !m.callLikeAt.IsZero() {
		return
	}
	t := monoNano(time.Now())
	if t-m.l611At < int64(l543Every) && m.l611At != 0 {
		return
	}
	m.l611At = t
	if t < m.l614At || m.l543NeedLocked() <= l611Need || m.l614WaitLocked(t) {
		return
	}
	m.rscCap = true
	m.rkMu.Lock()
	m.rk.l614 = l614LateOn.Load()
	m.rkMu.Unlock()
	l611Stat.kept.Add(1)
}
