package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// r39 HS2_R39_HOLDLONE (سوی ایران، پیش‌فرض روشن، ‎=0 خاموش؛ بی تغییر سیم).
//
// reclaimStalled زیراتصال‌های ساکن هر لینک فرسوده را جدا می‌بندد و پس از
// maxDrainActive خود لینک را. اگر هر دو زیراتصال یک اتصال روی لینک‌های فرسوده
// باشند (یا اتصال تنها همان یکی را داشته باشد)، اتصال با آن‌ها ریست می‌شود:
// آزمایشگاه مرحلهٔ ۳۴الف و ۳۸، «rstcause: sent tun_lost/lt4k».
//
// با کلید، زیراتصالی بسته می‌شود که همتای سالم دارد: زنده، روی لینکی زنده و
// نافرسوده و ناساکت، دست‌کم r39Settle پس از پیوستن (تا سوی دیگر هم آن را
// بپذیرد: mHoleSafe)، و خودش در همین کار بسته نشده. پرسش و نشان r39Close زیر
// یک قفل m.mu است، پس دو لینک هم‌زمان دو زیراتصال یک اتصال را نمی‌بندند.
// وگرنه نگه داشته و پیوستن به لینک سالم خواسته می‌شود (l511StartLocked)، حتی
// برای اتصالی که بایت می‌برد، چون بستن لینک آن را هم می‌برد. بستن لینک در
// maxDrainActive و slotsBack هم تا رسیدن همتا عقب می‌افتد.
//
// سقف‌ها: لینک حداکثر تا maxDrainActive+r39Extra، لینک گیر (stuck) حداکثر
// r39Stuck از آغاز تخلیه، حداکثر r39MaxHeld نگه‌داشته در هر لینک و r39PerSec
// پیوستن در ثانیه در کل پردازه. پس از سقف: همان رفتار پیشین.
var (
	r39On      atomic.Bool
	r39Extra   = 45 * time.Second
	r39Stuck   = 15 * time.Second
	r39Settle  = mHoleSafe + time.Second
	r39MaxHeld = 2000
	r39PerSec  = int64(300)
	r39Sec     atomic.Int64
	r39N       atomic.Int64
)

var r39Stat struct {
	held   atomic.Uint64 // زیراتصال‌هایی که دست‌کم یک بار نگه داشته شدند
	asked  atomic.Uint64 // پیوستن‌های خواسته‌شده
	paired atomic.Uint64 // با همتای سالم بسته شد
	forced atomic.Uint64 // پس از سقف یا بیش از شمار، بی همتا بسته شد
}

func init() { r39On.Store(envBoolDefault("HS2_R39_HOLDLONE", true)) }

func r39Allow(now time.Time) bool {
	sec := now.Unix()
	if old := r39Sec.Load(); old != sec && r39Sec.CompareAndSwap(old, sec) {
		r39N.Store(0)
	}
	return r39N.Add(1) <= r39PerSec
}

// r39StreamOf: جریان لینک زیر یک زیراتصال ایران (nil: ندارد).
func r39StreamOf(s *msub) *countedStream {
	if r, ok := s.rw.(*mconnSub); ok {
		if cs, ok := r.stream.(*countedStream); ok {
			return cs
		}
	}
	return nil
}

// r39LinkOf: لینک واقعی زیر یک Link (آزمون‌ها آن را در نوعی دیگر می‌پیچند).
func r39LinkOf(l Link) *mtcpLink {
	switch v := l.(type) {
	case *mtcpLink:
		return v
	case interface{ r39Link() *mtcpLink }:
		return v.r39Link()
	}
	return nil
}

func (l *mtcpLink) r39Link() *mtcpLink { return l }

// r39MarkLocked وضع فرسودگی هر لینک را برای پرسش زیراتصال‌ها می‌نویسد (زیر LinkManager.mu).
func (m *LinkManager) r39MarkLocked() {
	if !r39On.Load() {
		return
	}
	for _, ml := range m.links {
		if l := r39LinkOf(ml.link); l != nil {
			if d := ml.degraded || ml.draining; l.r39Drain.Load() != d {
				l.r39Drain.Store(d)
			}
		}
	}
}

// r39HoldsLocked: بستن این لینک باید برای زیراتصال‌های بی‌همتا عقب بیفتد (زیر LinkManager.mu).
func (ml *managedLink) r39HoldsLocked(now time.Time) bool {
	return r39On.Load() && ml.r39Lone.Load() > 0 && !ml.r39CapLocked(now)
}

func (ml *managedLink) r39CapLocked(now time.Time) bool {
	age := now.Sub(ml.drainSince)
	return ml.stuck && age > r39Stuck || age > maxDrainActive+r39Extra
}

// r39MateLocked: زیراتصال سالم دیگری هست که اتصال روی آن بماند (زیر mConn.mu).
func (m *mConn) r39MateLocked(s *msub, now time.Time) bool {
	for _, o := range m.subs {
		if o == s || o.dead || o.retired || o.r39Close || o.closeHS || o.closeAfter {
			continue
		}
		cs := r39StreamOf(o)
		if cs == nil || cs.link == nil || cs.link.r39Drain.Load() || !cs.link.Alive() ||
			time.Duration(monoNano(now)-o.l485Join) < r39Settle || l511Silent(o, ctrlNow()) {
			continue
		}
		return true
	}
	return false
}

// r39Try: آیا زیراتصال cs را می‌توان بست؟ mark: اگر بله، همین‌جا نشان بسته شدن
// می‌خورد. اگر نه، پیوستن به لینک سالم خواسته می‌شود.
func r39Try(cs *countedStream, now time.Time, mark bool) bool {
	s := cs.r39Sub.Load()
	if s == nil {
		return true // جریان ساده، بی mconn: مانند پیش
	}
	m := s.m
	m.mu.Lock()
	defer m.mu.Unlock()
	if s.dead || s.retired || s.r39Close || m.ended || m.closing || m.mode == planeBulk && s != m.bulk {
		return true
	}
	if m.mode != planeBulk && m.r39MateLocked(s, now) {
		if mark {
			s.r39Close = true
			r39Stat.paired.Add(1)
		}
		return true
	}
	if !s.r39Held {
		s.r39Held = true
		r39Stat.held.Add(1)
	}
	if !m.iran || m.mode != planeLight || m.handshaking || m.rawW.Load() || m.peerFin || m.wclosed || m.wantBulk ||
		m.stN > 0 || m.lightOpening || m.stOpening || len(m.subs) > 2 || now.Before(m.lightRetryAt) ||
		!m.l511At.IsZero() && now.Sub(m.l511At) < r39Settle+2*time.Second {
		return false
	}
	if r39Allow(now) {
		r39Stat.asked.Add(1)
		m.l511StartLocked(append([]*msub(nil), m.subs...), now)
	}
	return false
}

// r39Scan شمار زیراتصال‌های بی‌همتای لینک را می‌نویسد و برایشان همتا می‌خواهد،
// چه ساکن چه در حال کار. بستن را خود reclaimStalled با r39MayClose می‌پرسد.
func (ml *managedLink) r39Scan(l *mtcpLink, capped bool) {
	lone := 0
	if !capped {
		now := time.Now() // ساعت mConn، نه ساعت LinkManager
		l.flowMu.Lock()
		all := make([]*countedStream, 0, len(l.flows))
		for cs := range l.flows {
			if cs.r39Sub.Load() != nil {
				all = append(all, cs)
			}
		}
		l.flowMu.Unlock()
		for _, cs := range all {
			if lone >= r39MaxHeld {
				break
			}
			if !r39Try(cs, now, false) {
				lone++
			}
		}
	}
	ml.r39Lone.Store(int32(lone))
}

// r39MayClose: درست پیش از بستن یک زیراتصال ساکن. held: نگه‌داشته‌های این دور.
func r39MayClose(cs *countedStream, capped bool, held *int) bool {
	if !r39On.Load() || r39Try(cs, time.Now(), true) {
		return true
	}
	if !capped && *held < r39MaxHeld {
		*held++
		return false
	}
	if s := cs.r39Sub.Load(); s != nil {
		s.m.mu.Lock()
		s.r39Close = true
		s.m.mu.Unlock()
	}
	r39Stat.forced.Add(1)
	return true
}

func r39Line() string {
	h := r39Stat.held.Load()
	if h == 0 && r39Stat.paired.Load() == 0 {
		return ""
	}
	return fmt.Sprintf("r39 holdlone: held %d asked %d closed with a healthy mate %d forced %d", h,
		r39Stat.asked.Load(), r39Stat.paired.Load(), r39Stat.forced.Load())
}
