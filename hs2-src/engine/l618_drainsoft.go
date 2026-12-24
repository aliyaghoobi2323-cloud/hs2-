package engine

import (
	"fmt"
	"log"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"
)

// l618 HS2_L618_DRAINSOFT (ایران، بی تغییر سیم؛ پیش‌فرض خاموش، ‎=1 روشن؛ HOLD، نگاه VERDICT.txt): پایان نرم تخلیه.
//
// عیب: ZDUDrainEndPace تنها لینک و کاربر خارج را می‌شناسد؛ پروسهٔ کهنهٔ ایران در
// مهلت، همهٔ کاربران مانده را در یک دم با خروج پروسه می‌برید (تولید: ۲۳۴۶ اتصال)؛
// بیکار و فعال با هم، و سوکت‌ها را هسته می‌بست: FIN، حتی برای دانلود نیمه‌کاره.
//
// رفع: مهلت همان می‌ماند (پس حافظهٔ دو پروسه و رد ارتقای بعدی همان است) و درون آن
//   - در پنجرهٔ آخر (HS2_L618_DRAINIDLE_S، پیش‌فرض ۳۰۰ ث، حداکثر نیمی از تخلیه)
//     اتصال‌هایی که l618Quiet بایتی نداشته‌اند، بیکارترین نخست، یکنواخت پخش بسته
//     می‌شوند؛ اتصالی که در این میان فعال شود از صف بیرون می‌رود؛
//   - مانده‌ها (فعال‌ها) در l618Final ثانیهٔ آخر، باز به ترتیب بیکاری، پخش بسته می‌شوند؛
//   - هر بستن RST است مگر آنکه پایان راستین جریان رسیده باشد (قاعدهٔ l603).
//
// هزینه تنها در پروسهٔ کهنه و در حال تخلیه: هر l618Tick یک پیمایش فهرست l603.
//
// HS2_L618_DRAINRST (هر دو سو؛ ‎=0 خاموش): پایان تخلیه نیز مانند توقف l603 است:
// پیش از بستن‌های پایانی و خروج، SO_LINGER صفر روی هر سوکتی که پایان جریانش نرسیده.
// در خارج، بستن کاربر در b468 به‌جای FIN برای جریان ناتمام RST می‌فرستد.
var (
	l618SoftOn     atomic.Bool
	l618DrainRstOn atomic.Bool
	l618Window     = time.Duration(envIntDef("HS2_L618_DRAINIDLE_S", 300)) * time.Second

	l618Quiet = 30 * time.Second // بیکار: این مدت بی بایت در هیچ سو
	l618Tick  = 5 * time.Second
	l618Final = 15 * time.Second
	l618Flush = 500 * time.Millisecond // پس از آخرین بستن: رکوردهای RST به لینک برسند
)

func init() {
	l618SoftOn.Store(envBoolDefault("HS2_L618_DRAINSOFT", false))
	l618DrainRstOn.Store(envBoolDefault("HS2_L618_DRAINRST", true))
}

// l618Drain: حالت پیمایش پروسهٔ کهنه.
type l618Drain struct {
	mu   sync.Mutex
	seen map[*l603End]*l618Seen

	idleClosed, finalClosed, finalActive, reset int
}

type l618Seen struct {
	n    int64     // بایت دو سو در نگاه پیشین
	at   time.Time // آخرین تغییر (یا نخستین نگاه)
	gen  int
	shut bool // بسته شد؛ رله‌اش هنوز از فهرست بیرون نرفته
}

var l618D l618Drain

// l618Iran: این پروسه کاربران ایران را تخلیه می‌کند و کلید روشن است.
func l618Iran() bool { return l618SoftOn.Load() && l603StopOn.Load() && zduExitPeers.Load() == nil }

// l618Close: بستن یک کاربر. رله با خطای خواندن محلی پایان می‌یابد و mConn را abort
// می‌کند، پس سوی دیگر نیز RST می‌بیند.
func (d *l618Drain) close(e *l603End) {
	d.seen[e].shut = true
	e.mark()
	e.mu.Lock()
	if e.rst {
		d.reset++
	}
	e.mu.Unlock()
	if c, ok := e.c.(interface{ Close() error }); ok {
		c.Close()
	}
}

// scan: فهرست کاربران زنده با زمان آخرین بایت، بیکارترین نخست.
func (d *l618Drain) scan(now time.Time) (ends []*l603End, last []time.Time) {
	if d.seen == nil {
		d.seen = map[*l603End]*l618Seen{}
	}
	gen := 0
	for _, s := range d.seen {
		gen = s.gen + 1
		break
	}
	for i := range l603Shards {
		sh := &l603Shards[i]
		sh.mu.Lock()
		for e := sh.head; e != nil; e = e.next {
			if e.up != nil {
				ends = append(ends, e)
			}
		}
		sh.mu.Unlock()
	}
	for _, e := range ends {
		n := e.src.n.Load() + e.up.n.Load()
		s := d.seen[e]
		if s == nil {
			s = &l618Seen{n: n, at: now}
			d.seen[e] = s
		} else if s.n != n {
			s.n, s.at = n, now
		}
		s.gen = gen
	}
	ends = slices.DeleteFunc(ends, func(e *l603End) bool { return d.seen[e].shut })
	for e, s := range d.seen {
		if s.gen != gen {
			delete(d.seen, e)
		}
	}
	sort.SliceStable(ends, func(i, j int) bool { return d.seen[ends[i]].at.Before(d.seen[ends[j]].at) })
	last = make([]time.Time, len(ends))
	for i, e := range ends {
		last[i] = d.seen[e].at
	}
	return ends, last
}

// l618Share: چند تا از n بیکار در این گام، تا همه در left بسته شوند.
func l618Share(n int, tick, left time.Duration) int {
	if n <= 0 || left <= tick {
		return n
	}
	return int((int64(n)*int64(tick) + int64(left) - 1) / int64(left))
}

// ZDUSoftDrain: پروسهٔ کهنهٔ ایران از آغاز تخلیه تا deadline (در goroutine خود).
func ZDUSoftDrain(deadline time.Time, now func() time.Time, sleep func(time.Duration)) {
	if !zduOn.Load() || !zduDraining.Load() || !l618Iran() {
		return
	}
	d := &l618D
	start := now()
	w := min(l618Window, deadline.Sub(start)/2)
	end := deadline.Add(-l618Final - 2*zduSoftLead)
	begin := end.Add(-w)
	if w > 0 {
		log.Printf("l618 drainsoft: connections idle for %v close spread over %v from %s, the rest in the last %v", l618Quiet, w.Round(time.Second), begin.UTC().Format("15:04:05"), l618Final)
	}
	for t := now(); t.Before(end); t = now() {
		d.mu.Lock()
		ends, last := d.scan(t)
		k, span := 0, min(l618Tick, end.Sub(t))
		if w > 0 && !t.Before(begin) {
			for k < len(ends) && t.Sub(last[k]) >= l618Quiet {
				k++
			}
			k = l618Share(k, l618Tick, end.Sub(t))
		}
		for i := 0; i < k; i++ {
			n0 := d.seen[ends[i]].n
			if ends[i].src.n.Load()+ends[i].up.n.Load() != n0 { // همین دم فعال شد
				sleep(span / time.Duration(k))
				continue
			}
			d.close(ends[i])
			d.idleClosed++
			sleep(span / time.Duration(k))
		}
		d.mu.Unlock()
		if rest := l618Tick - now().Sub(t); rest > 0 {
			sleep(rest)
		}
	}
}

// zduSoftLead: دورهٔ حلقهٔ تخلیهٔ cmd/hs2 (zduDrainPeriod)؛ بستن پایانی یک دوره زودتر آغاز می‌شود.
const zduSoftLead = 2 * time.Second

// l618FinalPace: مانده‌ها، بیکارترین نخست، پخش در l618Final.
func l618FinalPace(sleep func(time.Duration)) (users int) {
	d := &l618D
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	ends, last := d.scan(now)
	const step = 50 * time.Millisecond
	t0 := now
	for i, e := range ends {
		if now.Sub(last[i]) < l618Quiet {
			d.finalActive++
		}
		d.close(e)
		d.finalClosed++
		// بدهکار به ساعت، نه به شمار خواب‌ها: کار بستن از خواب کم می‌شود
		if due := time.Duration(int64(l618Final) * int64(i+1) / int64(len(ends))); due-time.Since(t0) >= step {
			sleep(due - time.Since(t0))
		}
	}
	if len(ends) > 0 {
		sleep(l618Flush)
	}
	log.Printf("l618 drainsoft: closed %d idle connections before the end, %d at the end over %v (%d of them active within %v); %d with RST, %d complete ones with FIN",
		d.idleClosed, d.finalClosed, time.Since(t0).Round(time.Millisecond), d.finalActive, l618Quiet, d.reset, d.idleClosed+d.finalClosed-d.reset)
	return len(ends)
}

// ZDUDrainExit: پیش از خروج پروسهٔ کهنه ("" خاموش یا بی کار).
func ZDUDrainExit() string {
	if !l618DrainRstOn.Load() || !zduDraining.Load() {
		return ""
	}
	s := L603Stop()
	if s == "" {
		return ""
	}
	return fmt.Sprintf("l618 drain end: %s", s)
}

// l618Kill (خارج، b468): پایان کاربر در تخلیه. جریانی که به کاربر تمام نشده RST
// می‌گیرد، نه FIN؛ آن که پایانش نوشته شده مانند پیش بسته می‌شود.
func (m *mConn) l618Kill() {
	if l618DrainRstOn.Load() && zduDraining.Load() {
		m.mu.Lock()
		whole := m.wclosed
		m.mu.Unlock()
		if !whole {
			m.abort()
		}
	}
	m.Close()
}
