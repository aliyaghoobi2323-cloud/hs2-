package engine

import (
	"sync/atomic"
	"time"
)

// HS2_L613_THIRD (بی تغییر سیم، هر دو سو): پیام تنک اتصالی که سه زیراتصال یا بیشتر دارد.
//
// lab3 l612 N1b (trickle 26) و N2b (trickle 71): هر پیام در نوبت روی دو تا از سه
// زیراتصال می‌رود. پیامی که سهمش دو لینک مرده شد ۲۲ ثانیه ماند، با آن‌که زیراتصال سوم زنده
// بود: تک‌نسخه نبود (l596)، پیوستنی پس از آن نبود (l599) و جفت زندهٔ l612 تنها برای
// جریان پیوسته معنا دارد (در یک پیام در ثانیه هیچ زیراتصالی «تازه شنیده» نیست).
//
// اکنون پیامی که l613Sparse پس از پیام پیشین می‌آید اتصال را در فهرست l596 می‌گذارد؛
// قاعده و سقف‌های همان فهرست بقیه را انجام می‌دهد: تنها لینکی که خاموش شود بایتش را، هر
// کدام یک بار، به لینک زنده می‌دهد. تماس پیوسته (کمتر از l613Sparse) دست نمی‌خورد.
var l613Third atomic.Bool

func init() { l613Third.Store(envBoolDefault("HS2_L613_THIRD", true)) }

const l613Sparse = 200 * time.Millisecond

var l613Watched atomic.Uint64

// l613ThirdLocked (callPairLocked): تکهٔ off روی دو تا از n زیراتصال رفت.
func (m *mConn) l613ThirdLocked(off uint64, n int, now time.Time) {
	last := m.l613At
	m.l613At = now
	if !l613Third.Load() || n < 3 || now.Sub(last) < l613Sparse {
		return
	}
	reg := m.l596Reg
	if m.l596WatchLocked(off); m.l596Reg && !reg {
		l613Watched.Add(1)
	}
}
