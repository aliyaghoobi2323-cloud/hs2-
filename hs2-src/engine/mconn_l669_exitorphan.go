package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l669 HS2_L669_EXITORPHAN (پیش‌فرض روشن، =0 خاموش؛ تنها خارج، بی تغییر سیم).
//
// TestL584Fuzz گاهی می‌ماند (در rc15p26 هم): ایران «every sub died» گرفته و
// خارج هرگز پایان نمی‌گیرد. ردپا (بذر 2000003، l669):
//   - دو زیراتصال 13 و 16؛ ایران CLOSE-REQ را روی 13 می‌فرستد؛
//   - پیش از رسیدن آن لینک 16 می‌میرد: خارج هنوز 13 را زنده می‌داند و می‌ماند؛
//   - سپس CLOSE-REQ، CLOSE-ACK و CLOSE-DONE روی 13: پایان 13 در خارج «تمیز»
//     است (closedCleanLocked) و subGone همان‌جا برمی‌گردد. شمار زیراتصال صفر
//     است، نه پایان، نه rstHold و نه هیچ زمان‌سنجی.
//
// l537 LASTSUB همین حالت را تنها در ایران می‌بندد. اگر ایران دوباره نپیوندد و خبر
// پایان (rr157) هم نرسد یا فرستاده نشود (کاربر رفته، پروسهٔ ایران مرده، لینکی
// نیست)، اتصال خارج، سوکت مقصد و گوروتین‌هایش تا کار خود مقصد می‌مانند.
//
// اکنون: خارجی که با پایان تمیز بی‌زیراتصال مانده l669Hold منتظر پیوستن
// می‌ماند (پیوستن در این مدت مانند امروز است) و سپس مانند مرگ همهٔ زیراتصال‌ها
// پایان می‌گیرد.
//
// l670: مهلت ۱۸۰ ثانیه است، نه ۳۰. بی این کلید (rc15p26) خارج بی‌مرز منتظر بود، پس
// مهلتِ کوتاه‌تر از دیرترین پیوستن ایران اتصالی را می‌بندد که ایران هنوز می‌خواهد.
// خارج لینک آخر را مرده دیده، ولی ایران شاید تا پایان سکوت مجاز آن لینک بی‌خبر
// بماند: یک تا دو پنجره (quietState.watch)، ۴۸ ثانیه و روی لینک بیکار
// (HS2_QUIET_IDLE، quietSilent) ۱۶۰ ثانیه؛ سپس صف پیوستن (l597Spread، ۱۰ ثانیه) و
// مهلت rr156 (rstGrace، ۳ ثانیه). TestL670HoldCoversIran این جمع را نگه می‌دارد.
var l669On atomic.Bool

// l669Hold: زمان انتظار، HS2_L669_HOLD_S (آزمون‌ها کوتاهش می‌کنند).
var l669Hold = 180 * time.Second

func init() {
	l669On.Store(envBoolDefault("HS2_L669_EXITORPHAN", true))
	l669Hold = time.Duration(envIntDef("HS2_L669_HOLD_S", 180)) * time.Second
}

var l669Stat struct {
	armed atomic.Uint64 // خارج با پایان تمیز بی‌زیراتصال ماند
	ended atomic.Uint64 // ... و پس از l669Hold پایان گرفت
}

func l669LogPart() string {
	return fmt.Sprintf(" · l669 exitorphan %v armed %d ended %d", l669On.Load(), l669Stat.armed.Load(), l669Stat.ended.Load())
}

// l669ArmLocked (زیر m.mu؛ subGone، پس از پایانی که اتصال را پایان نداد).
func (m *mConn) l669ArmLocked() {
	if !l669On.Load() || m.iran || m.ended || m.closing || len(m.subs) > 0 {
		return
	}
	l669Stat.armed.Add(1)
	m.l669StopLocked()
	gen := m.l669Gen
	m.tr.ev("l669: no sub left after a clean close, waiting %v for a join", l669Hold)
	m.l669T = time.AfterFunc(l669Hold, func() { m.l669Fire(gen) })
}

// l669StopLocked (زیر m.mu؛ addSubLocked و end): زیراتصالی پیوست یا اتصال پایان
// یافت: زمان‌سنج می‌رود و mConn پایان‌یافته را در حافظه نگه نمی‌دارد.
func (m *mConn) l669StopLocked() {
	m.l669Gen++
	if m.l669T != nil {
		m.l669T.Stop()
		m.l669T = nil
	}
}

func (m *mConn) l669Fire(gen uint32) {
	m.mu.Lock()
	// نسل: صفر شدن تازه زمان‌سنج خود را دارد. rstHold و grace نیز.
	if m.ended || m.closing || m.l669Gen != gen || len(m.subs) > 0 || m.rstHold || !m.graceUntil.IsZero() {
		m.mu.Unlock()
		return
	}
	err := errMConnSubsDied
	if m.peerFin {
		err = errMConnPeerDone
	}
	m.mu.Unlock()
	if n := l669Stat.ended.Add(1); n <= 20 || n%200 == 0 {
		log.Printf("mconn l669 exitorphan: %x had no sub for %v after a clean close: ended (%d so far)", m.id, l669Hold, n)
	}
	m.end(err, false)
}
