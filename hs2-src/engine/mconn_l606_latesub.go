package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l606: پاسخ یا درخواست کوچکی که با زیراتصال دیررس گم می‌شد. هیچ‌کدام تغییر سیم ندارد.
//
// HS2_L606_LATESUB (تنها خارج، پیش‌فرض روشن): سنگ‌قبر l502 هر زیراتصال first/hedge
// دیررس را با رکورد RST رد می‌کرد و ایران با نخستین RST همهٔ اتصال را پایان می‌دهد.
//   - اتصالی که پاسخ داده و تمیز بسته شده (l606Clean): پاسخ روی زیراتصال دیگر در راه
//     است و RST از پیوند تندتر از آن جلو می‌زد. تا l606QuietFor پس از پایان،
//     زیراتصال تنها بسته می‌شود، مانند l577Refuse. پس از آن RST: پیوند حامل پاسخ
//     تاریک است و زیراتصال‌های بعدی ایران نباید کاربر را تا مرگ پیوند منتظر بگذارند.
//     پیوستن (role 1) که همان مهلت پیش از رسیدنش بگذرد هم همین‌طور.
//   - اتصالی که بی هیچ بایتی مرد (l577Used نادرست): زیراتصال hedge تنها با سرآیند
//     آمد و بسته شد (کاربر پیش از باز شدن hedge نیمه‌بسته بود). درخواست روی
//     زیراتصال دیررس است و مقصد هنوز چیزی ندیده، پس اتصال تازه ساخته می‌شود.
//     اگر زیراتصال first میان مرگ و حذف آن اتصال برسد، تا حذف صبر می‌کند. اگر
//     اتصال نمرده و نگه داشته شده (rr156، l597)، first بی پرسش نجات می‌پیوندد: پرسش
//     RRST(0,0) را ایران نمی‌توانست پاسخ دهد و اتصال را با RST پایان می‌داد.
//   - بقیه (RST مقصد، مرگ همهٔ زیراتصال‌ها پس از داده): RST، بی تغییر.
//
// HS2_L606_HEDGEFIN (تنها ایران، پیش‌فرض روشن): hedge که پس از نیمه‌بستن کاربر باز
// می‌شود دیگر دور انداخته نمی‌شود؛ می‌پیوندد، بازپخش می‌گیرد و اگر چیزی کم ندارد FIN هم.
var (
	l606Late     atomic.Bool
	l606HedgeFin atomic.Bool
)

// l606QuietFor: سه بازفرستی پیاپی روی پیوند ۹۰ میلی‌ثانیه‌ای حدود ۲ ثانیه است.
var l606QuietFor = 3 * time.Second

var l606GoneMax = 2 * time.Second // بیشینهٔ صبر برای حذف اتصال مردهٔ بی‌بایت

var l606Stat struct {
	quiet atomic.Uint64 // first/hedge دیررس، بی RST بسته شد
	join  atomic.Uint64 // پیوستن دیررس، بی RST بسته شد
	old   atomic.Uint64 // پایان تمیز، ولی مهلت گذشته: RST
	again atomic.Uint64 // first/hedge دیررس، اتصال تازه ساخت
	wait  atomic.Uint64 // first به اتصال مرده رسید و صبر کرد
	held  atomic.Uint64 // first به اتصال نگه‌داشتهٔ بی‌بایت پیوست، بی پرسش
	fin   atomic.Uint64 // ایران: hedge پس از نیمه‌بستن، با FIN
	hole  atomic.Uint64 // ... بی FIN (بازپخش کامل نبود)
}

func init() {
	l606Late.Store(envBoolDefault("HS2_L606_LATESUB", true))
	l606HedgeFin.Store(envBoolDefault("HS2_L606_HEDGEFIN", true))
}

func l606LogPart() string {
	s := &l606Stat
	return fmt.Sprintf(" · l606 latesub %v quiet %d join %d old %d again %d wait %d held %d hedgefin %v fin %d hole %d", l606Late.Load(),
		s.quiet.Load(), s.join.Load(), s.old.Load(), s.again.Load(), s.wait.Load(), s.held.Load(), l606HedgeFin.Load(), s.fin.Load(), s.hole.Load())
}

// l606Clean (mconnTable.remove، پیش از قفل جدول): m پاسخی داد و مالکش آن را بست، نه RST و نه مرگ زیراتصال‌ها.
func (m *mConn) l606Clean() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.wclosed && (m.closing && !m.ended || m.ended && m.err == errMConnClosed) && (m.sendOff > 0 || m.rawSent.Load() > 0)
}

type l606Tomb byte

const (
	l606None l606Tomb = iota // سنگ‌قبر نیست، یا کلید خاموش است، یا RST لازم است
	l606Quiet
	l606Again
)

func (t *mconnTable) l606Look(id uint64, quiet time.Duration) l606Tomb {
	if !l606Late.Load() || !l502TombOn.Load() {
		return l606None
	}
	sh, now := t.shard(id), time.Now()
	sh.mu.Lock()
	defer sh.mu.Unlock()
	switch {
	case !sh.tomb.has(id, now):
		return l606None
	case !sh.tomb.used(id, now):
		return l606Again
	}
	at := max(sh.tomb.clean[id], sh.tomb.oldClean[id])
	if at == 0 {
		return l606None
	}
	if monoNano(now)-at > int64(quiet) {
		l606Stat.old.Add(1)
		return l606None
	}
	return l606Quiet
}

// l606Missed (یک پیوستن بی اتصال): true یعنی اتصال تمیز پایان یافته و RST لازم نیست.
func (t *mconnTable) l606Missed(id uint64) bool {
	if t.l606Look(id, l606QuietFor+mconnJoinWait) != l606Quiet {
		return false
	}
	l606Stat.join.Add(1)
	return true
}

// l606Dead: first به mc رسید که بی هیچ بایتی مرده است؛ true یعنی mc از جدول رفت و می‌توان از نو ساخت.
func (t *mconnTable) l606Dead(id uint64, mc *mConn, role byte, stop <-chan struct{}) bool {
	if !l606Late.Load() || !l502TombOn.Load() || role != mconnRoleFirst {
		return false
	}
	mc.mu.Lock()
	ended := mc.ended
	mc.mu.Unlock()
	if !ended || mc.l577Used() {
		return false
	}
	l606Stat.wait.Add(1)
	tk := time.NewTicker(2 * time.Millisecond)
	defer tk.Stop()
	for end := time.Now().Add(l606GoneMax); t.peek(id) == mc; {
		select {
		case <-tk.C:
		case <-stop:
			return false
		}
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

// l606FinLocked (openHedge): s پس از FIN این سو پیوست.
func (m *mConn) l606FinLocked(s *msub) {
	if !m.wclosed {
		return
	}
	if !s.lastHole.IsZero() {
		l606Stat.hole.Add(1)
		return
	}
	l606Stat.fin.Add(1)
	c := getChunk(mRecFin)
	c.setOff(m.sendOff)
	s.push(c)
	m.tr.ev("l606: hedge after the half-close, FIN at %d on sub %d", m.sendOff, s.idx)
}

// l606UnholdLocked (first به اتصال hedge می‌پیوندد): اتصال پس از مرگ همهٔ زیراتصال‌ها نگه داشته
// شده ولی هیچ بایتی نگرفته و نفرستاده است؛ first همه چیز را از بایت صفر می‌آورد.
func (m *mConn) l606UnholdLocked() {
	if !l606Late.Load() || m.iran || m.ended || !m.rstHold || m.rstPhase != 1 || m.sendOff != 0 {
		return
	}
	m.r.mu.Lock()
	none := m.r.next == 0 && len(m.r.ooo) == 0
	m.r.mu.Unlock()
	if !none {
		return
	}
	m.rstEndLocked()
	if m.rrPhase != 1 {
		m.rrWait.Store(false)
	}
	l606Stat.held.Add(1)
	m.tr.ev("l606: held without a byte, the first sub came: no rescue")
}
