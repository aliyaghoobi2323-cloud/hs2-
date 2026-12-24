package engine

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// l623 HS2_L623_ONEMARK (هر دو سو، بی قاب تازه در سیم؛ ‎=0 خاموش): بریدن کاربر در
// مسیر تک‌جریانی، پیش از شناختن سوی دیگر.
//
// عیب: پس از شروع سرد ایران، اتصالی که پیش از نخستین پاسخ kindInfo باز شود نه
// mConn است و نه نیمه‌بستن دارد (hcOff). پایان ناقص آن (RST کاربر، یا بستن
// HS2_L618_DRAINSOFT در پایان تخلیه) تنها با بستن جریان smux به خارج می‌رسید: یک FIN
// ساده. خارج آن را پایان راستین می‌دید و مقصد بارگذاری نیمه‌کاره را کامل
// می‌پنداشت. تا پایان عمر اتصال چنین می‌ماند، حتی دقیقه‌ها پس از شناخته شدن سوی دیگر.
//
// رفع: رله‌ای که هیچ سویش به EOF نرسیده، پیش از بستن جریان همان نشانهٔ «رها شده»ی
// hc213 را روشن می‌کند (cmdPSH تهی پیش از FIN؛ همتای کهنه نادیده‌اش می‌گیرد)، و سوی
// دیگر آن را در حالت hcOff هم می‌خواند. mConn از این راه نمی‌رود: رکورد RST خود را دارد.
var (
	l623MarkOn   atomic.Bool
	l623MarkSent atomic.Uint64
)

func init() { l623MarkOn.Store(envBoolDefault("HS2_L623_ONEMARK", true)) }

func l623Mark(st io.ReadWriteCloser) {
	if !l623MarkOn.Load() {
		return
	}
	if _, ok := st.(*mConn); ok {
		return
	}
	if _, ok := st.(exitMConnCounted); ok {
		return
	}
	if h, ok := st.(halfOpener); ok {
		h.SetHalfOpen(true)
		l623MarkSent.Add(1)
	}
}

// l623Kill (خارج، b468؛ همتای l618Kill برای تک‌جریان): پایان کاربر در تخلیه. جریانی
// که هنوز اینجاست ناتمام است؛ کاربر ایران RST می‌گیرد، نه پایان تمیز.
func l623Kill(st io.ReadWriteCloser) {
	if l618DrainRstOn.Load() && zduDraining.Load() {
		l623Mark(st)
	}
	st.Close()
}

func l623Line() string {
	if n := l623MarkSent.Load(); n > 0 {
		return fmt.Sprintf(" l623: onemark=%d", n)
	}
	return ""
}

// l623Flush HS2_L623_EXITFLUSH_MS (خارج، پروسهٔ کهنه؛ ‎=0 خاموش): مکث یک‌بارهٔ پایان
// تخلیه میان بستن آخرین کاربران و بستن لینک‌ها. b468 لینک‌ها را بی‌درنگ می‌بست، پس
// RST و نشانهٔ آخرین دسته گاه به ایران نمی‌رسید و کاربر پایان تمیز می‌دید.
var l623Flush = time.Duration(envIntDef("HS2_L623_EXITFLUSH_MS", 500)) * time.Millisecond

func l623ExitFlushDur(users int) time.Duration {
	if users <= 0 || !zduDraining.Load() || !l618DrainRstOn.Load() || zduExitPeers.Load() == nil {
		return 0
	}
	return max(l623Flush, 0)
}

func l623ExitFlush(users int, sleep func(time.Duration)) {
	if d := l623ExitFlushDur(users); d > 0 {
		sleep(d)
	}
}
