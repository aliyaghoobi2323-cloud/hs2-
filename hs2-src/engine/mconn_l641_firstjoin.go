package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l641: دو کلید، بی تغییر سیم، هر دو پیش‌فرض خاموش.
//
// HS2_L641_FIRSTJOIN (تنها ایران): زیراتصال جایگزین l511 و l597 (LONEDARK، records) تا هیچ بایتی از
// خارج نرسیده نقش first-or-join (hedge) می‌گیرد، مانند باز کردن تاریک b449 (l499).
// ردپای قطع (l637، ۲۲ از ۲۲ شکست LOST/N): همهٔ زیراتصال‌های نخستین روی لینک خاموش ماند، خارج اتصال را
// هرگز نساخت، و جایگزین با نقش ساده ۵ ثانیه (mconnJoinWait) منتظر ماند و RST گرفت.
//
// چرا مقصد دو بار باز نمی‌شود. خارج تنها در l577Reserve (زیر قفل تکهٔ جدول) اتصال می‌سازد:
//   - شناسهٔ زنده: دومی می‌بازد و می‌پیوندد (exitHedge3Join)؛
//   - شناسهٔ پایان‌یافته‌ای که بایتی داشت: سنگ‌قبر l502 و l577 رد می‌کند، تا l502TombFor پس از پایان.
//     لینک خاموش در خارج از آن بیشتر زنده می‌ماند، پس این کلید تنها با HS2_L641_TOMBLONG خارج روشن شود؛
//   - پروسهٔ دیگر خارج (ZDU یا بازآغازی) نه جدول دارد و نه سنگ‌قبر. پس نقش تنها وقتی عوض می‌شود که
//     اتصال به نمونهٔ خارجش سنجاق است (zdu_pin.go): زیراتصال یا به همان پروسه می‌رسد یا باز نمی‌شود.
//     بی HS2_ZDU، یا وقتی نمونه هنگام نخستین زیراتصال ناشناخته بود، نقش ساده می‌ماند؛
//   - خارج کهنه: بیت capExtLiteHedge (hedgePeerOK) و capExtIdleGo (l587: نسخه‌ای که l577 دارد) لازم است.
//
// HS2_L641_TOMBLONG (تنها خارج): عمر سنگ‌قبر l502 از ۳۰ تا ۶۰ ثانیه به ۱۷۰ تا ۳۴۰ ثانیه.
// l638: یک پروب در باینری تولید دو بار به مقصد رسید: آغازش ۰٫۱ ثانیه پس از قطع، قطع ۳۱ ثانیه. لاگ همان
// خارج هنگام بازگشت مسیر حدود ۶۱۰ پیوستن و ۱۴ زیراتصال سازندهٔ دیررس نشان می‌دهد، همه از اتصال‌های
// پایان‌یافته. نگهبان نشست (quiet.go) پنجره‌ای است: لینک خاموش در خارج تا دو برابر حد زنده می‌ماند، ۴۸
// ثانیه برای پرکار و ۱۶۰ برای quiet-idle. زیراتصال first یا hedge که پس از سنگ‌قبر برسد اتصال تازه می‌سازد.
// هزینه: دو نقشهٔ بی‌اشاره‌گر برای هر شناسه، پنج تا شش برابر شمار کنونی شناسه‌ها. سقف l642: هر نسل
// حداکثر l642TombMax شناسه؛ نسل پر زودتر می‌چرخد، ولی نه پیش از ۳۰ ثانیه، پس عمر هرگز از پیش کمتر نمی‌شود.
var (
	l641First atomic.Bool
	l641Tomb  atomic.Bool
)

// l641TombFor: بیش از بلندترین عمر یک لینک خاموش در خارج (دو پنجرهٔ quietSilent).
const l641TombFor = 170 * time.Second

// l642TombMax: شناسه در هر نسل (دو نسل زنده است)، همهٔ تکه‌های جدول. ۱۷۰ ثانیهٔ کامل تا حدود ۶۰۰۰ پایان
// اتصال در ثانیه. l642TombMin: عمر نسل پیش از TOMBLONG.
const l642TombMin = 30 * time.Second

var (
	l642TombMax  = 1 << 20
	l642TombFull atomic.Uint64 // نسل‌هایی که برای سقف زودتر چرخیدند (هر تکهٔ جدول جدا)
)

// l642Full (rotate، زیر قفل تکه): نسل کنونی با عمر بلند به سقف رسیده و دست‌کم ۳۰ ثانیه دارد.
func (tb *l502Tombs) l642Full(now time.Time) bool {
	if !l641Tomb.Load() || len(tb.cur) < l642TombMax/mconnShards || now.Sub(tb.at) < l642TombMin {
		return false
	}
	l642TombFull.Add(1)
	return true
}

var l641Stat struct {
	marked, known, unpinned, old atomic.Uint64 // نقش عوض شد؛ خارج اتصال را می‌شناسد؛ بی سنجاق؛ خارج کهنه
}

func init() {
	l641First.Store(envBoolDefault("HS2_L641_FIRSTJOIN", false))
	if l641Tomb.Store(envBoolDefault("HS2_L641_TOMBLONG", true)); l641Tomb.Load() {
		l502TombFor = l641TombFor
	}
}

func l641LogPart() string {
	s := &l641Stat
	return fmt.Sprintf(" · l641 firstjoin %v marked %d known %d unpinned %d old %d tomblong %v full %d", l641First.Load(),
		s.marked.Load(), s.known.Load(), s.unpinned.Load(), s.old.Load(), l641Tomb.Load(), l642TombFull.Load())
}

// l641PinnedHook: آزمون‌ها سنجاق و نسخهٔ خارج را جایگزین می‌کنند.
var l641PinnedHook atomic.Pointer[func(*mConn) (pinned, peerOK bool)]

// l641PeerLocked: اتصال به یک نمونهٔ خارج سنجاق است، و همان نمونه l577 دارد.
func (m *mConn) l641PeerLocked() (pinned, peerOK bool) {
	if h := l641PinnedHook.Load(); h != nil {
		return (*h)(m)
	}
	if !zduOn.Load() {
		return false, false
	}
	for _, s := range m.subs {
		ms, ok := s.rw.(*mconnSub)
		if !ok || ms.edge == nil || ms.hsLink == nil {
			continue
		}
		p := ms.edge.zduPin.Load()
		if p == nil || !p.known() || linkZDUInst(ms.hsLink) != *p {
			continue
		}
		pi := linkMeterOf(ms.hsLink).peerInfo.Load()
		return true, pi.Ext&capExtLiteHedge != 0 && pi.Ext&capExtIdleGo != 0
	}
	return false, false
}

// l641MarkLocked (l511Open، زیر m.mu): avoid با نشان hedge اگر خارج شاید اتصال را نشناسد.
func (m *mConn) l641MarkLocked(avoid []any) []any {
	if !l641First.Load() || !m.iran || !m.h3 || m.peerFin || m.ended || m.closing {
		return avoid
	}
	if _, ok := takeHedgeMark(avoid); ok {
		return avoid
	}
	m.r.mu.Lock()
	known := m.r.next != 0 || len(m.r.ooo) != 0 || m.r.fin
	m.r.mu.Unlock()
	for _, s := range m.subs {
		if _, c, ok := darkcallMarks(s); ok && c > 0 {
			known = true
		}
	}
	if known {
		l641Stat.known.Add(1)
		return avoid
	}
	pinned, ok := m.l641PeerLocked()
	switch {
	case !pinned:
		l641Stat.unpinned.Add(1)
		return avoid
	case !ok:
		l641Stat.old.Add(1)
		return avoid
	}
	l641Stat.marked.Add(1)
	m.tr.ev("l641: nothing received, the exit may not know the conn: the replacement goes as first-or-join")
	return append(avoid[:len(avoid):len(avoid)], hedgeMark{})
}
