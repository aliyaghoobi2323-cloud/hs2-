package engine

import "sync/atomic"

// HS2_L664_REPLYACK (تنها خارج، بی تغییر سیم، از rc15p27 پیش‌فرض روشن، =0 خاموش، تنها همراه HS2_L650_REPLYLIVE): رسیدن بایت‌های پیشین با سند، نه با زمان.
//
// l650 بایتی را که دست‌کم یک ثانیه پیش از واپسین خواندن لینک رفته رسیده می‌شمارد. در قطع یک‌سویهٔ خارج به ایران
// این نادرست است: بایت‌های ایران همچنان می‌رسند و خواندن لینک را تازه نگه می‌دارند، ولی هیچ بایت خارج نمی‌رسد. پس
// دنبالهٔ پاسخ روی زیراتصال زنده پشت سوراخ می‌ماند (mrecv.ooo): کاربر بایت نادرست نمی‌گیرد، ولی تا پر شدن سوراخ
// هیچ نمی‌گیرد و پس از mGapTimeout اتصال RST می‌شود (gapCheck).
//
// با کلید: پایان هر نوشتن زیراتصال، شمار بایت نوشته‌شدهٔ لینک (wrBytes) را نشان می‌کند. هر بایتی که پس از نشان رفته
// دست‌کم همان اندازه بایت TCP است؛ پس اگر صف بی تأیید سوکت (SIOCOUTQ) از آن بیشتر نباشد، هرچه تا نشان
// نوشته شده تأیید ACK از هستهٔ ایران دارد. نامعلوم = جابه‌جا نکن (held).
var l664On atomic.Bool

func init() { l664On.Store(envBoolDefault("HS2_L664_REPLYACK", true)) }

// guess: حدس زمانی «رسیده» می‌گفت و سند نه (جابه‌جایی که با l650 تنها سوراخ می‌ساخت).
var l664Stat struct{ proven, guess atomic.Uint64 }

// l664Outq: بایت‌های بی تأیید سوکت لینک s (آزمون‌ها جایش را می‌گیرند).
var l664Outq = func(s *msub) (uint64, bool) {
	tc := subTCP(s)
	if tc == nil {
		return 0, false
	}
	return tcpOutq(tc)
}

// l664NoteLocked (writeLoop، پس از نوشتن بی خطا، زیر m.mu).
func (s *msub) l664NoteLocked() {
	if s.m.iran || !l664On.Load() {
		return
	}
	if mtr := dcMeterOf(s); mtr != nil {
		s.l664Wr, s.l664Set = mtr.wrBytes.Load(), true
	}
}

// l664AckedLocked: هرچه s نوشته تأیید ACK دارد (صف و نوشتن نیمه‌کاره را فراخواننده می‌پاید).
func (s *msub) l664AckedLocked(mtr *linkMeter) bool {
	if !s.l664Set {
		return false
	}
	since := mtr.wrBytes.Load() - s.l664Wr // پیش از صف سوکت: نوشتهٔ میان این دو تنها q را بزرگ‌تر می‌کند
	q, ok := l664Outq(s)
	return ok && q <= since
}

// l664HeldLocked: بایت پیشین شاید هنوز تنها روی لینک مردهٔ p است. byTime: پاسخ حدس زمانی l650.
func (m *mConn) l664HeldLocked(p *msub, mtr *linkMeter, byTime bool) bool {
	if !l664On.Load() {
		return byTime
	}
	if p.qBytes > 0 || p.cur != nil || !p.l664AckedLocked(mtr) {
		if !byTime {
			l664Stat.guess.Add(1)
		}
		return true
	}
	l664Stat.proven.Add(1)
	return false
}
