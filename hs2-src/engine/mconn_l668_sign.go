package engine

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l668 HS2_L668_SIGN (تنها ایران، بی تغییر سیم، پیش‌فرض روشن؛ با HS2_L663_PICKPRIO=0 بی اثر؛ =0 رفتار l666):
// کلیدهای l663 و l666 تنها با نشانهٔ واقعی قطع رفتار کاربر را عوض می‌کنند.
//
// l666 در شبکهٔ سالم: ۷۳۴۵ ارتقای عادی در موج آغاز نگه داشته شد و ۴۰۹۳ نجات زود بیرون از قاعدهٔ امروز نوبت خواست
// (در دورهٔ پایدار هم، حدود ۱۰ در ثانیه)، بی آن که مسیری تاریک باشد؛ p99 سالم همهٔ دسته‌ها بالای پایه برآورد شد. با این کلید:
//   - نگه داشتن ارتقای عادی (l663HoldLocked) تنها هنگام نشانهٔ قطع در سطح لینک‌ها؛
//   - نشان نجات زود (l666MarkAvoid) تنها با همان نشانه؛
//   - l672: نوبت جدای نجات، رها کردن صف (yield)، شمارش عادی‌های در صف و فهرست‌های l517Pick هم تنها با همان نشانه (l668:
//     در سالم lane ‏47 و yield ‏32 مانده بود). آن که پیش از نشانه در صف بوده با آمدن آن (l668Onset) همان دم وارد می‌شود.
//     پس بی نشانه همهٔ شمارنده‌ها صفر و رفتار برابر کلید خاموش است.
//
// نشانهٔ قطع: در یک نگاه (هر l668Tick) دست‌کم l668Min لینک و یک بیستم لینک‌های زنده l668Sil بی‌پاسخ مانده‌اند و
// TCP آن‌ها در عقب‌نشینی بازفرست است (unacked و backoff)، یا نشان TXSTUCK دارند؛ تا l668Hold پس از واپسین چنین نگاهی
// برقرار است. بی‌پاسخی به تنهایی بس نیست: لینک بیکار هم نوشته‌ای دارد که پاسخ نمی‌خواهد (اجرای hF1211: ۱۴۹ از ۱۵۳
// لینک سالم پیش از آغاز بار «ساکت» بودند). TCP_INFO تنها برای لینک ساکت خوانده می‌شود.
var l668On atomic.Bool

func init() { l668On.Store(envBoolDefault("HS2_L668_SIGN", true)) }

const (
	l668Tick = 100 * time.Millisecond
	l668Sil  = 400 * time.Millisecond
	l668Hold = 5 * time.Second // l672: ۱۵ بود؛ تا لینکی تاریک است هر نگاه آن را تازه می‌کند
	l668Min  = 3
	l668Div  = 20
)

var (
	l668Until atomic.Int64 // ctrlNow؛ ۰: هرگز دیده نشده
	l668Since atomic.Int64 // آغاز نشانهٔ برقرار؛ ۰: خاموش است و پایانش نوشته شده
	l668Stat  struct{ cuts, peak atomic.Int64 }
	l668Onset atomic.Pointer[chan struct{}] // با آمدن نشانه بسته و نو می‌شود
)

func init() { c := make(chan struct{}); l668Onset.Store(&c) }

func l668LogPart() string {
	if !l668On.Load() || !l663On.Load() {
		return ""
	}
	s := &l668Stat
	return fmt.Sprintf(" · l668 sign cuts %d dark-peak %d on %v", s.cuts.Load(), s.peak.Load(), l668Cut())
}

// l668Cut: کلید خاموش است (رفتار l666) یا نشانهٔ قطع برقرار است.
func l668Cut() bool {
	if !l668On.Load() {
		return true
	}
	u := l668Until.Load()
	return u != 0 && ctrlNow() < u
}

func (m *LinkManager) l668Loop(ctx context.Context) {
	t := time.NewTicker(l668Tick)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			m.l668Pass(ctrlNow(), linkTCPStatsOf)
		}
	}
}

func (m *LinkManager) l668Pass(nowc int64, read func(Link) (tcpStat, bool)) {
	if s := l668Since.Load(); s != 0 && nowc >= l668Until.Load() && l668Since.CompareAndSwap(s, 0) {
		log.Printf("l668: cut sign off after %d ms", (nowc-s)/1e6)
	}
	n, dark := 0, 0
	var quiet []Link
	m.mu.RLock()
	for _, ml := range m.links {
		if ml.mtr == nil || !ml.aliveCheap() {
			continue
		}
		n++
		rd, wr, ps := ml.mtr.marks()
		if rd != 0 && wr > rd && nowc-rd >= int64(l668Sil) && nowc-ps >= int64(l668Sil) {
			quiet = append(quiet, ml.link)
		} else if l655Stuck(ml.mtr) {
			dark++
		}
	}
	m.mu.RUnlock()
	if q := dark + len(quiet); q < l668Min || q*l668Div < n {
		return
	}
	for _, l := range quiet {
		if st, ok := read(l); ok && st.unacked > 0 && st.backoff > 0 || l655Stuck(linkMeterOf(l)) {
			dark++
		}
	}
	if dark < l668Min || dark*l668Div < n {
		return
	}
	if p := l668Stat.peak.Load(); int64(dark) > p {
		l668Stat.peak.Store(int64(dark))
	}
	u := l668Until.Swap(nowc + int64(l668Hold))
	if u != 0 && nowc < u {
		return
	}
	l668Stat.cuts.Add(1)
	l668Since.Store(nowc)
	c := make(chan struct{})
	close(*l668Onset.Swap(&c)) // پس از l668Until: خوانندهٔ کانال نو نشانه را می‌بیند
	log.Printf("l668: cut sign on, %d of %d links dark", dark, n)
}
