package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L613_KEEPACK (بی تغییر سیم، هر دو سو): تکهٔ نگهداشته تنها با سند «رسیده» شمرده می‌شود.
//
// lab3، هفت نشانی از هشت قطع (l612 و l613 اجرای D2): زیراتصال سوم می‌پیوندد، l599
// اتصال را در فهرست می‌گذارد و l477 اصلی را جابه‌جا می‌کند، ولی دنباله تهی است.
// جاروی یک‌ثانیه‌ای تکه‌ای را که از 3*srtt کهنه‌تر است رسیده می‌شمرد، اگر RTO نخورده
// باشد. پاسخی که ۰٫۳۸ ثانیه پس از قطع نوشته شد این‌گونه در ۲٫۳۴ هرس شد: لینک
// واپسین بار در ۰٫۵۵ خوانده بود و srtt بالا رفته، پس RTO هنوز نخورده بود. KEEPPROOF
// (l491) تنها سکوت بلندتر از سن را می‌گیرد؛ این سکوت (۱٫۷۹) کمی کوتاه‌تر بود (۱٫۸۴).
//
// اکنون تا هسته بایت بی‌پاسخ دارد، سن تکه تا واپسین خواندن لینک شمرده می‌شود نه تا
// اکنون: اگر لینک l613Min و سن نگهداری پس از نوشتن تکه هم خوانده باشد، ACK آن رسیده است.
// لینک سالم هر چند میلی‌ثانیه می‌خواند، پس هرس آن فرقی نمی‌کند.
var l613KeepAck atomic.Bool

func init() { l613KeepAck.Store(envBoolDefault("HS2_L613_KEEPACK", true)) }

// l613Min: srtt پس از جهش تأخیر دیر بالا می‌رود؛ کف زمان سند.
const l613Min = 500 * time.Millisecond

var l613Stat struct {
	held  atomic.Uint64 // تکه‌هایی که قاعدهٔ کهنه هرس می‌کرد (هر نگاه)
	bytes atomic.Uint64
}

func l613LogPart() string {
	return fmt.Sprintf(" · l613 keepack %v held %d (%d B) wrpend %v third %v watched %d", l613KeepAck.Load(), l613Stat.held.Load(), l613Stat.bytes.Load(), l613WrPend.Load(), l613Third.Load(), l613Watched.Load()) + p31PairLogPart() + p32AckLogPart() + l613HcLogPart() + l620LogPart()
}

// l613RdHook: آزمون‌ها به جای سنجهٔ لینک (گذشته از واپسین خواندن).
var l613RdHook atomic.Pointer[func(*msub) (time.Duration, bool)]

func l613RdAge(x *msub) (time.Duration, bool) {
	if h := l613RdHook.Load(); h != nil {
		return (*h)(x)
	}
	mtr := dcMeterOf(x)
	if mtr == nil {
		return 0, false
	}
	rd := mtr.lastRd.Load()
	return l676ProofAge(x, mtr, max(0, time.Duration(ctrlNow()-rd))), rd != 0
}

// l613Proof (جاروی TCP، زیر m.mu): زمانی که سن تکه‌های x تا آن شمرده می‌شود، و سن لازم.
func l613Proof(x *msub, la linkAck, now time.Time, age time.Duration) (time.Time, time.Duration) {
	ackD := p32AckNote(x, la) // HS2_P32_ACKPROOF
	if !l613KeepAck.Load() || la.unacked == 0 {
		return now, age
	}
	d, ok := l613RdAge(x)
	if !ok {
		return now, age
	}
	d = p32AckHeld(x, now, d, ackD, max(age, l613Min))
	at, lim := now.Add(-d), max(age, l613Min)
	for _, r := range x.sent {
		if now.Sub(r.t) <= age {
			break
		}
		if at.Sub(r.t) <= lim {
			l613Stat.held.Add(1)
			l613Stat.bytes.Add(uint64(r.c.n))
		}
	}
	return at, lim
}
