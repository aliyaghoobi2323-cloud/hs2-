package engine

import (
	"os"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// l603 HS2_L603_WATCHCAP (هر دو سو، بی تغییر سیم): سقف فهرست پایش l596.
// هر اتصال زنده حداکثر یک بار در فهرست است، پس اندازهٔ واقعی را شمار اتصال می‌بندد
// و این سقف تنها پشتیبان است. سقف پیشین (۲۰۰۰۰) در قطع گسترده با حدود ۲۶ هزار
// اتصال پر می‌شد و از آن پس تک‌نسخه‌های تازه بی‌نگهبان می‌ماندند (full در لاگ).
//
//	تهی     RAM/64KiB، میان ۲۰۰۰۰ و ۲۰۰۰۰۰ (۴ گیگ: ۶۵۵۳۶، ۸ گیگ: ۱۳۱۰۷۲)
//	‎=0      سقف پیشین، ۲۰۰۰۰
//	‎=N      N
const (
	l603CapOld = 20000
	l603CapMax = 200000
	l603CapRAM = 64 << 10
)

var l603Cap atomic.Int64

func init() { l603Cap.Store(l603CapFrom(os.Getenv("HS2_L603_WATCHCAP"), rescueMemTotal)) }

func l603CapFrom(v string, ram func() int64) int64 {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n >= 0 {
		if n == 0 {
			return l603CapOld
		}
		return n
	}
	return min(max(ram()/l603CapRAM, l603CapOld), l603CapMax)
}

// یک نگاه به هر عضو ۰٫۷ تا ۱٫۴ میکروثانیه است؛ با ۱۰۰ هزار عضو بیش از ۱۰۰
// میلی‌ثانیه، و حلقهٔ darkcall همان حلقه‌ای است که نجات تماس‌ها را هم می‌راند. پس
// بالای l603Inline (همان سقف پیشین؛ زیر آن هیچ چیز عوض نشده) پیمایش کنار حلقه و
// با چند کارگر انجام می‌شود؛ هر عضو همچنان در هر تیک دیده می‌شود. پیمایشی که هنوز
// تمام نشده دوباره آغاز نمی‌شود (skip در لاگ).
const (
	l603Inline  = l603CapOld
	l603Batch   = 512
	l603Workers = 4
)

var (
	l603Busy atomic.Bool
	l603Skip atomic.Int64
)

// l603Sweep: یک دور پیمایش فهرست؛ بی‌درنگ برمی‌گردد. done پس از پایان بسته می‌شود
// (nil: دور پیشین هنوز در کار است).
func l603Sweep(now time.Time, nowc int64) (done chan struct{}) {
	if !l603Busy.CompareAndSwap(false, true) {
		l603Skip.Add(1)
		return nil
	}
	done = make(chan struct{})
	go func() {
		defer close(done)
		defer l603Busy.Store(false)
		ch := make(chan []*mConn, l603Workers)
		var wg sync.WaitGroup
		for range min(l603Workers, max(runtime.GOMAXPROCS(0)/2, 1)) {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for ms := range ch {
					for _, m := range ms {
						m.l596Look(now, nowc)
					}
				}
			}()
		}
		ms := make([]*mConn, 0, l603Batch)
		l596Conns.Range(func(k, _ any) bool {
			if ms = append(ms, k.(*mConn)); len(ms) == l603Batch {
				ch <- ms
				ms = make([]*mConn, 0, l603Batch)
			}
			return true
		})
		ch <- ms
		close(ch)
		wg.Wait()
	}()
	return done
}
