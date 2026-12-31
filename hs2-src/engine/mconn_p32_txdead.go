package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// دو رخنهٔ مانده در قطع تنها ایران به خارج (lab3 مرحلهٔ ۳۰: 51 گیر ده‌ثانیه‌ای)؛ هر دو سو، بی تغییر سیم.
//
// در این قطع لینک مرده همچنان خوانده می‌شود (خارج تا پر شدن پنجره می‌فرستد و سپس بازمی‌فرستد)، پس هر نگهبانی که
// سکوت را از خواندن می‌سنجد لینک را زنده می‌بیند. HS2_L664_TXMARK همین را در سطح مسیر می‌گوید، ولی نه همیشه.
//
//   - HS2_P32_TXDEAD (پیش‌فرض خاموش از rc15p32r4، مرحلهٔ ۴۵؛ =1 روشن): لینکی که هسته‌اش بایت بی‌پاسخ دارد و bytes_acked آن p32DeadMin (و 3*srtt) پیش نرفته در
//     p32Marks تاریک است، از واپسین تأیید. تنها برای اتصال سبک: مرحلهٔ ۳۵ دید که همین در linkMeter.marks به گزینش لینک، گرم‌داری،
//     RESCUE و دانلود سنگین هم می‌رسید. سند دو نگاه بی پیشرفت است: پیشرفتی که میان دو نگاه یک‌ثانیه‌ای دیده شود لینک سالم است
//     (پیش از این k.at آن را به نگاه پیشین نسبت می‌داد و لینک سالم ~200 بار در هر فرایند تاریک شد). همچنین stick (l480) تا آن هنگام نمی‌شکند: پیش از این ۳ ثانیه پس از زیراتصال
//     نجات می‌شکست و پیام بعدی روی دو لینک مرده می‌رفت (17 گیر).
//   - HS2_P32_JOINWATCH (‎=0 خاموش): زیراتصالی که کنار یک زیراتصال با بایت در راه می‌پیوندد اتصال را در فهرست l596
//     می‌گذارد، هرچند لینک کهنه تازه خوانده باشد. ارتقای عادی به دو زیراتصال در لحظهٔ قطع پیام یگانه را روی لینک
//     مرده جا می‌گذاشت و کسی نگاه نمی‌کرد (حدود 30 گیر). سقف همان l603Cap است و تا بایت در راه هست
//     p32JoinCalm به جای l596Calm پاییده می‌شود.
var p32TxDeadOn, p32JoinWatch atomic.Bool

func init() {
	p32TxDeadOn.Store(envBoolDefault("HS2_P32_TXDEAD", false))
	p32JoinWatch.Store(envBoolDefault("HS2_P32_JOINWATCH", true))
}

const (
	p32DeadMin   = time.Second
	p32JoinCalm  = 3 * time.Second         // سه جارو: حکم txdead تا این هنگام پس از قطع می‌رسد
	p32DeadFresh = 2500 * time.Millisecond // جارو هر ثانیه نگاه می‌کند؛ حکم کهنه‌تر از این سند نیست
)

var p32TxStat struct {
	dead  atomic.Uint64 // آغاز حکم
	stick atomic.Uint64 // نگاه‌هایی که stick به این حکم ماند
	join  atomic.Uint64 // پیوستن‌هایی که تنها برای بایت در راه پاییده شدند
}

func p32TxLogPart() string {
	t := &p32TxStat
	return fmt.Sprintf(" txdead %v %d stick %d joinwatch %v %d", p32TxDeadOn.Load(), t.dead.Load(), t.stick.Load(), p32JoinWatch.Load(), t.join.Load())
}

// deadLocked (زیر k.mu، پس از نگاه): حکم تازه.
func (k *p32AckMark) deadLocked(la linkAck, now int64) {
	var d int64
	if la.unacked == 0 || k.prog == 0 || la.acked != k.progAck {
		k.prog, k.progAck = now, la.acked
	} else if time.Duration(now-k.prog) >= max(p32DeadMin, 3*la.srtt) {
		d = max(k.at, 1)
	}
	k.deadLook.Store(now)
	if k.dead.Swap(d) == 0 && d != 0 {
		p32TxStat.dead.Add(1)
	}
}

// p32Heavy: اتصال سنگین یا نواری؛ حکم به آن نمی‌رسد (زیر m.mu).
func (s *msub) p32Heavy() bool { return s.m == nil || s.m.heavy || s.m.wantBulk || s.m.stN > 0 }

// p32TxDead (زیر m.mu): حکم لینک برای زیراتصال یک اتصال سبک.
func (s *msub) p32TxDead(mtr *linkMeter) int64 {
	if s.p32Heavy() {
		return 0
	}
	return mtr.p32TxDead()
}

// p32Marks (زیر m.mu): marks لینک s؛ خواندن پس از واپسین تأیید پاسخ نوشته‌های ما نیست (مانند l664).
func (s *msub) p32Marks(mtr *linkMeter) (rd, wr, ps int64) {
	rd, wr, ps = mtr.marks()
	if a := s.p32TxDead(mtr); a != 0 && a < rd {
		if wr > a {
			ps = a + 1
		}
		rd = a
	}
	return
}

// p32TxDead: ارسال لینک از این لحظه بی تأیید است؛ 0: نه، یا سند تازه‌ای نیست.
func (m *linkMeter) p32TxDead() int64 {
	d := m.p32Ack.dead.Load()
	if d == 0 || !p32TxDeadOn.Load() || time.Duration(ctrlNow()-m.p32Ack.deadLook.Load()) > p32DeadFresh {
		return 0
	}
	return d
}

// p32StickHold (l480SkipSubLocked): لینک کهنه خوانده می‌شود ولی ارسالش مرده است.
func p32StickHold(s *msub, mtr *linkMeter) bool {
	if s.p32TxDead(mtr) == 0 && (!p32TxDeadOn.Load() || s.p32Heavy() || mtr.l664At.Load() == 0) {
		return false
	}
	p32TxStat.stick.Add(1)
	return true
}

// p32JoinWatchLocked (l599JoinLocked): s بایت در راه دارد.
func p32JoinWatchLocked(s *msub) bool {
	if !p32JoinWatch.Load() || !l596InFlight(s) {
		return false
	}
	p32TxStat.join.Add(1)
	return true
}
