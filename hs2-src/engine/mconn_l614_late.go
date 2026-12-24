package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l614 (خارج؛ بی تغییر سیم). دو کلید، هر دو تنها برای دانلود سنگین:
//
// HS2_L614_LATEKEEP: حلقهٔ l611 (RECKEEP) دیرتر و یک‌باره. l611 حلقه را در نخستین
// مگابایت می‌ساخت و هر ۶۴ کیلوبایت رشد نیاز، حلقهٔ چند مگابایتی را از نو می‌ساخت و
// رونوشت می‌کرد (lab2: ۳۲۷ مگابایت زباله برای ۱۳۰ مگابایت حلقه)، همه در ثانیهٔ ۰ و ۱.
// اکنون حلقه l614Late پس از سنگین شدن (به‌اضافهٔ پخش تا همان اندازه از روی شناسه،
// تا دانلودهای هم‌زمان با هم نسازند) و یک‌جا به اندازهٔ نیاز ساخته می‌شود، و رشدش
// دست‌کم یک‌ونیم برابر است.
//
// مرز بایت‌های بی‌نسخه: rkEnd و n تنها از نخستین بایت نوشته‌شده در حلقه شمرده
// می‌شوند. درخواست بایت پیش از آن در rescueRing.get رد می‌شود (nocover: پایان
// اتصال با خطا، همان رفتار بی‌حلقه)؛ هرگز بایت دیگری به جای آن فرستاده نمی‌شود.
//
// HS2_L614_RSTWAIT: مهلت ۳ ثانیه‌ای پاسخ RRST. پرسش پشت چند مگابایت دادهٔ همان
// دانلود می‌ماند و پاسخ گاهی ۰٫۳ تا ۰٫۷ ثانیه دیر می‌رسد. تا وقتی هستهٔ سوکت همان
// زیراتصال ACK تازه می‌گیرد مهلت در گام‌های l614RstStep تا l614RstMax کشیده می‌شود.
// اتصال سبک (زیر subResendScope در هر دو جهت) و لینک بی ACK مانند پیش در rstGrace پایان می‌یابد.
var l614LateOn, l614RstOn atomic.Bool

var l614Late = time.Duration(envIntDef("HS2_L614_LATE_MS", 2000)) * time.Millisecond

const (
	l614RstStep  = 500 * time.Millisecond
	l614RstMax   = 8 * time.Second // از آغاز پرسش
	l614RstAlive = time.Second     // سن واپسین ACK تازه
)

func init() {
	l614LateOn.Store(envBoolDefault("HS2_L614_LATEKEEP", true)) // تنها با HS2_L611_RECKEEP اثر دارد
	l614RstOn.Store(envBoolDefault("HS2_L614_RSTWAIT", false))
}

var l614Stat struct{ waits, whole, split, ext, extEnd atomic.Uint64 }

func l614LogPart() string {
	s := &l614Stat
	return fmt.Sprintf(" · l614 latekeep %v waits %d whole %d split %d rstwait %v ext %d expired %d", l614LateOn.Load(),
		s.waits.Load(), s.whole.Load(), s.split.Load(), l614RstOn.Load(), s.ext.Load(), s.extEnd.Load())
}

// l614WaitLocked (زیر m.mu، l611KeepLocked): هنوز زود است.
func (m *mConn) l614WaitLocked(now int64) bool {
	if !l614LateOn.Load() || l614Late <= 0 {
		return false
	}
	if m.l614At == 0 {
		m.l614At = now + int64(l614Late) + int64(m.id%uint64(l614Late))
		l614Stat.waits.Add(1)
	}
	return now < m.l614At
}

// l614WantFor (زیر rkMu، l543KeepLocked): هدف تازهٔ حلقهٔ دیرساخته؛ همان هدف پیشین
// تا وقتی نیاز در آن جا می‌شود، وگرنه دست‌کم یک‌ونیم برابر.
func (r *rescueRing) l614WantFor(need, w int) int {
	if !r.l614 || r.kWant == 0 || w <= r.kWant {
		return w
	}
	if need <= r.kWant-r.kWant/16 {
		return r.kWant
	}
	return max(min(max(w, r.kWant+r.kWant/2), l543CapB()), r.kWant)
}

// l614Whole (rescueRing.add، حلقهٔ خالی): همهٔ حلقه با یک ساختن؛ خیر: راه پله‌ای.
func (r *rescueRing) l614Whole() {
	if !r.l614 || !r.rec || r.buf != nil || r.kWant <= rrRingCap {
		return
	}
	if !r.memTake(rrRingCap) {
		return // راه پله‌ای خودش رد شدن را می‌شمارد
	}
	if !r.l543Grow(r.kWant - rrRingCap) {
		rrStat.mem.Add(-int64(rrRingCap))
		l614Stat.split.Add(1)
		return
	}
	r.buf, r.head, r.n = rpGet(r.kWant), 0, 0
	l614Stat.whole.Add(1)
}

// l614RstMoreLocked (زیر m.mu، rstExpire): مهلت پاسخ یک گام دیگر کشیده شد.
func (m *mConn) l614RstMoreLocked(gen int) bool {
	if !l614RstOn.Load() || m.rstHold || m.rstSub == nil || m.rstSub.dead || m.sendOff <= subResendScope {
		return false
	}
	if time.Since(m.rstT0) >= l614RstMax {
		l614Stat.extEnd.Add(1)
		return false
	}
	if _, age, ok := l612AckAge(m.rstSub); !ok || age > l614RstAlive {
		return false
	}
	l614Stat.ext.Add(1)
	m.rstTimer = time.AfterFunc(l614RstStep, func() { m.rstExpire(gen) })
	return true
}
