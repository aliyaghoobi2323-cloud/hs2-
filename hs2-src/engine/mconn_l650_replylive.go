package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l650 HS2_L650_REPLYLIVE (تنها خارج، بی تغییر سیم، از rc15p27 پیش‌فرض روشن، =0 خاموش): پاسخ روی لینکی می‌رود که درخواست از آن رسیده.
//
// ردپای l647 (قطع ۷ از ۸): هر ۲۲ آپلود شکستهٔ بازوی WAITQ همهٔ ۴ مگابایت را به مقصد رسانده بود و تنها پاسخ ۳۲
// بایتی گم شد. HS2_L644_WAITQ نجات‌های پیش از نخستین بایت را که در پایه دور می‌افتادند (HEDGE_NOWAIT) می‌فرستد و
// آن‌ها نقش hedge دارند، پس اتصال در خارج h3 می‌شود؛ با رسیدن دادهٔ آپلود «پرکار» می‌شود (hedge3HeavyLocked هر دو
// جهت را می‌شمارد) و از آن پس هر بایت خارج یک نسخه است، روی زیراتصال اصلی. اصلی خارج همان زیراتصال نخست است،
// روی لینک قطع‌شده، هرچند آپلود از زیراتصال دیگری می‌رسد: در خارج کسی اصلی اتصالی را که تنها گرفته جابه‌جا
// نمی‌کند (l595 و l604 فرستنده را می‌پایند). مقصد پس از پاسخ می‌بندد، ۵ ثانیه بعد (mCloseLinger) اتصال RST می‌شود؛ یا
// اگر سوکت لینک مرده جا داشت پایان پاک است و کاربر تا بازگشت مسیر منتظر می‌ماند. پیش از قطع: پرکار در پایه ۱۳ از ۹۳
// آپلود، با WAITQ ‏۹۳ از ۹۵؛ هر شکست و هر کندی بالای ۸ ثانیه پرکار بود.
//
// با کلید: پیش از ارسال تک‌نسخه، اگر لینک زیراتصال اصلی دست‌کم l650Quiet چیزی نخوانده و نوشتهٔ بی پاسخ دارد و
// زیراتصال دیگری پس از آن داده گرفته و لینکش در همین مدت خوانده، همان دیگری اصلی می‌شود (l478MovePrimaryLocked، با چسب l480).
// اگر بایت‌های پیشین خارج شاید هنوز تنها روی لینک مرده‌اند جابه‌جا نمی‌کند (held): مانند امروز می‌ماند.
var l650On atomic.Bool

func init() { l650On.Store(envBoolDefault("HS2_L650_REPLYLIVE", true)) }

const (
	l650Quiet = 400 * time.Millisecond
	l650Rtt   = time.Second // داده‌ای که این اندازه پیش از واپسین خواندن لینک رفته، رسیده شمرده می‌شود
)

var l650Stat struct{ look, held, moves atomic.Uint64 }

func l650LogPart() string {
	return fmt.Sprintf(" · l650 replylive %v looks %d held %d moves %d · l664 replyack %v proven %d guess-refused %d", l650On.Load(), l650Stat.look.Load(), l650Stat.held.Load(), l650Stat.moves.Load(),
		l664On.Load(), l664Stat.proven.Load(), l664Stat.guess.Load())
}

// l650ReplyLocked (sendLocked، راه تک‌نسخه، زیر m.mu).
func (m *mConn) l650ReplyLocked() {
	if m.iran || !m.lite || m.mode != planeLight || m.stN > 0 || len(m.subs) < 2 || !l650On.Load() {
		return
	}
	p := m.primary.Load()
	if p == nil {
		return
	}
	now := monoNano(time.Now())
	pr := p.lastRecv.Load()
	if now-pr < int64(l650Quiet) {
		return
	}
	var f *msub
	for _, s := range m.subs {
		if r := s.lastRecv.Load(); s != p && r > pr && s.l650OK() && (f == nil || r > f.lastRecv.Load()) {
			f = s
		}
	}
	if f == nil {
		return
	}
	l650Stat.look.Add(1)
	mtr := dcMeterOf(p)
	if mtr == nil {
		return
	}
	nowc := ctrlNow()
	if rd, wr, _ := mtr.marks(); rd == 0 || wr <= rd || nowc-rd < int64(l650Quiet) {
		return
	}
	// بایتی که شاید تنها روی لینک مرده مانده پشت این جابه‌جایی سوراخ می‌شود و گیرنده اتصال را می‌بندد (gapCheck)
	if m.sendOff > 0 && m.l664HeldLocked(p, mtr, p.qBytes > 0 || p.cur != nil || now-monoNano(p.lastPush) < nowc-mtr.lastRd.Load()+int64(l650Rtt)) { // l664: سند ACK به جای زمان
		l650Stat.held.Add(1)
		return
	}
	// مقصدی که دیر پاسخ می‌دهد: خود زیراتصال بیکار است، لینکش نه
	if fm := dcMeterOf(f); fm == nil || nowc-fm.lastRd.Load() >= int64(l650Quiet) {
		return
	}
	m.l478MovePrimaryLocked(p, f)
	if m.primary.Load() == f {
		l650Stat.moves.Add(1)
		m.tr.ev("l650: reply on sub %d (primary %d: link dark)", f.idx, p.idx)
	}
}

func (s *msub) l650OK() bool {
	return !s.dead && !s.retired && !s.closeHS && !s.closeAfter && !s.gated && !s.rrAband && !s.bulk.Load()
}
