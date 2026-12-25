package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L637_HCWAKE (تنها ایران، بی تغییر سیم، پیش‌فرض خاموش): درخواست نیمه‌بستهٔ بی‌پاسخ پس از
// زیراتصال نجات خواب نمی‌ماند.
//
// ردپای قطع (lab2، بازوی KEEPREC)، دو حالت با یک ریشه: مدیر اتصال نیمه‌بسته هیچ نوبت زمان‌داری ندارد
// (نوبت mLitePoll تنها پیش از نیمه‌بستن است)، پس تا مرگ لینک‌ها، حدود ۲۰ ثانیه، کسی نگاه نمی‌کند.
//   - زیراتصال زودهنگام l502 حدود ۰٫۴ ثانیه پس از قطع باز شد و خود روی لینکی نشست که همان دم مرد.
//     نگاه b449 درست پس از پیوستن آن صفر برگرداند (سکوت هنوز کمتر از l478SilMin/2 بود).
//   - درخواست بزرگ‌تر از بافر hedge ‏(۴ کیلوبایت) تنها روی زیراتصال نخست رفت. hedge یک میلی‌ثانیه بعد
//     روی لینک زنده پیوست؛ لینک نخست هنوز تازه بود، پس l599 اتصال را در فهرست l596 نگذاشت و
//     پس از خاموش شدن آن لینک، بایت‌ها به زیراتصال زندهٔ کناری داده نشد.
//
// اکنون تا هیچ بایتی از پاسخ نرسیده و حداکثر l637For پس از نخستین نگاه، نگاه b449 تکرار می‌شود، و
// اگر لینک زیراتصالی با بایت در راه خاموش باشد اتصال در فهرست l596 می‌رود (سقف، گزینش هدف و «هر بایت
// یک بار» همان l596 است). باز کردن همان قاعده‌ها و سقف‌های b449 و l478 را دارد (همهٔ لینک‌ها خاموش و
// منتظر، چهار زیراتصال، دو باز کردن در هر سکوت، سقف سراسری). زیراتصال تازه نقش first-or-join دارد:
// خارج اگر اتصال را می‌شناسد می‌پیوندد، و اگر پایان یافته پاسخ نگه‌داشته یا سنگ‌قبر می‌دهد؛ مقصد
// دوباره باز نمی‌شود.
//
// تفاوت با HS2_L627_HCLOOK: فرستادن دوبارهٔ درخواست به زیراتصال زندهٔ کناری؛ تنها درخواست بی هیچ بایت
// پاسخ؛ نخستین نگاه ۳۰۰ ms و نه یک ثانیه پس از پیوستن؛ شمار نگاه‌ها هم کران دارد.
var l637Wake atomic.Bool

const (
	l637For   = 8 * time.Second
	l637Fast  = 300 * time.Millisecond // l478SilMin/2: کمترین سکوتی که b449 می‌پذیرد
	l637FastN = 8                      // پس از این شمار نگاه، هر mLitePoll یک بار
)

var l637Stat struct {
	conns, looks, opens, watch, over atomic.Uint64 // اتصال، نگاه، باز شدن پس از نخستین نگاه، به فهرست l596، رسیدن به l637For
}

func init() { l637Wake.Store(envBoolDefault("HS2_L637_HCWAKE", false)) }

func l637LogPart() string {
	s := &l637Stat
	return fmt.Sprintf(" · l637 hcwake %v conns %d looks %d opens %d watch %d over %d", l637Wake.Load(),
		s.conns.Load(), s.looks.Load(), s.opens.Load(), s.watch.Load(), s.over.Load()) + l641LogPart()
}

// l637State (زیر m.mu).
type l637State struct {
	l637At time.Time // نخستین نگاه
	l637Nx time.Time // نگاه بعدی
	l637N  int       // شمار نگاه‌ها؛ منفی: مهلت تمام شد
}

// l637WakeLocked (b449DarkOpenLocked، پس از نگاه): d نوبتی است که دیگران خواسته‌اند؛ opened: همین
// نگاه زیراتصالی آغاز کرد. نوبت بعدی را برمی‌گرداند.
func (m *mConn) l637WakeLocked(live []*msub, now time.Time, d time.Duration, opened bool) time.Duration {
	if !l637Wake.Load() {
		return d
	}
	if m.l637N != 0 && opened {
		l637Stat.opens.Add(1)
		m.tr.ev("l637: half-closed, nothing received: look %d opened a sub", m.l637N)
	}
	if !m.iran || !m.lite || !m.wclosed || m.peerFin || m.mode != planeLight || m.ended || m.closing ||
		m.handshaking || len(live) == 0 || len(live) > 3 {
		return d
	}
	m.r.mu.Lock()
	recvd := m.r.next
	m.r.mu.Unlock()
	if recvd != 0 {
		return d
	}
	switch {
	case m.l637At.IsZero():
		m.l637At = now
		l637Stat.conns.Add(1)
	case now.Sub(m.l637At) >= l637For:
		if m.l637N >= 0 {
			m.l637N = -1
			l637Stat.over.Add(1)
		}
		return d
	}
	next := m.l637Nx.Sub(now)
	if next <= 0 {
		m.l637N++
		l637Stat.looks.Add(1)
		m.l637WatchLocked(live)
		if next = l637Fast; m.l637N > l637FastN {
			next = mLitePoll
		}
		m.l637Nx = now.Add(next)
	}
	if d > 0 && d < next {
		return d
	}
	return next
}

// l637WatchLocked: لینک زیراتصالی خاموش است و بایت‌هایش در راه، و زیراتصال دیگری هم هست.
func (m *mConn) l637WatchLocked(live []*msub) {
	if len(live) < 2 {
		return
	}
	nowc := ctrlNow()
	for _, s := range live {
		if s.dead || s.bulk.Load() || !l596Silent(s, nowc) || !l596InFlight(s) {
			continue
		}
		was := m.l596Reg
		if m.l596WatchLocked(0); m.l596Reg {
			m.l596Off = 0
			if !was {
				l637Stat.watch.Add(1)
			}
		}
		return
	}
}
