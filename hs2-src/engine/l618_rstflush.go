package engine

import (
	"fmt"
	"sync/atomic"
)

// l618 HS2_L618_RSTFLUSH (ایران، بی تغییر سیم؛ ‎=0 خاموش): همتای ایرانی l528.
//
// عیب: کاربر که با RST می‌برد، رله mConn را abort می‌کند؛ end رکورد RST را در صف هر
// زیراتصال می‌گذارد تا نویسنده‌اش آن را بفرستد و سپس ببندد (closeAfter، حداکثر
// mRSTWait). ولی اتصال همان دم «پایان یافته» است، پس closeWaitEnd بی‌درنگ برمی‌گردد
// و mconnEdge.end همهٔ جریان‌ها را زیر دست نویسنده می‌بندد. اگر بستن زودتر برسد RST
// هرگز نوشته نمی‌شود: خارج تنها EOF می‌بیند، آن را مرگ زیراتصال می‌پندارد و اتصال
// را تا ۲۵ ثانیه (l597Hold) برای پیوستن نگه می‌دارد. در این مدت مقصد از بریدن
// بی‌خبر است و اگر پروسهٔ خارج در آن میان با SIGKILL تمام شود، هسته به مقصد FIN
// می‌دهد: بارگذاری نیمه‌کاره «پایان تمیز» دیده می‌شود.
// ردپای lab1: ۲۵۸ از ۱۶۸۹۰ بریدن چنین ماند؛ ۲۲۳ پس از ۲۵ ثانیه RST شد و ۳۵ تا که
// هنگام توقف هنوز نگه داشته شده بودند FIN.
//
// رفع: end جریان‌هایی را که RST در راه دارند به نویسنده‌شان می‌سپارد. بستن‌شان
// تضمین شده است: نویسنده پس از RST، یا زمان‌سنج mRSTWait که end گذاشته.
var (
	l618RstOn   atomic.Bool
	l618RstKept atomic.Uint64
)

func init() { l618RstOn.Store(envBoolDefault("HS2_L618_RSTFLUSH", true)) }

// l618RstSubs: جریان‌هایی که end برایشان RST در صف گذاشته و هنوز بسته نشده‌اند.
func (m *mConn) l618RstSubs() (keep []mSub) {
	if m == nil || !m.iran || !l618RstOn.Load() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.l618Rst {
		return nil
	}
	for _, s := range m.subs {
		if s.closeAfter && !s.dead && !s.gated {
			keep = append(keep, s.rw)
		}
	}
	l618RstKept.Add(uint64(len(keep)))
	return keep
}

func l618Line() string {
	if n := l618RstKept.Load(); n > 0 {
		return fmt.Sprintf(" l618: rstkeep=%d", n)
	}
	return ""
}
