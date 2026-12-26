package engine

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_L676_TXDARK (تنها خارج، بی تغییر سیم، پیش‌فرض روشن از rc15p27): لینکی که تنها ارسالش مرده در خارج هم «تاریک» است.
//
// در قطع تنها خارج->ایران، لینک مرده همچنان از ایران می‌خواند (درخواست‌ها و بازفرست‌های خود ایران). همهٔ نگهبان‌های خارج
// (l477، l478، l480، l596، cs226، l650) سکوت را از واپسین خواندن می‌سنجند، پس لینک را زنده می‌دیدند. ایران زیراتصال تازه را روی مسیر زنده
// می‌آورد، نجات هنگام پیوستن (l477 با nw) رد می‌شد و دیگر کسی نمی‌پرسید؛ پاسخ تا مهلت ۱۰ ثانیه‌ای کاربر روی لینک مرده می‌ماند. l596 حتی
// پاسخ را از یک لینک مرده روی لینک مردهٔ دیگر می‌فرستاد. هرچه ایران زودتر باز کند (PICKPRIO، EARLYLANE) پیوستن بیشتر
// پیش از ساکت شدن لینک می‌افتد: در ردپای kK1305 میانهٔ گشایش درخواست‌های ثانیهٔ نخست ۱٫۷ ثانیه پس از قطع بود (پایه ۲٫۱) و ۴۴ از ۵۱ شکسته هیچ نجاتی در خارج نداشتند.
//
// سند: حلقه‌ای هر l676Tick از سوکت هر لینک TCP_INFO می‌خواند (به ازای لینک، نه اتصال). بستهٔ بی تأیید، bytes_acked بی پیشرفت به
// اندازهٔ max(l676Min، ۳ برابر srtt) و دست‌کم یک RTO (backoff)، یا max(l676Long، ۳ برابر srtt) بی RTO = ارسال مرده. نشان در linkMeter.l664At می‌نشیند (همان که TXMARK در ایران
// می‌گذارد) و marks خواندن‌های پس از واپسین تأیید را نادیده می‌گیرد. پس قاعده‌های آزمودهٔ قطع دوسویه کار می‌کنند: بایت‌های پاسخ که
// هنوز نگه داشته‌ایم به زیراتصال زنده می‌روند، هر کدام یک بار، و گیرنده نسخهٔ دوم را با offset می‌اندازد؛ تأیید دیررس تنها نشان را برمی‌دارد.
// اتصالی که در این میان زیراتصال تازه می‌گیرد یا پاسخ می‌نویسد در فهرست l596 می‌آید تا نشان دیرتر هم آن را ببیند.
// جاروی یک‌ثانیه‌ای هم تکهٔ پاسخ را «رسیده» می‌شمرد و می‌انداخت چون لینک می‌خواند (l613Proof): با کلید سن تکه تا واپسین پیشرفت تأیید شمرده می‌شود.
var l676On atomic.Bool

func init() { l676On.Store(envBoolDefault("HS2_L676_TXDARK", true)) }

const (
	l676Tick = 100 * time.Millisecond
	l676Min  = 400 * time.Millisecond
	l676Long = time.Second            // بی RTO: پس از جهش تأخیر RTO چند ثانیه است و backoff صفر می‌ماند
	l676Susp = 150 * time.Millisecond // ایستی که پیوستن‌ها و پاسخ‌ها را زیر نظر می‌آورد
)

var l676Stat struct {
	marks, clears, watch, late atomic.Uint64
	now, susp                  atomic.Int64
}

func l676LogPart() string {
	s := &l676Stat
	return fmt.Sprintf(" · l676 txdark %v marks %d clears %d now %d watch %d late %d", l676On.Load(), s.marks.Load(), s.clears.Load(), s.now.Load(), s.watch.Load(), s.late.Load())
}

// l676Marked: ارسال این لینک خارج مرده است (تنها با کلید می‌تواند درست باشد؛ l664At ایران کار TXMARK است).
func l676Marked(s *msub, mtr *linkMeter) bool {
	return l676On.Load() && !s.m.iran && mtr != nil && mtr.l664At.Load() != 0
}

// l676St وضع یک لینک میان نوبت‌ها.
type l676St struct {
	seen  bool
	acked uint64
	at    int64 // واپسین پیشرفت تأیید، یا واپسین بار که چیزی بی تأیید نبود
	good  int
	mark  bool
	susp  bool
}

func (s *l676St) step(st tcpStat, now int64) {
	idle := st.unacked == 0
	if idle || !s.seen || st.bytesAcked != s.acked {
		s.seen, s.acked, s.at, s.susp = true, st.bytesAcked, now, false
		// یک تأیید تنها پس از ایست شاید بستهٔ پیش از قطع باشد: دو نوبت پیشرفت، یا هیچ بایت در راه
		if s.good++; idle || s.good >= 2 {
			s.mark = false
		}
		return
	}
	d := time.Duration(now - s.at)
	if d >= l676Min { // l678: دو پیشرفت با فاصلهٔ کمتر از این هم زنده است؛ تأیید دسته‌ای روی RTT ‏۲۰۰ms به بالا هر نوبت نمی‌رسد
		s.good = 0
	}
	r3 := 3 * time.Duration(st.rttUs) * time.Microsecond
	s.susp = st.backoff > 0 && d >= l676Susp || d >= max(l676Min, r3)
	if st.backoff > 0 && d >= max(l676Min, r3) || d >= max(l676Long, r3) {
		s.mark = true
	}
}

var (
	l676Mu   sync.Mutex
	l676Lks  = map[*linkMeter]*l676St{}
	l676Once sync.Once
)

// l676Track: لینک خارج تا بسته شدن done.
func l676Track(mtr *linkMeter, done <-chan struct{}) {
	if !l676On.Load() || mtr.tcp == nil {
		return
	}
	l676Mu.Lock()
	l676Lks[mtr] = &l676St{}
	l676Mu.Unlock()
	l676Once.Do(func() { go l676Loop() })
	go func() {
		<-done
		l676Mu.Lock()
		if s := l676Lks[mtr]; s != nil {
			l676Set(mtr, s, false)
			delete(l676Lks, mtr)
		}
		l676Mu.Unlock()
	}()
}

func l676Loop() {
	last := ctrlNow()
	for range time.Tick(l676Tick) {
		now := ctrlNow()
		l676Pass(now, now-last, func(m *linkMeter) (tcpStat, bool) { return tcpStats(m.tcp) })
		last = now
	}
}

// l676Pass: gap زمان از نوبت پیش؛ تیک دیررس (حلقهٔ گرسنه) ایست لینک شمرده نمی‌شود.
func l676Pass(now, gap int64, read func(*linkMeter) (tcpStat, bool)) {
	l676Mu.Lock()
	defer l676Mu.Unlock()
	late := max(0, gap-2*int64(l676Tick))
	if late > 0 {
		l676Stat.late.Add(1)
	}
	susp := int64(0)
	for mtr, s := range l676Lks {
		st, ok := read(mtr)
		if !ok {
			continue
		}
		if s.at != 0 {
			s.at = min(now, s.at+late)
		}
		s.step(st, now)
		if s.susp || s.mark {
			susp++
		}
		mtr.l676At.Store(s.at)
		mtr.l676Sus.Store(s.susp || s.mark)
		l676Set(mtr, s, s.mark)
	}
	l676Stat.susp.Store(susp)
}

// l676Set (زیر l676Mu).
func l676Set(mtr *linkMeter, s *l676St, on bool) {
	switch old := mtr.l664At.Load(); {
	case on && old == 0:
		mtr.l664At.Store(s.at)
		l676Stat.marks.Add(1)
		l676Stat.now.Add(1)
	case !on && old != 0:
		mtr.l664At.Store(0)
		l676Stat.clears.Add(1)
		l676Stat.now.Add(-1)
	}
}

// l676WatchLocked (پیوستن زیراتصال، و پایان نوشتن کاربر): تا لینک مشکوکی هست اتصال چندزیراتصالی زیر نظر l596 است.
func (m *mConn) l676WatchLocked() {
	if m.iran || l676Stat.susp.Load() == 0 || !l676On.Load() || !m.lite || m.mode != planeLight || m.stN > 0 || m.ended || m.closing || m.sendOff == 0 || len(m.subs) < 2 {
		return
	}
	reg := m.l596Reg
	if m.l596LoneLocked(0); m.l596Reg {
		m.l596Off = 0 // همهٔ بایت‌های مانده، نه تنها از این پس
		if !reg {
			l676Stat.watch.Add(1)
		}
	}
}

// l676SuspLocked: لینک یکی از زیراتصال‌ها ایستاده؛ اتصال تا روشن شدن حکم در فهرست l596 می‌ماند.
func (m *mConn) l676SuspLocked() bool {
	if m.iran || l676Stat.susp.Load() == 0 || !l676On.Load() {
		return false
	}
	for _, s := range m.subs {
		if mtr := dcMeterOf(s); mtr != nil && !s.dead && !s.retired && mtr.l676Sus.Load() {
			return true
		}
	}
	return false
}

// l676ProofAge (l613RdAge): گذشته از واپسین سند تأیید لینک؛ d گذشته از واپسین خواندن.
func l676ProofAge(x *msub, mtr *linkMeter, d time.Duration) time.Duration {
	if x.m.iran || !l676On.Load() {
		return d
	}
	if at := mtr.l676At.Load(); at != 0 {
		return max(d, time.Duration(ctrlNow()-at))
	}
	return d
}
