package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L597_HCWAIT (هر دو سو، پیش‌فرض روشن، بی تغییر سیم): نیمه‌بستن raw هنگام باز
// شدن زیراتصال دیگر. rawCloseWrite (hc213) در این میان نمی‌تواند FIN بدهد و رله
// اتصال را کامل می‌بست: کاربری که درخواستش را تمام کرده بود (shutdown) بی‌درنگ
// پایان تمیز بی پاسخ می‌دید و مقصد RST می‌گرفت. این عیب در rc15p20 هم هست (lab
// l597g: AT1 و در جفت ناهمسان با ایران کهنه BM2). اکنون CloseWrite تا پایان باز
// شدن صبر می‌کند: سپس یا raw است (FIN جریان) یا records (رکورد FIN).
// سقف l597HcMax است؛ پس از آن همان رفتار پیشین.
var l597Hc atomic.Bool

var l597HcMax = 10 * time.Second

const l597HcPoll = 10 * time.Millisecond

var l597HcStat struct{ waits, ok, late atomic.Uint64 }

func init() { l597Hc.Store(envBoolDefault("HS2_L597_HCWAIT", true)) }

func l597HcLog() string {
	s := &l597HcStat
	return fmt.Sprintf(" · l597 hcwait %v waits %d done %d late %d skips %d", l597Hc.Load(), s.waits.Load(), s.ok.Load(), s.late.Load(), rawHCUpgradeSkips.Load())
}

// l597HcWait (CloseWrite، بی قفل): تنها جهت نوشتن همین اتصال منتظر می‌ماند.
func (m *mConn) l597HcWait() {
	if !l597Hc.Load() || !m.rawHC.Load() {
		return
	}
	var end time.Time
	for {
		m.mu.Lock()
		busy := !m.ended && !m.closing && m.rawW.Load() && (m.handshaking || m.lightOpening || m.stOpening)
		m.mu.Unlock()
		now := time.Now()
		switch {
		case !busy:
			if !end.IsZero() {
				l597HcStat.ok.Add(1)
			}
			return
		case end.IsZero():
			end = now.Add(l597HcMax)
			l597HcStat.waits.Add(1)
			m.tr.ev("l597: half-close waits for the opening under way")
		case now.After(end):
			l597HcStat.late.Add(1)
			return
		}
		time.Sleep(l597HcPoll)
	}
}
