package engine

import (
	"fmt"
	"log"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

// p31: دو راه بستهٔ نجات در قطع یک‌سویه (مرحلهٔ ۹: ایست دانلود تند، در rc15p29 هم هست). بی تغییر سیم.
//
// HS2_P31_LIVECAP (ایران): b449 با بیش از ۳ زیراتصال هرگز زیراتصال نجات باز نمی‌کرد. در قطع خارج->ایران بستن‌های خارج به
// ایران نمی‌رسد، پس زیراتصال‌های مرده در این شمار می‌مانند و دانلودی با ۴ تا ۶ زیراتصال مرده تا مهلت کاربر می‌ایستد. اکنون
// زیراتصال روی لینک تاریک در آن سقف شمرده نمی‌شود: اگر هیچ لینکی زنده نیست (همان سند b449)، یکی باز می‌شود. مرزها: p31MaxLive زیراتصال
// برای هر اتصال، p31MaxOpens در هر سکوت با فاصلهٔ p31OpenGap، و سقف همگانی l478OpenOK (و هیچ در تخلیهٔ ZDU).
//
// HS2_P31_ACKDEAD (هر دو سو): نویسندهٔ نواری که همهٔ زیراتصال‌های مجازش پر است تنها منتظر می‌ماند. b449 مسلح نمی‌شد (تنها
// راه تک‌نسخه‌ای آن را مسلح می‌کند) و قاعدهٔ ack-stall سند می‌خواهد که همتا از زیراتصال دیگری تازه‌تر خوانده باشد؛ زیراتصال زنده بیکار بود، پس
// سندی نبود. لینک هم گاه هیچ RTO ندارد: در هسته هر ارسال تازه زمان‌سنج TLP را از نو می‌نشاند، پس با پنجرهٔ ازدحام
// بزرگ و نوشتن‌هایی نزدیک‌تر از 2*srtt (لینک مشترک) backoff تا ده‌ها ثانیه صفر می‌ماند (آزمایش lab3، هستهٔ 6.8: ۸٫۳ ثانیه؛ با نوشتن
// هر ۴۰۰ms در ۰٫۷ ثانیه RTO). اکنون سند، نشان l664At است (بستهٔ بی تأیید و bytes_acked بی پیشرفت، l676 و TXMARK) با سن دست‌کم
// max(p31DeadMin, 4*srtt): زیراتصال مانند b449 پایان می‌یابد و بایت‌های نگه‌داشته‌اش به زیراتصالی می‌روند که لینکش هم می‌خواند و هم تأیید می‌گیرد.
// تنها هنگام انتظار نویسنده نگاه می‌شود، پس کاربر سبک (صف خالی) و تماس هرگز به آن نمی‌رسند.
var p31LiveCap, p31AckDead atomic.Bool

func init() {
	p31LiveCap.Store(envBoolDefault("HS2_P31_LIVECAP", true))
	p31AckDead.Store(envBoolDefault("HS2_P31_ACKDEAD", true))
}

const (
	p31MaxLive  = 10 // زیراتصال‌های یک اتصال، مرده و زنده، پس از باز کردن
	p31MaxOpens = 4
	p31OpenGap  = time.Second

	p31DeadMin = 1500 * time.Millisecond
	p31DeadRTT = 4
	p31Poll    = 250 * time.Millisecond
	p31TgtAge  = time.Second // هدف در این مدت خوانده و تأیید گرفته
	p31PerSec  = 200         // پایان زیراتصال در ثانیه، همهٔ پروسه
)

// p31State (در mConn، زیر m.mu).
type p31State struct {
	p31N      int       // باز کردن‌های این سکوت
	p31OpenAt time.Time // واپسین آن‌ها
	p31Arm    bool      // نویسنده‌ای منتظر است
	p31NoTgt  bool      // نبود هدف در این انتظار شمرده شد
	p31Tgt    *msub     // هدف بازفرست بعدی
}

var p31Stat struct {
	opens, second, capped           atomic.Uint64 // LIVECAP
	arms, moves, noRTO, noTgt, rate atomic.Uint64 // ACKDEAD؛ noRTO: لینک در آن دم backoff نداشت
}

func p31LogPart() string {
	s := &p31Stat
	return fmt.Sprintf(" · p31 livecap %v opens %d second %d capped %d · p31 ackdead %v arms %d moves %d noRTO %d notgt %d rate %d",
		p31LiveCap.Load(), s.opens.Load(), s.second.Load(), s.capped.Load(),
		p31AckDead.Load(), s.arms.Load(), s.moves.Load(), s.noRTO.Load(), s.noTgt.Load(), s.rate.Load())
}

// ---- LIVECAP

// p31ManyLocked (b449DarkOpenInnerLocked، بیش از ۳ زیراتصال): سقف کهنه این اتصال را نمی‌بندد. تاریک بودن همه را خود b449 می‌سنجد.
func (m *mConn) p31ManyLocked(live []*msub, now time.Time) bool {
	return p31LiveCap.Load() && m.callLikeAt.IsZero() && !m.dcIsCallLocked(now) && len(live) > 3
}

// p31OpenOKLocked (همه تاریک): سقف اتصال و فاصله؛ again: در این سکوت یکی باز شده است.
func (m *mConn) p31OpenOKLocked(live []*msub, now time.Time, again bool) bool {
	if len(live) >= p31MaxLive || again && m.p31N >= p31MaxOpens {
		p31Stat.capped.Add(1)
		return false
	}
	return m.p31OpenAt.IsZero() || now.Sub(m.p31OpenAt) >= p31OpenGap
}

func (m *mConn) p31OpenedLocked(now time.Time, again bool) {
	m.p31N++
	m.p31OpenAt = now
	p31Stat.opens.Add(1)
	if again {
		p31Stat.second.Add(1)
	}
}

// ---- ACKDEAD

// p31ArmLocked: نویسنده روی صف پر منتظر می‌ماند.
func (m *mConn) p31ArmLocked() {
	if m.p31Arm || !m.lite || !p31AckDead.Load() {
		return
	}
	m.p31Arm, m.p31NoTgt = true, false
	p31Stat.arms.Add(1)
	m.kickMgr()
}

// آزمون‌ها سن مرگ لینک و درستی هدف را جایگزین می‌کنند.
var (
	p31DeadHook atomic.Pointer[func(*msub) time.Duration]
	p31TgtHook  atomic.Pointer[func(*msub) bool]
)

// p31DeadFor: ارسال لینک s از این پیش بی هیچ تأییدی است (صفر: مرده شمرده نمی‌شود).
func p31DeadFor(s *msub, nowc int64) time.Duration {
	if h := p31DeadHook.Load(); h != nil {
		return (*h)(s)
	}
	mtr := dcMeterOf(s)
	if mtr == nil {
		return 0
	}
	rtt := max(s.subSrtt, time.Duration(mtr.rttMicros.Load())*time.Microsecond)
	return p31Age(mtr.l664At.Load(), nowc, rtt)
}

func p31Age(at, nowc int64, rtt time.Duration) time.Duration {
	if d := time.Duration(nowc - at); at != 0 && d >= max(p31DeadMin, p31DeadRTT*rtt) {
		return d
	}
	return 0
}

// p31TargetOK: لینک x در p31TgtAge خوانده است، نشان ندارد و دادهٔ بی تأیید مانده‌ای ندارد.
func p31TargetOK(x, s *msub, nowc int64) bool {
	if x == s || x.dead || x.retired || x.closeHS || x.closeAfter || x.gated || x.rrAband || x.b449Kill || x.ks.stalled ||
		x.bulk.Load() || x.dc.isDark || x.dc.txDark {
		return false
	}
	if h := p31TgtHook.Load(); h != nil {
		return (*h)(x)
	}
	mtr := dcMeterOf(x)
	if mtr == nil || mtr == dcMeterOf(s) || mtr.l664At.Load() != 0 || time.Duration(nowc-mtr.lastRd.Load()) >= p31TgtAge {
		return false
	}
	at := mtr.l676At.Load() // خارج: واپسین پیشرفت تأیید، یا دمی که چیزی در راه نبود
	return at == 0 || time.Duration(nowc-at) < p31TgtAge
}

// p31TickLocked (از tick، زیر m.mu): کی دوباره نگاه کن (صفر: خلع سلاح)، زیراتصالی که پایان می‌یابد و جانشینش.
func (m *mConn) p31TickLocked(now time.Time) (time.Duration, *msub, *msub) {
	if !m.p31Arm {
		return 0, nil, nil
	}
	busy := false
	for _, s := range m.subs {
		busy = busy || !s.dead && !s.retired && s.queueLocked() > 0
	}
	if !busy || !p31AckDead.Load() || !m.lite || m.mode != planeLight || m.ended || m.closing || m.handshaking || m.rawR.Load() || m.rawW.Load() {
		m.p31Arm = false
		return 0, nil, nil
	}
	if m.stN == 0 && (m.callKeepLocked() || !m.subKeepLocked()) || !stripeResend.Load() {
		return p31Poll, nil, nil // تماس راه خودش را دارد؛ بی تکهٔ نگه‌داشته پایان زیراتصال گم کردن بایت است
	}
	nowc := ctrlNow()
	var x *msub
	var age time.Duration
	for _, s := range m.subs {
		if s.dead || s.retired || s.closeHS || s.closeAfter || s.gated || s.b449Kill || s.ks.stalled || s.bulk.Load() ||
			m.stN == 0 && !s.subGapT.IsZero() || s.queueLocked() == 0 && !l596InFlight(s) {
			continue
		}
		if d := p31DeadFor(s, nowc); d > age {
			x, age = s, d
		}
	}
	if x == nil {
		return p31Poll, nil, nil
	}
	var alt *msub
	if m.stN == 0 {
		if b := m.subResendTargetLocked(x); b != nil && p31TargetOK(b, x, nowc) { // بازفرست خودش همین را برمی‌گزیند
			alt = b
		}
	} else {
		for _, b := range m.subs {
			if p31TargetOK(b, x, nowc) && (alt == nil || b.qBytes < alt.qBytes) {
				alt = b
			}
		}
	}
	if alt == nil {
		if !m.p31NoTgt {
			m.p31NoTgt = true
			p31Stat.noTgt.Add(1)
			m.tr.ev("p31: sub %d link unacked %v, no live sub", x.idx, age.Round(time.Millisecond))
		}
		return p31Poll, nil, nil // ایران باز می‌کند (b449 و LIVECAP)
	}
	if !p31Allow(now) {
		p31Stat.rate.Add(1)
		return p31Poll, nil, nil
	}
	x.b449Kill = true
	m.p31NoTgt = false
	if m.stN > 0 {
		m.p31Tgt = alt
	}
	if m.primary.Load() == x {
		m.prefPrimary = alt
	}
	p31Stat.moves.Add(1)
	if la, ok := subLinkAck(x); ok && !la.rtoLoss {
		p31Stat.noRTO.Add(1)
	}
	m.tr.ev("p31: sub %d link unacked %v with %d queued: ended, sub %d takes over", x.idx, age.Round(time.Millisecond), x.queueLocked(), alt.idx)
	return p31Poll, x, alt
}

// p31TgtLocked (resendTargetLocked): هدف برگزیدهٔ p31، یک بار.
func (m *mConn) p31TgtLocked() *msub {
	b := m.p31Tgt
	m.p31Tgt = nil
	if b == nil || !b.ksLive() || b.gated || b.b449Kill || !slices.Contains(m.subs, b) {
		return nil
	}
	return b
}

var p31Rate struct {
	mu  sync.Mutex
	sec int64
	n   int
}

func p31Allow(now time.Time) bool {
	p31Rate.mu.Lock()
	defer p31Rate.mu.Unlock()
	if s := now.Unix(); s != p31Rate.sec {
		p31Rate.sec, p31Rate.n = s, 0
	}
	p31Rate.n++
	return p31Rate.n <= p31PerSec
}

// p31LogLoop: هر ۱۰ ثانیه یک سطر، اگر شمارنده‌ای جز مسلح شدن تکان خورده باشد.
func init() {
	if p31LiveCap.Load() || p31AckDead.Load() {
		go func() {
			last := uint64(0)
			for range time.Tick(10 * time.Second) {
				s := &p31Stat
				if n := s.opens.Load() + s.capped.Load() + s.moves.Load() + s.noTgt.Load() + s.rate.Load(); n != last {
					last = n
					log.Printf("p31 keys:%s", p31LogPart())
				}
			}
		}()
	}
}
