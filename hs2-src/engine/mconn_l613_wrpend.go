package engine

import "sync/atomic"

// HS2_L613_WRPEND (بی تغییر سیم، هر دو سو): نوشتنی که در لینک گیر کرده، بایت بی‌پاسخ است.
//
// lab3 l613 D4 (trickle 13 و 57): لینک مشترکی که آدرسش قطع شد بافر هسته‌اش پر بود
// (notsent 34785، ca=4). آخرین نوشتن پیش از آخرین خواندن پایان یافته و نوشتن بعدی در
// Write گیر کرده بود. lastWr تنها در پایان نوشتن ثبت می‌شود، پس wr <= rd و لینک مرده
// «بیکار» دیده می‌شد نه خاموش: باز کردن b449، نگهبان l596، دنبالهٔ l477، l511 و rescue
// هیچ‌کدام کاری نمی‌کردند و پیام همهٔ کاربران آن لینک تا مرگ لینک می‌ماند.
//
// اکنون آغاز نوشتن هم ثبت می‌شود و marks آن را مانند نوشتهٔ بی‌پاسخ نشان می‌دهد، از
// آغاز نوشتن یا واپسین خواندن، هر کدام دیرتر (داور راه b399 هم همین را می‌خواند). آستانه‌های سکوت دست نمی‌خورند.
var l613WrPend atomic.Bool

func init() { l613WrPend.Store(envBoolDefault("HS2_L613_WRPEND", true)) }

// marks: واپسین خواندن، واپسین نوشتن، نخستین نوشتن پس از آن خواندن (ctrlNow).
func (m *linkMeter) marks() (rd, wr, ps int64) {
	rd, wr, ps = m.lastRd.Load(), m.lastWr.Load(), m.pendSince.Load()
	if rd != 0 && wr <= rd && l613WrPend.Load() {
		if ws := m.wrStart.Load(); ws != 0 {
			wr, ps = rd+1, max(ws, rd+1)
		}
	}
	// l664 HS2_L664_TXMARK: خواندن پس از واپسین تأیید ارسال، پاسخ نوشته‌های ما نیست
	if a := m.l664At.Load(); a != 0 && a < rd {
		if wr > a {
			ps = a + 1
		}
		rd = a
	}
	return
}
