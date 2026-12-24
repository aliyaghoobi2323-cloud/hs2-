package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L613_HCWATCH (ایران، بی تغییر سیم): نگاه l597 به raw نیمه‌بسته‌ای که پاسخش نیامده زود تمام نمی‌شود.
//
// l597Look با نخستین خواندن لینک پس از FIN، یا ۱٫۵ ثانیه پس از آن، برای همیشه تمام می‌شد؛
// بسته‌ها و ACKهایی که هنگام قطع در راه بودند تا حدود ۰٫۵ ثانیه پس از آن می‌رسند و آستانهٔ
// خاموشی 3*srtt است (lab3 l613: تا ۱٫۸ ثانیه). l608FinDark هم با یک ACK پس از FIN برای
// همیشه رد می‌کرد. پس درخواستی که در لحظهٔ قطع تمام شده بود تا مرگ لینک می‌ماند.
//
// اکنون نگاه تا l613HcUntil پس از FIN ادامه دارد و لینک وقتی تاریک است که بایت بی‌پاسخ
// دارد و max(l613HcAck, 3*rtt) است که هیچ ACK نیامده. مقصد کند پشت لینک سالم ACK
// می‌دهد و جابه‌جا نمی‌شود. RESCUE از بایت پیوستهٔ طرف ادامه می‌دهد: مقصد چیزی را دو بار
// نمی‌گیرد (سنگ‌قبر l502 و l597Join همان‌اند).
var l613HcWatch atomic.Bool

const (
	l613HcAck   = 700 * time.Millisecond
	l613HcUntil = 5 * time.Second
	l613HcPoll  = 250 * time.Millisecond // پس از l597Until
)

var l613HcStat struct {
	looks atomic.Uint64 // نگاه‌هایی که پیش از این انجام نمی‌شد
	dark  atomic.Uint64 // لینک تاریک با ACK پس از FIN
}

func init() { l613HcWatch.Store(envBoolDefault("HS2_L613_HCWATCH", false)) }

func l613HcLogPart() string {
	return fmt.Sprintf(" hcwatch %v looks %d dark %d", l613HcWatch.Load(), l613HcStat.looks.Load(), l613HcStat.dark.Load())
}

// l613HcLocked: این نگاه، نگاه FIN یک raw نیمه‌بسته است (at همان لحظهٔ FIN).
func (m *mConn) l613HcLocked(at int64) bool {
	return l613HcWatch.Load() && l608HcOK() && m.wclosed && m.l608FinAt == at && m.rawW.Load()
}

// l613HcNext: فاصله تا نگاه بعدی.
func l613HcNext(age time.Duration) time.Duration {
	if age < l597Until {
		return l597Poll
	}
	return l613HcPoll
}

// l613AckDark: ts از لینکی است که بایت بی‌پاسخ دارد و مدتی است هیچ ACK نگرفته.
func l613AckDark(unacked bool, lastAck, rtt time.Duration) bool {
	return l613HcWatch.Load() && unacked && lastAck >= max(l613HcAck, 3*rtt)
}
