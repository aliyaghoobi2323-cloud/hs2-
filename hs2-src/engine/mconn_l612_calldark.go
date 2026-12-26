package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L612_CALLDARK (بی تغییر سیم): تماسی که همهٔ لینک‌هایش با هم خاموش می‌شوند.
//
// lab3، هفت نشانی از هشت قطع: تقریباً همهٔ سکوت‌های بیش از ۱ ثانیه با زیراتصال
// تازه‌ای پایان می‌یابند که b449 پس از ۱ تا ۱٫۵ ثانیه سکوت باز می‌کند؛ خود باز
// کردن ۱ میلی‌ثانیه و نخستین تکه حدود یک RTT است. پس آستانه غالب است، نه پیوستن.
//
// ایران: تماس در هر دو سو هر چند ده میلی‌ثانیه بایت دارد. اگر l612After چیزی به
// اتصال نرسیده، و هستهٔ سوکت هر زیراتصال هم بایت بی‌پاسخ دارد و به همان اندازه
// هیچ ACK نگرفته، یک زیراتصال روی لینکی که همین حالا خوانده می‌شود باز می‌شود. مکث
// کاربر یا مقصد این‌گونه نیست (بایتی بی‌پاسخ نمی‌ماند) و ایست خود فرایند هم نیست (ACK را
// هسته می‌گیرد). اگر آن هم خاموش بود یک بار دیگر. کار در نوبت ۲۰۰ میلی‌ثانیه‌ای
// darkcall است و TCP_INFO تنها برای تماس ساکت خوانده می‌شود.
//
// با سه زیراتصال، هر تکه در نوبت روی دو تا می‌رود؛ هر سومی روی همان دو لینک خاموش
// می‌ماند و گیرنده پشت آن می‌ایستد (I1b تماس 38: ۱٫۲ ثانیه). اکنون اگر هیچ‌یک از دو
// گزیده تازه شنیده نشده و دیگری شنیده شده، تکه روی آن هم می‌رود (هر دو سو)؛ و هدف
// بازفرست تماس نیز تازه‌خوانده است (l608 FRESHTO).
//
// هنگام پیوستن: ایران هم مانند rc15f تکه‌های زیراتصال‌های ساکت را به تازه‌وارد می‌دهد؛
// سکوت لازم در هر دو سو l612Silent است، چون پیوستن اکنون زودتر می‌رسد.
var l612On atomic.Bool

var (
	l612After = time.Duration(envIntDef("HS2_L612_MS", 350)) * time.Millisecond
	l612Rate  = int64(envIntDef("HS2_L612_PER_SEC", 500)) // کف سقف؛ با شمار اتصال‌ها بالا می‌رود
)

const (
	l612Silent  = 250 * time.Millisecond
	l612Unheard = 300 * time.Millisecond
	l612MaxOpen = 2 // در هر سکوت
	l612MaxLive = 4
	l612Div     = 20 // سقف: یک بیستم اتصال‌های باز در ثانیه
)

func init() { l612On.Store(envBoolDefault("HS2_L612_CALLDARK", true)) }

var l612Stat struct {
	looks, opens, second, held, busy, joins, chunks, pairs atomic.Uint64
	sec, n                                                 atomic.Int64
}

// l612State در mConn جاسازی است (زیر m.mu).
type l612State struct {
	l612Rx int64 // واپسین دریافت پیش از سکوتی که در آن باز شد
	l612N  int   // باز کردن‌های همان سکوت
}

func l612LogPart() string {
	s := &l612Stat
	return fmt.Sprintf(" · l612 calldark %v looks %d opens %d second %d held %d busy %d joins %d chunks %d pairs %d", l612On.Load(),
		s.looks.Load(), s.opens.Load(), s.second.Load(), s.held.Load(), s.busy.Load(), s.joins.Load(), s.chunks.Load(), s.pairs.Load())
}

// l612AckHook: آزمون‌ها به جای TCP_INFO.
var l612AckHook atomic.Pointer[func(*msub) (uint32, time.Duration, bool)]

func l612AckAge(s *msub) (unacked uint32, age time.Duration, ok bool) {
	if h := l612AckHook.Load(); h != nil {
		return (*h)(s)
	}
	tc := subTCP(s)
	if tc == nil {
		return 0, 0, false
	}
	return tcpAckAge(tc)
}

// l612Take: یک باز کردن زیر سقف سراسری ثانیه.
func l612Take(now time.Time) bool {
	st, sec := &l612Stat, now.Unix()
	if o := st.sec.Load(); l587NewSec(o, sec) && st.sec.CompareAndSwap(o, sec) {
		st.n.Store(0)
	}
	return st.n.Add(1) <= max(l612Rate, mconnStat.open.Load()/l612Div)
}

// l612DarkLocked (ایران، دیدار تماس، زیر m.mu).
func (m *mConn) l612DarkLocked(live []*msub, now time.Time) {
	if !l612On.Load() || !m.iran || m.ended || m.closing || m.peerFin || m.wclosed || m.handshaking || m.open == nil ||
		len(live) == 0 || len(live) > l612MaxLive || !m.callKeepLocked() {
		return
	}
	var last, heard int64 // heard: بی زیراتصال‌هایی که تنها پیوسته‌اند
	for _, s := range live {
		if s.closeAfter || s.gated {
			return
		}
		r := s.lastRecv.Load()
		last = max(last, r)
		if r != s.l485Join {
			heard = max(heard, r)
		}
	}
	if last == 0 || now.Sub(monoTime(last)) < l612After {
		return
	}
	if heard != m.l612Rx {
		m.l612Rx, m.l612N = heard, 0
	}
	if m.l612N >= l612MaxOpen {
		return
	}
	l612Stat.looks.Add(1)
	for _, s := range live {
		if un, age, ok := l612AckAge(s); !ok || un == 0 || age < l612After {
			return
		}
	}
	if m.lightOpening || m.stOpening || now.Before(m.lightRetryAt) {
		l612Stat.busy.Add(1)
		m.l663LeaveLocked(now, func() bool { return l612Take(now) }, func(ok bool) { // l674: ارتقای در صف (mconn_l663_pickprio.go)
			if live := m.l674Live(); ok && !m.ended && !m.closing && !m.peerFin && !m.wclosed && len(live) > 0 {
				m.l612StartLocked(live, last, time.Now())
			}
		})
		return
	}
	if !l612Take(now) {
		l612Stat.held.Add(1) // b449 در ۱ ثانیه می‌ماند
		return
	}
	m.l612StartLocked(live, last, now)
}

// l612StartLocked: سهم ثانیه گرفته شده است.
func (m *mConn) l612StartLocked(live []*msub, last int64, now time.Time) {
	m.l612N++
	l612Stat.opens.Add(1)
	if m.l612N > 1 {
		l612Stat.second.Add(1)
	}
	m.lightOpening = true
	m.b458Stamp(now) // بی انتظار در صف گزینش
	m.tr.ev("l612: call silent %v, no ack on any of %d links: open one", now.Sub(monoTime(last)).Round(time.Millisecond), len(live))
	avoid := make([]any, 0, len(live)+len(m.deadKeys)+2)
	for _, s := range live {
		avoid = append(avoid, avoidKey(s.key))
	}
	avoid = append(avoid, m.deadAvoidLocked()...)
	go m.l498OpenLight(l480WithLiveAlways(l498Avoid(avoid)))
}

// l612Third: b449 پس از باز کردن‌های این کلید باز هم می‌تواند باز کند.
func (m *mConn) l612Third(live int) bool { return m.l612N > 0 && live <= l612MaxLive }

// l612JoinSilent: سکوتی که زیراتصال را هنگام پیوستن دیگری مرده می‌شمارد.
func l612JoinSilent() time.Duration {
	if l612On.Load() {
		return l612Silent
	}
	return rc15fSilent
}

// l612JoinResLocked (addSubLocked، زیر m.mu): rc15f برای ایران.
func (m *mConn) l612JoinResLocked(nw *msub, now time.Time) {
	if !l612On.Load() || !m.iran || nw.bulk.Load() || m.mode != planeLight || m.ended || !m.callKeepLocked() {
		return
	}
	n := 0
	for _, s := range m.subs {
		if s == nw || s.dead || s.retired || s.bulk.Load() || now.Sub(monoTime(s.lastRecv.Load())) < l612Silent {
			continue
		}
		n += m.b270ResendLocked(s, nw, s.b270End > 0, now)
	}
	if n > 0 {
		l612Stat.joins.Add(1)
		l612Stat.chunks.Add(uint64(n))
		m.tr.ev("l612: %d stranded chunks on joining sub %d", n, nw.idx)
	}
}

// l612PairLocked (callPairLocked، زیر m.mu): اگر هیچ‌یک از گزیده‌ها l612Unheard است
// شنیده نشده، تازه‌ترین زیراتصال شنیده‌شده به جای آخری می‌نشیند.
func (m *mConn) l612PairLocked(pick *[2]*msub, k int, all []*msub, n int) {
	if !l612On.Load() || k < 1 {
		return
	}
	lim := monoNano(time.Now()) - int64(l612Unheard)
	for _, s := range pick[:k] {
		if s.lastRecv.Load() > lim {
			return
		}
	}
	var to *msub
	for _, s := range all {
		if r := s.lastRecv.Load(); r > lim && s.fits(n) && (to == nil || r > to.lastRecv.Load()) {
			to = s
		}
	}
	if to != nil {
		pick[k-1] = to
		l612Stat.pairs.Add(1)
	}
}
