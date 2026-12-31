package engine

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_P32_ACKPROOF (هر دو سو، بی تغییر سیم، ‎=0 خاموش): «لینک پس از نوشتن خوانده» سند رسیدن نیست، تأیید TCP هست.
//
// lab3 مرحلهٔ ۲۹: در قطع تنها ایران به خارج، 71 اتصال تا ۱۰ ثانیه گیر کردند، هرچند 67 تا زیراتصال تازه روی مسیر زنده
// گرفتند. درخواست روی دو لینک مرده رفته بود و خارج هرگز آن را ندید، ولی خارج همچنان روی همان لینک‌ها می‌فرستاد و
// ایران می‌خواند. l613Proof خواندن را سند تأیید می‌گرفت، پس جارو درخواست را هرس می‌کرد و زیراتصال تازه دنباله‌ای
// برای فرستادن نداشت.
//
// اکنون تا هسته بایت بی‌پاسخ دارد، سن تکه تا واپسین لحظه‌ای شمرده می‌شود که bytes_acked لینک پیش رفته (یا چیزی بی‌پاسخ
// نمانده). پیشرفتی که میان دو نگاه دیده شود به نگاه نخست نسبت داده می‌شود: تأیید پیش از آن نرسیده است. خواندن
// TCP_INFO تازه‌ای در کار نیست؛ نگه‌داشته‌ها همان سقف subKeepConnMax را دارند.
var p32AckProof atomic.Bool

func init() { p32AckProof.Store(envBoolDefault("HS2_P32_ACKPROOF", true)) }

// p32AckHeldN: تکه‌هایی که خواندن هرس می‌کرد و نبود تأیید نگه داشت (هر نگاه).
var p32AckHeldN atomic.Uint64

func p32AckLogPart() string {
	return fmt.Sprintf(" · p32 ackproof %v held %d", p32AckProof.Load(), p32AckHeldN.Load()) + p32TxLogPart()
}

// p32AckMark: پیشرفت تأیید یک لینک، مشترک میان همهٔ زیراتصال‌هایش.
type p32AckMark struct {
	mu       sync.Mutex
	acked    uint64
	look, at int64 // واپسین نگاه؛ لحظه‌ای که تأیید پس از آن رسیده

	prog    int64  // واپسین نگاهی که پیشرفت دید (زیر mu)
	progAck uint64 // bytes_acked آن

	dead, deadLook atomic.Int64 // HS2_P32_TXDEAD: ارسال از این لحظه بی تأیید است (0: نه)؛ نگاهی که گفت
}

// note: نگاهی در now؛ گذشته از واپسین سند.
func (k *p32AckMark) note(la linkAck, now int64) time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case la.unacked == 0 || k.look == 0: // نگاه نخست سابقه ندارد: همان قاعدهٔ خواندن
		k.at = now
	case la.acked != k.acked:
		k.at = max(k.at, k.look)
	}
	k.acked, k.look = la.acked, max(k.look, now)
	k.deadLocked(la, now) // HS2_P32_TXDEAD (mconn_p32_txdead.go)
	return time.Duration(max(0, now-k.at))
}

func p32AckNote(x *msub, la linkAck) time.Duration {
	if !p32AckProof.Load() || l613RdHook.Load() != nil {
		return 0
	}
	mtr := dcMeterOf(x)
	if mtr == nil {
		return 0
	}
	return mtr.p32Ack.note(la, ctrlNow())
}

// p32AckHeld (l613Proof): d گذشته از واپسین خواندن، ackD از واپسین تأیید؛ کهنه‌تر سند است.
func p32AckHeld(x *msub, now time.Time, d, ackD, lim time.Duration) time.Duration {
	if ackD <= d {
		return d
	}
	for _, r := range x.sent {
		if now.Add(-d).Sub(r.t) <= lim {
			break
		}
		if now.Add(-ackD).Sub(r.t) <= lim {
			p32AckHeldN.Add(1)
		}
	}
	return ackD
}
