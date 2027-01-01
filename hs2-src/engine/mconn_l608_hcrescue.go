package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L608_HCRESCUE (هر دو سو، پیش‌فرض روشن، بی تغییر سیم): RESCUE برای raw نیمه‌بسته. hc183 نجات را پس از
// CloseWrite کنار گذاشته بود، پس درخواستی که کاربر با shutdown تمام کرده و روی
// پیوند تاریک مانده تا برگشت پیوند بی‌پاسخ می‌ماند (l606 باز ۱). ایران پس از پاسخ
// RESCUE رکورد FIN را هم می‌فرستد؛ خارج RESCUE را پس از FIN طرف هم می‌پذیرد.
// تنها l597Look آن را آغاز می‌کند و تنها وقتی هستهٔ سیستم از لحظهٔ FIN هیچ ACK از لینک
// نشنیده: مقصدی که درخواست را گرفته پاسخ می‌دهد و می‌بندد، اتصال در خارج تمام شده و
// RESCUE آن RST می‌گیرد؛ در آزمایشگاه l573 (۴۰۰ میلی‌ثانیه پس از باز شدن) بارگذاری‌های
// سالمی را که پاسخشان در راه بود همین‌گونه می‌شکست (D1b: ۴ از ۴).
// lab3، چهار جفت تاریکی: بی‌پاسخ ۱۵ ثانیه 73:14، ولی p99 trickle در هر چهار جفت بدتر
// (میانه ×1.11)؛ در ۸ جفت تازه تکرار نشد (×0.92)، پس روشن است.
var l608HcRescue atomic.Bool

var l608HStat struct {
	hc     atomic.Uint64 // ایران: RESCUE پس از نیمه‌بستن
	fin    atomic.Uint64 // ایران: FIN پس از پاسخ RESCUE
	served atomic.Uint64 // خارج: RESCUE پس از FIN ایران
	cutFin atomic.Uint64 // FIN خام با نجات بریده شد؛ رکورد FIN جایش می‌رود
}

func init() { l608HcRescue.Store(envBoolDefault("HS2_L608_HCRESCUE", true)) }

func l608HcLogPart() string {
	s := &l608HStat
	return fmt.Sprintf(" · l608 hcrescue %v hc %d fin %d served %d cutfin %d", l608HcRescue.Load(), s.hc.Load(), s.fin.Load(), s.served.Load(), s.cutFin.Load())
}

// l608AckHook: آزمون‌ها جای TCP_INFO می‌گذارند.
var l608AckHook atomic.Pointer[func(*msub) time.Duration]

// l608HcLocked (rawCloseWrite): زمان FIN، و نگاهی به لینک پس از آن.
func (m *mConn) l608HcLocked() {
	if !m.iran || !l608HcOK() || !l597Lone.Load() {
		return
	}
	nowc, off := ctrlNow(), m.sendOff
	m.l608FinAt = nowc
	time.AfterFunc(l597First, func() { m.l597Look(nowc, off) })
}

// l608FinDark: هستهٔ سیستم از FIN این سو (fin) به بعد هیچ ACK از لینک s نشنیده است؛
// بی TCP_INFO: نادرست.
func l608FinDark(s *msub, key any, nowc, fin int64) bool {
	d := time.Duration(nowc - fin)
	if d < l597First {
		return false
	}
	if h := l608AckHook.Load(); h != nil {
		return (*h)(s) >= d || l613AckDark(true, (*h)(s), 0)
	}
	l, ok := key.(Link)
	if !ok {
		return false
	}
	ts, ok := linkTCPStatsOf(l)
	if !ok || !ts.lastAckOK || ts.heardAge() >= d {
		return ok && ts.lastAckOK
	}
	if !l613AckDark(ts.unacked > 0, ts.lastAck, time.Duration(ts.rttUs)*time.Microsecond) {
		return false
	}
	l613HcStat.dark.Add(1)
	return true
}

// l608HcOK: نیمه‌بسته بودن این سو مانع RESCUE نیست.
func l608HcOK() bool { return l608HcRescue.Load() }

// l608FinLocked (ایران، پس از بازفرست پاسخ RESCUE روی s): این سو پیش از RESCUE
// نیمه‌بسته بود و FIN آن روی جریان raw رهاشده است.
func (m *mConn) l608FinLocked(s *msub, late bool) {
	if !m.wclosed || !l608HcOK() {
		return
	}
	l608HStat.fin.Add(1)
	for _, x := range []*msub{s, m.rscSub} {
		if x == nil || x.dead || x != s && !late {
			continue
		}
		c := getChunk(mRecFin)
		c.setOff(m.sendOff)
		x.push(c)
		if m.rscSub == s {
			break
		}
	}
}
