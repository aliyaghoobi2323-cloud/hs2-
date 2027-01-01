package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// دو کلید l627 سوی ایران؛ هیچ‌کدام تغییر سیم ندارد. دستهٔ آن‌ها در ردپای قطع: mconn_l627_keeprec.go.
//
// HS2_L627_HCLOOK: درخواست نیمه‌بستهٔ بی‌پاسخ از نگاه b449 نمی‌افتد.
//   - مدیر اتصال نیمه‌بسته هیچ نوبت زمان‌داری ندارد (نوبت یک‌ثانیه‌ای tick تنها پیش از
//     نیمه‌بستن است)؛ اگر نگاه b449 درست پس از پیوستن یک زیراتصال صفر برمی‌گرداند
//     اتصال تا مرگ لینک‌ها، حدود ۲۰ ثانیه، خواب می‌ماند. اکنون تا b449DarkRecent پس از
//     واپسین دریافت، هر mLitePoll یک نگاه.
//   - FIN خارج روی یک زیراتصال رسیده و بایت‌های پیش از آن روی لینک تاریک مانده:
//     peerFin دیگر جلوی باز شدن زیراتصال را نمی‌گیرد.
//
// HS2_L627_FIRSTWAIT: نخستین زیراتصال (records) هم مانند پیوستن‌ها (l590 JOINWAIT) پشت نویسندهٔ
// لینک خاموش نمی‌ماند: در مرحلهٔ SYN، پیش از سرآیند، رها و روی لینک شنیده‌شده تکرار می‌شود.
// سرآیند رهاشده هرگز نمی‌رود، پس خارج آن اتصال را نمی‌شناسد و درخواست تکرار نمی‌شود.
var (
	l627Look  atomic.Bool
	l627First atomic.Bool

	// HS2_L627_ACKDST (تنها همراه HS2_L627_FIRSTWAIT، =0 خاموش): مقصد جابه‌جایی گشایش نخست باید پس از خاموش شدن
	// لینک مبدأ (و در l627AckIn اخیر) پیشرفت bytes_acked داشته باشد. در قطع تنها ایران->خارج همهٔ لینک‌ها هنوز
	// بازفرستی خارج را می‌شنوند و «شنیده‌شده» نشان زنده بودن سوی ارسال نیست. نبودن چنین لینکی: گشایش می‌ماند.
	l627AckDst atomic.Bool
)

const l627AckIn = 500 * time.Millisecond

func init() {
	l627Look.Store(envBoolDefault("HS2_L627_HCLOOK", false))
	l627First.Store(envBoolDefault("HS2_L627_FIRSTWAIT", true))
	l627AckDst.Store(envBoolDefault("HS2_L627_ACKDST", true))
}

// l627AckRef: تأیید مقصد باید از این لحظه تازه‌تر باشد.
func l627AckRef(dark *linkMeter, nowc int64) int64 {
	ref := nowc - int64(l627AckIn)
	if dark != nil && !l655Stuck(dark) {
		ref = max(ref, dark.lastRd.Load())
	}
	return ref
}

func l627AckOK(mtr *linkMeter, ref int64) bool {
	return ref == 0 || mtr != nil && mtr.l627Ack.Load() >= ref
}

// l627MoveLine و l627Try: تنها ردپا.
func (e *mconnEdge) l627MoveLine(t *l576Try, to Link) {
	if mtraceOn && mtracePorts[int(e.port)] {
		log.Printf("l627 firstmove id=%x after %dms from %s to %s", e.id, time.Since(t.t0).Milliseconds(), l655Desc(t.l, t.acked0), l627DescTo(to, 0))
	}
}

func l627DescTo(l Link, acked0 uint64) string {
	age := int64(-1)
	if mtr := linkMeterOf(l); mtr != nil && mtr.l627Ack.Load() != 0 {
		age = (ctrlNow() - mtr.l627Ack.Load()) / 1e6
	}
	return fmt.Sprintf("%s ackage=%dms", l655Desc(l, acked0), age)
}

// l627Try: تلاش کنونی گشایش نخست، وضع سرآیند (syn: نوشته‌نشده، half: در نوشتن، full: تمام) و لینک مقصد.
func (e *mconnEdge) l627Try() string {
	t := e.l627Cur.Load()
	if t == nil {
		return ""
	}
	t.mu.Lock()
	h := "syn"
	switch {
	case t.done && t.st != nil:
		h = "full"
	case t.done:
		h = "failed"
	case t.hdr:
		h = "half"
	}
	t.mu.Unlock()
	return fmt.Sprintf(" | try hdr=%s for %dms on %s", h, time.Since(t.t0).Milliseconds(), l627DescTo(t.l, t.acked0))
}

// l627GapLocked: FIN رسیده ولی بایتی پیش از آن کم است.
func (m *mConn) l627GapLocked() bool {
	if !l627Look.Load() || !m.wclosed {
		return false
	}
	m.r.mu.Lock()
	defer m.r.mu.Unlock()
	return m.r.fin && m.r.next < m.r.finOff && !m.r.closed
}

// l627LookLocked (b449DarkOpenLocked، نوبتی نخواست): نوبت بعدی اتصال نیمه‌بستهٔ منتظر پاسخ.
func (m *mConn) l627LookLocked(live []*msub, now time.Time) time.Duration {
	if !l627Look.Load() || !m.wclosed || !m.iran || !m.lite || m.mode != planeLight || m.ended || m.closing || len(live) == 0 {
		return 0
	}
	gap := false
	if m.peerFin {
		if gap = m.l627GapLocked(); !gap {
			return 0
		}
	}
	var last int64
	for _, s := range live {
		last = max(last, s.lastRecv.Load())
	}
	if last == 0 || now.Sub(monoTime(last)) > b449DarkRecent {
		return 0
	}
	l627Stat.look.Add(1)
	if gap {
		l627Stat.gap.Add(1)
	}
	return mLitePoll
}

// l627FirstOK (mconnEdge.open): زیراتصال نخست records روی l زیر پوشش l576Open است.
func l627FirstOK(p mPlane, l Link, raw bool) bool {
	if !l627First.Load() && !l662FirstMark() || !l590Join.Load() || p != planeLight || !mconnLite.Load() ||
		raw && !l76On.Load() && (!hedgeWantRecords() || !hedgeLinkOK(l) || h6PeerOK(l)) { // raw: HS2_L76_OPENSTALL (mconn_l76_openstall.go)
		return false
	}
	l627Stat.first.Add(1)
	return true
}

func l627MConnOK(l Link) bool {
	mtr := linkMeterOf(l)
	return mtr != nil && mtr.peerInfo.Load().mconn() && hedgeLinkOK(l)
}
