package engine

import (
	"fmt"
	"sync/atomic"
)

// l677 HS2_L677_BADREC (تنها ایران، بی تغییر سیم، پیش‌فرض روشن، =0 خاموش): پاسخ درست RREC دیگر «bad record» نیست.
//
// وقتی پیوستن نخستِ نجات records خاموش می‌شود، rrRetryLocked فاز را صفر می‌کند و کوشش دوم را می‌گشاید؛ تا آن باز شود
// rrSub هنوز همان پیوستن نخست است. اگر پاسخش در همین فاصله (یا پس از ناکامی آن گشایش) برسد، onRRescueAns نه فاز ۱
// می‌دید و نه پیوستن جایگزین‌شده (rs169)، و اتصال را با خطای پروتکل می‌شکست (l670، l675: ۴۵ اتصال در دو ثانیه).
//
// اکنون پاسخی که به هیچ شاخهٔ دیگری نمی‌خورد این‌جا داوری می‌شود:
//   - زیراتصالی که RREC نفرستاده، بازه‌ای ناممکن، یا پاسخ دومِ ناهمسان: مانند پیش «bad record»؛
//   - تکرار همان پاسخ، یا پاسخی که کارش را نجات دیگری انجام داده: کنار گذاشته می‌شود؛
//   - پاسخ پیوستن نخست پیش از جایگزینی: [rk, Bi) همان دم روی همان زیراتصال می‌رود. کوشش دومِ در راه ادامه می‌یابد
//     (لینک نخست مشکوک است و RREC آن تکرارپذیر است)؛ اگر کوشش دوم ناکام شده یا بشود، همین زیراتصال اتصال را نگه می‌دارد.
//
// بایت دوباره‌فرستاده با آفست می‌رود و گیرنده آنچه دارد را دور می‌اندازد.
var l677On atomic.Bool

func init() { l677On.Store(envBoolDefault("HS2_L677_BADREC", true)) }

var l677Stat struct {
	taken   atomic.Uint64 // پاسخ پیش از باز شدن کوشش دوم: بایت‌ها فرستاده شد
	settled atomic.Uint64 // اتصال روی همان پیوستن نخست ماند (کوشش دوم ناکام)
	ignored atomic.Uint64 // تکراری یا بی‌کار: کنار گذاشته شد
	short   atomic.Uint64 // پاسخ درست، ولی حلقه [rk, Bi) را ندارد
	bad     atomic.Uint64 // رکورد واقعا نادرست (کلید خاموش: هر پاسخی که شناخته نشد)
}

func l677LogPart() string {
	s := &l677Stat
	return fmt.Sprintf(" · l677 badrec %v taken %d settled %d ignored %d short %d bad %d", l677On.Load(), s.taken.Load(), s.settled.Load(), s.ignored.Load(), s.short.Load(), s.bad.Load())
}

// l677Sub (زیر m.mu): RREC فرستاده‌شده روی یک زیراتصال ایران و نخستین پاسخش.
type l677Sub struct {
	asked, ans, nak, short bool
	ri, bk, rk             uint64
}

// note: نخستین پاسخ را نگه می‌دارد؛ again: پیش از این پاسخی رسیده بود، same: و همین بود.
func (a *l677Sub) note(nak bool, bk, rk uint64) (again, same bool) {
	if a.ans {
		return true, a.nak == nak && a.bk == bk && a.rk == rk
	}
	a.ans, a.nak, a.bk, a.rk = true, nak, bk, rk
	return false, false
}

// l677AnsLocked (ایران، زیر mu، آن را باز می‌کند): پاسخ RREC روی s که هیچ شاخهٔ onRRescueAns آن را نشناخت.
// false: رکورد نادرست.
func (m *mConn) l677AnsLocked(s *msub, again, same bool) bool {
	a := &s.l677
	if !a.asked || again && !same || a.rk > m.sendOff || a.bk < a.ri {
		m.mu.Unlock()
		l677Stat.bad.Add(1)
		return false
	}
	if again || m.ended || m.rrPhase != 0 || s != m.rrSub || !m.rrRetried || s.dead {
		m.mu.Unlock()
		l677Stat.ignored.Add(1)
		rtrace("%x iran RREC answer nak=%v (%d,%d) with nothing waiting: ignored", m.id, a.nak, a.bk, a.rk)
		return true
	}
	// rrBi هنوز از آنِ s است و rrRetryLocked عکسِ [rrSnapP0, rrBi) را نگه داشته؛ نوشته‌های پس از Bi روی خود s رفته‌اند
	var data []byte
	if a.rk < m.rrBi {
		if m.rrSnapP == nil || a.rk < m.rrSnapP0 {
			a.short = true
			l677Stat.short.Add(1)
			lost := !m.l677Open // کوشش دومِ در راه خودش از خارج می‌پرسد
			m.mu.Unlock()
			rtrace("%x iran RREC answer nak=%v (%d,%d) before the retry: not covered, lost=%v", m.id, a.nak, a.bk, a.rk, lost)
			if lost {
				rrStat.noCover.Add(1)
				m.end(errMConnLost, true)
			}
			return true
		}
		data = m.rrSnapP[a.rk-m.rrSnapP0:]
		pushResendLocked(s, a.rk, data)
		rrStat.resent.Add(uint64(len(data)))
	}
	if m.wclosed {
		c := getChunk(mRecFin)
		c.setOff(m.sendOff)
		s.push(c)
		rrStat.fin.Add(1)
	}
	open := m.l677Open
	var old []*msub
	if !open {
		old = m.l677SettleLocked(s)
	}
	m.tr.ev("rescue-rec: answer nak=%v (%d,%d) on sub %d before the retry, resent %d, opening=%v", a.nak, a.bk, a.rk, s.idx, len(data), open)
	n := len(data)
	m.mu.Unlock()
	l677Stat.taken.Add(1)
	rtrace("%x iran RREC answer nak=%v (%d,%d) before the retry: resent %d opening=%v", m.id, a.nak, a.bk, a.rk, n, open)
	for _, x := range old {
		go x.close()
	}
	return true
}

// l677SettleLocked: کوشش دومی در راه نیست و s پاسخش را گرفته: نجات تمام است، s اتصال را می‌برد.
func (m *mConn) l677SettleLocked(s *msub) (old []*msub) {
	s.rrAband = false
	m.rrPhase = 2
	m.rrSnapP = nil
	if !s.l677.nak {
		old, m.rrOld = m.rrOld, nil
	}
	l677Stat.settled.Add(1)
	return old
}

// l677RetryFailedLocked (rrStart، زیر mu): کوشش دوم باز نشد. پیوستن نخستِ هنوز زنده دوباره از آنِ اتصال است
// (مانند keep در rescueRetry): پاسخش یا رسیده یا هنوز شنیده می‌شود، و مرگش دیگر بی‌صدا نیست.
func (m *mConn) l677RetryFailedLocked() (old []*msub, lost bool) {
	open := m.l677Open
	m.l677Open = false
	s := m.rrSub
	if !open || !l677On.Load() || m.ended || m.rrPhase != 0 || s == nil || s.dead || s.retired {
		return nil, false
	}
	if s.l677.short {
		return nil, true
	}
	if s.l677.ans {
		return m.l677SettleLocked(s), false
	}
	s.rrAband = false
	return nil, false
}
