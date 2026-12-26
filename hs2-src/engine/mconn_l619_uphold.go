package engine

import (
	"errors"
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L619_UPHOLD (ایران، بی تغییر سیم): ارتقای raw روی لینکی که شاید همین حالا مرده است نمی‌رود.
//
// lab3 l613 k1b: ارتقا 0.75 تا 0.96 ثانیه پس از قطع آغاز شد، وقتی l578 و l597 لینک را هنوز
// خاموش نمی‌شمردند. مرز UPGRADE بایت‌های raw پیش از خود را در هر دو سو روی لینک مرده جا
// می‌گذارد و پس از آن RESCUE دیگر ممکن نیست؛ اتصال می‌ماند تا کاربر رها کند.
//
// اکنون پیش از باز کردن، اگر هستهٔ سوکت لینک بایت بی‌پاسخ دارد، ارتقا منتظر یک ACK تازه
// می‌ماند (روی لینک پرکار چند میلی‌ثانیه، روی لینک خلوت حداکثر یک RTT و ACK دیررس). تا
// حد انتظار نیامد، ارتقا نمی‌رود و هر l573Poll دوباره نگاه می‌شود. اگر هسته به اندازهٔ
// l619Dark (و ۳ برابر srtt) هیچ ACK نگرفته، به جای ارتقا همان دم RESCUE می‌رود (زیر سقف
// l573Take، تنها با نشانی شنیده‌شدهٔ دیگر): بایت هر دو سو از حلقه فرستاده می‌شود. انتظار تا
// آستانهٔ l597 پیام تازه را هم تا حدود ۱ ثانیه نگه می‌داشت (lab2: میانهٔ 475 به 491 و 830 به
// 1243 ms). پس از l619Max ارتقا مانند پیش می‌رود.
var l619On atomic.Bool

func init() { l619On.Store(envBoolDefault("HS2_L619_UPHOLD", true)) }

const (
	l619Fresh   = 20 * time.Millisecond // ACK تازه‌تر از این: بی انتظار
	l619Step    = 5 * time.Millisecond
	l619WaitMin = 150 * time.Millisecond
	l619WaitMax = 400 * time.Millisecond
	l619Dark    = 300 * time.Millisecond
	l619Max     = 3 * time.Second // همهٔ عقب افتادن یک اتصال
)

var errL619Held = errors.New("mconn: upgrade held, the raw link has bytes without an ack")

var l619Stat struct {
	asked, waited, waitMs, held, rescued, expired atomic.Uint64
}

func l619LogPart() string {
	s := &l619Stat
	return fmt.Sprintf(" · l619 uphold %v asked %d waited %d (%d ms) held %d rescued %d expired %d", l619On.Load(),
		s.asked.Load(), s.waited.Load(), s.waitMs.Load(), s.held.Load(), s.rescued.Load(), s.expired.Load())
}

// l619Hold (upgradeRawPlane، بی قفل، lightOpening روشن): درست یعنی ارتقا اکنون نرود.
func (m *mConn) l619Hold() bool {
	if !l619On.Load() || m.raw1 == nil {
		return false
	}
	l619Stat.asked.Add(1)
	t0, lim, dark := time.Now(), l619WaitMin, l619Dark
	if d, ok := callLateSRTT(m.raw1); ok {
		lim, dark = min(max(lim, 2*d), l619WaitMax), max(dark, 3*d)
	}
	var w, age time.Duration
	for {
		un, a, ok := l612AckAge(m.raw1)
		w, age = time.Since(t0), a
		if !ok || un == 0 || age <= max(l619Fresh, w) {
			if w > l619Step {
				l619Stat.waited.Add(1)
				l619Stat.waitMs.Add(uint64(w / time.Millisecond))
			}
			if w <= l619Step {
				return false
			}
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.wclosed || m.peerFin { // hc183: نیمه‌بسته در همین انتظار؛ مانند rawTick دیگر ارتقایی نیست
				m.lightOpening = false
				return true
			}
			return false
		}
		if w >= lim || age >= dark {
			break
		}
		time.Sleep(l619Step)
	}
	m.mu.Lock()
	rw := m.raw1.rw // l677: releaseRaw1
	m.mu.Unlock()
	alt := age >= dark && l597AltHeard(m.raw1, rw, ctrlNow()) // پیش از سهم سقف: بی نشانی زنده سهمی نمی‌رود
	m.mu.Lock()
	if m.l619At.IsZero() {
		m.l619At = t0
	}
	if time.Since(m.l619At) >= l619Max && !m.wclosed && !m.peerFin {
		l619Stat.expired.Add(1)
		m.mu.Unlock()
		return false
	}
	l619Stat.held.Add(1)
	m.lightOpening = false
	if now := time.Now(); alt && !now.Before(m.lightRetryAt) && m.rescueEligibleLocked(now) && l573Take(now) {
		l619Stat.rescued.Add(1)
		m.lightOpening = true
		m.tr.ev("l619: no ack on the raw link for %v: RESCUE, no upgrade", age.Round(time.Millisecond))
		m.mu.Unlock()
		m.l597TickRun()
		return true
	}
	m.tr.ev("l619: no ack on the raw link for %v, upgrade held", age.Round(time.Millisecond))
	if !m.ended && m.rawTimer != nil { // نیمه‌بسته: rawTick خودش پایان می‌دهد
		m.rawTimer.Reset(l573Poll)
	}
	m.mu.Unlock()
	return true
}

// l619HeldLocked (l597TickLocked، زیر m.mu): ارتقایی عقب افتاد؛ RESCUE حتی اگر بایت این
// سو پیش از واپسین خواندن لینک نوشته شده بود (بایت بی‌پاسخ شاید از آن خارج باشد).
func (m *mConn) l619HeldLocked() bool { return l619On.Load() && !m.l619At.IsZero() }
