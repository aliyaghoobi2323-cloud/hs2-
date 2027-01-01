package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l604 HS2_L604_DLKEEP (هر دو سو، هر سو جدا، بی تغییر سیم؛ پیش‌فرض خاموش تا p99 سبک هنگام قطع بدتر نشود، VERDICT l604).
//
// آزمایشگاه lab2 (rc15p20، قطع هفت نشانی از هشت): ۲۰ تا ۴۰ ثانیه پس از قطع
// شماری دانلود سنگین با reset می‌شکست. زنجیره:
//   - خارج پس از ۲۵۶ کیلوبایت (subResendScope) چیزی نگه نمی‌داشت و حلقهٔ رکورد
//     بایت‌های در راه را نداشت. زیراتصال تاریک تا ۴ مگابایت خوانده‌نشده داشت:
//     جابه‌جایی «resent 0 covered=false» بود؛ مرگ لینک (حدود ۲۲ ثانیه) یا مهلت
//     شکاف ۳۰ ثانیه‌ای ایران اتصال را می‌برید. آغاز راه‌راه هم بایت‌های پیش از خود
//     را بی نسخه می‌گذاشت.
//   - ایران، گیرندهٔ دانلود، با همهٔ زیراتصال‌ها تاریک زیراتصال تازه باز نمی‌کرد:
//     b449 تنها نوشتن ایران را می‌بیند و l511 راه‌راه و بیش از دو زیراتصال را رد
//     می‌کند. نخستین زیراتصال زنده پس از مرگ TCP می‌آمد.
//
// با کلید:
//   - خارج: دانلود بزرگ همان نگه‌داری و پایش l595 را می‌گیرد (تا خوانده شدن،
//     حداکثر l604ConnMax هر اتصال، بودجهٔ مشترک l595Max)؛ زیراتصال تاریک تکه‌هایش را
//     یک بار به زیراتصال زنده می‌دهد.
//   - ایران: دانلودی که همین تازگی بایت می‌گرفت و همهٔ لینک‌هایش تاریک‌اند پس از
//     l595OpenWait زیراتصالی روی لینک زنده باز می‌کند: حداکثر یکی در ثانیه،
//     l604Tries در هر تاریکی، l604PerSec برای کل فرایند.
var l604On atomic.Bool

func init() { l604On.Store(envBoolDefault("HS2_L604_DLKEEP", false)) }

const (
	l604ConnMax  = 8 << 20
	l604Rx       = 64 << 10         // گرفته در یک نوبت: دانلود است
	l604Recent   = 30 * time.Second // واپسین نوبت دانلود
	l604Tries    = 4
	l604MaxLive  = 10
	l604PerSec   = 200
	l604QuietFor = 150 * time.Millisecond // ارتقا از این سکوت نگه داشته می‌شود
	l604QuietMax = 3 * time.Second        // ... و پس از این دیگر نه
)

var l604Stat struct {
	opens, refused, spent, raw atomic.Uint64
	sec, secN                  atomic.Int64
}

// l604State در mConn (زیر m.mu).
type l604State struct {
	l604Next  uint64 // r.next در نوبت پیش
	l604T     time.Time
	l604Act   time.Time // واپسین نوبت دانلود
	l604Dark  time.Time // همهٔ لینک‌ها تاریک از
	l604At    time.Time // واپسین باز کردن
	l604Tried int
	l611At    int64 // monoNano: واپسین نگاه l611 (mconn_l611_reckeep.go)
	l614At    int64 // monoNano: زمان ساختن حلقهٔ l611 (mconn_l614_late.go)
}

func l604LogPart() string {
	s := &l604Stat
	return fmt.Sprintf(" · l604 dlkeep %v opens %d refused %d spent %d raw %d", l604On.Load(), s.opens.Load(), s.refused.Load(), s.spent.Load(), s.raw.Load())
}

// l604DownLocked (خارج): m دانلودی است که نگه داشته می‌شود.
func (m *mConn) l604DownLocked() bool {
	return !m.iran && (l604On.Load() || m.l79InLocked()) && l595On.Load() && m.lite && m.stN == 0 && m.mode == planeLight && m.sendOff > subResendScope && m.callLikeAt.IsZero()
}

// l604ActiveLocked (ایران؛ got: بایت‌های گرفته تا کنون): در l604Recent گذشته دست‌کم
// یک نوبت l604Rx بایت گرفته است.
func (m *mConn) l604ActiveLocked(got uint64, now time.Time) bool {
	if now.Sub(m.l604T) >= mLitePoll/2 {
		if got >= m.l604Next+l604Rx {
			m.l604Act = now
		}
		m.l604Next, m.l604T = got, now
	}
	return !m.l604Act.IsZero() && now.Sub(m.l604Act) <= l604Recent
}

// ---- دانلود raw ----
//
// lab B27: اتصال خام روی لینک تاریک UPGRADE می‌فرستاد؛ نویسندهٔ خارج روی همان لینک
// بسته بود و پاسخ نمی‌داد، و حلقهٔ ۱۲۸ کیلوبایتی‌اش بایت‌های در راه (تا ۴ مگابایت)
// را نداشت. اکنون ایران RESCUE می‌فرستد و حلقهٔ خارج به اندازهٔ بایت‌های
// خوانده‌نشده بزرگ می‌شود (بودجهٔ l543Max، حداکثر l604ConnMax).

// l604RawKeep (writeRaw با wmu؛ n بایت تازه نوشته شد و هنوز در حلقه نیست).
func (m *mConn) l604RawKeep(n int) {
	r := &m.ring
	// mconn_l109_rawkeep.go
	full := l109On.Load() && r.n+n > rescueRingCap() && r.n+n > len(r.buf)
	if m.iran || !full && !l604On.Load() && !m.splitHsLink() || !l543On.Load() { // splitHsLink: mconn_splithalf.go
		return
	}
	t := monoNano(time.Now())
	if !full && t-r.kAt < int64(l543Every) && r.kAt != 0 {
		return
	}
	r.kAt = t
	w, c, ok := darkcallMarks(m.raw1)
	if !ok {
		return
	}
	if need := int(w-c) + n; need > rescueRingCap()/2 {
		r.kWant = max(r.kWant, min((need*3/2+64<<10-1)&^(64<<10-1), l604ConnMax))
		if full {
			r.l109Grow(n)
		}
	}
}

// l604RawHold (جاروب، با wmu): حلقهٔ بزرگ تا رسیدن RESCUE دیررس می‌ماند.
func (m *mConn) l604RawHold() time.Duration {
	if m.ring.kB > 0 {
		return max(rescueKeep, l597Hold)
	}
	return rescueKeep
}

// l604RawTickLocked (rawTick ایران، پیش از ارتقا).
func (m *mConn) l604RawTickLocked(now time.Time) (rescue, wait bool) {
	if !l604On.Load() || !m.iran || m.raw1 == nil || !m.l604ActiveLocked(uint64(m.rawRecvd.Load()), now) ||
		now.Before(m.lightRetryAt) || !rescueOn.Load() || !m.rscCap || m.rscPhase != 0 || !m.rawR.Load() ||
		m.handshaking || m.stOpening {
		return false, false
	}
	nowc := ctrlNow()
	if !l597Dark(m.raw1, m.raw1.key, nowc) {
		// ارتقا روی لینکی که همین دم ساکت شده: خارج نمی‌تواند پاسخ دهد و راه RESCUE هم
		// بسته می‌شود (lab B26/44688: ارتقا ۰٫۲ ثانیه پس از واپسین بایت). تا خواندن
		// دوباره یا تاریکی صبر می‌کنیم.
		return false, l604Quiet(m.raw1, nowc)
	}
	if !l573Take(now) {
		return false, true
	}
	l604Stat.raw.Add(1)
	return true, false
}

// l604Quiet: نوشته‌ای بی‌پاسخ و l604QuietFor بی خواندن (کمتر از آستانهٔ l597Dark)؛
// با سقف: لینکی که ACK می‌دهد و داده نمی‌آورد ارتقا را برای همیشه نگه ندارد.
func l604Quiet(s *msub, nowc int64) bool {
	mtr := dcMeterOf(s)
	if mtr == nil {
		return false
	}
	rd := mtr.lastRd.Load()
	d := time.Duration(nowc - rd)
	return rd != 0 && mtr.pendSince.Load() > 0 && mtr.lastWr.Load() > rd && d >= l604QuietFor && d < l604QuietMax
}

// l604TickLocked (تیک lite ایران): زمان نگاه بعدی، ۰ یعنی همان ضرب تیک.
func (m *mConn) l604TickLocked(live []*msub, now time.Time) time.Duration {
	if !l604On.Load() || m.handshaking || m.rawR.Load() || m.peerFin || m.wantBulk || m.open == nil ||
		m.mode != planeLight || !m.callLikeAt.IsZero() {
		return 0
	}
	m.r.mu.Lock()
	next := m.r.next + uint64(m.r.oooBytes)
	m.r.mu.Unlock()
	if !m.l604ActiveLocked(next, now) || len(live) == 0 {
		return 0
	}
	nowc := ctrlNow()
	n := 0
	for _, s := range live {
		if s.dead || s.bulk.Load() {
			continue
		}
		if d, _ := l595Link(s, nowc); !d {
			m.l604Dark, m.l604Tried = time.Time{}, 0
			return 0
		}
		n++
	}
	if n == 0 {
		return 0
	}
	if m.l604Dark.IsZero() {
		m.l604Dark = now
	}
	if d := l595OpenWait - now.Sub(m.l604Dark); d > 0 {
		return d
	}
	if d := l595OpenGap - now.Sub(m.l604At); d > 0 {
		return d
	}
	if m.lightOpen2 || n >= l604MaxLive {
		return l595OpenGap
	}
	if m.l604Tried >= l604Tries {
		if m.l604Tried == l604Tries {
			m.l604Tried++
			l604Stat.spent.Add(1)
		}
		return 0
	}
	if sec := now.Unix(); l604Stat.sec.Swap(sec) != sec {
		l604Stat.secN.Store(0)
	}
	if l604Stat.secN.Add(1) > l604PerSec {
		l604Stat.refused.Add(1)
		return l595OpenGap
	}
	m.l604At = now
	m.l604Tried++
	m.lightOpen2 = true
	l604Stat.opens.Add(1)
	m.tr.ev("l604: every link of a download dark: open a further sub (try %d)", m.l604Tried)
	avoid := make([]any, 0, n+len(m.deadKeys)+1)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	go m.openLight2(l480WithLiveAlways(avoid))
	return l595OpenGap
}
