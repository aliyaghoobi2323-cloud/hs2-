package engine

import (
	"context"
	"fmt"
	"log"
	"net"
	"sync/atomic"
	"time"
)

// HS2_L655_TXSTUCK (از rc15p27 پیش‌فرض روشن، =0 خاموش؛ سوی انتخاب‌کنندهٔ لینک، ایران؛ بی تغییر سیم).
//
// پس از قطع ۲۰ ثانیه‌ای، تأیید دیررس یک بستهٔ پیش از قطع نمونهٔ RTT حدود ۲۲ ثانیه می‌سازد: RTO ‏۲۲ ثانیه،
// backoff صفر، cwnd ‏۴ و صدها بستهٔ بی‌تأیید. لینک داده می‌گیرد ولی تا ۲۲ ثانیه چیزی نمی‌فرستد. نشان‌های موجود
// این حالت را نمی‌بینند:
//   - l480، b399، l590 و l502 خاموشی دریافت را می‌سنجند؛
//   - l488 (FRESHBACK) برای همین ساخته شد، ولی با «backoff صفر و نه Loss» پاک می‌شود؛
//   - l499 (پینگ بی‌پاسخ ۱ ثانیه) تا پینگ بعدی کور است: پینگ کهنه پاسخ گرفته و بعدی ۳ تا ۱۵ ثانیه دیگر است.
//
// یک حلقه هر l655Tick از سوکت هر لینک یک TCP_INFO می‌خواند (نه به ازای اتصال). لینک «ارسال‌ایستاده» است
// وقتی بستهٔ بی‌تأیید دارد، bytes_acked پیش نمی‌رود و RTO بلند است:
//
//	ایست ≥ max(l655Slow، ۳ برابر min_rtt) با RTO ≥ l655RTO، یا ایست ≥ max(l655Fast، ۳ برابر min_rtt) با RTO ≥ l655RTOLong
//
// اتلاف ۴٪ عادی: RTO دو ثانیه‌ای سه باخت پیاپی همان بازفرستی می‌خواهد، و با هر تأیید ایست صفر می‌شود.
// پاک شدن: دو نوبت پیاپی با پیشرفت، یا هیچ بستهٔ بی‌تأیید.
//
// با نشان: لینک در همهٔ انتخاب‌ها پس از دیگران است (steerCutNewLocked، l488Avoid، l480LiveAvoid)؛ مقصد
// جابه‌جایی l576 نمی‌شود؛ گشایشی که در مرحلهٔ SYN پشت آن مانده، نخستین زیراتصال هم، رها و روی لینک زنده تکرار
// می‌شود (نخستین تنها با HS2_L627_FIRSTWAIT یا HS2_L662_HEARDMARK؛ l627FirstOK، l576Open: سرآیند نرفته، پس مقصد دو بار باز نمی‌شود)؛ l502 آن را بیمار می‌شمارد. نبودن
// لینک بهتر انتخاب را عوض نمی‌کند.
//
// جایگزینی: لینک نشان‌داری که می‌شنود (مسیر برگشته) و l655Hold پیوسته می‌شنود و نمی‌فرستد با RTO ≥ l655RTOLong، degraded می‌شود و
// خارج جایگزین می‌فرستد؛ حداکثر یک شانزدهم لینک‌ها هم‌زمان و در هر l655Win (l659: پس از بازگشت مسیر پهن طوفان تعویض نشود). هیچ اتصالی بسته نمی‌شود: با پاک شدن نشان لینک
// تنها retiring می‌ماند، مانند پایان probation.
var l655On atomic.Bool

func init() { l655On.Store(envBoolDefault("HS2_L655_TXSTUCK", true)) }

// HS2_L662_HEARDMARK (از rc15p27 پیش‌فرض روشن، =0 خاموش؛ تنها با HS2_L655_TXSTUCK): نشان تنها برای لینکی که پس از ایستادن تأیید هم
// چیزی خوانده است (مسیر برگشته یا یک‌سویه بسته). هنگام قطع، خواندن و تأیید با هم می‌ایستند و قاعده‌های خاموشی
// همان لینک را می‌بینند؛ نشان آن‌جا تنها انتخاب را برای صدها لینک عوض می‌کرد و گشایش‌ها را دو برابر جابه‌جا.
// گشایش نخست هم تنها از لینک نشان‌دار جابه‌جا می‌شود (l662FirstMark)، نه از لینک تنها خاموش (آن HS2_L627_FIRSTWAIT است).
var l662Heard atomic.Bool

func init() { l662Heard.Store(envBoolDefault("HS2_L662_HEARDMARK", true)) }

const l662After = 300 * time.Millisecond // خواندنی این اندازه پس از واپسین پیشرفت تأیید: بیش از تاخیر واپسین بسته‌های پیش از قطع

func l662FirstMark() bool { return l662Heard.Load() && l655On.Load() }

// l662Mark: نشان s با کلید، وقتی s.step ایست را دیده است.
func (s *l655St) l662Mark(rd int64, heard bool) bool {
	return !l662Heard.Load() || heard && time.Duration(rd-s.progAt) >= l662After
}

const (
	l655Tick    = 200 * time.Millisecond
	l655Slow    = 600 * time.Millisecond
	l655Fast    = 200 * time.Millisecond
	l655RTO     = 2 * time.Second
	l655RTOLong = 5 * time.Second
	l655Hold    = 2 * time.Second
	l655HeardIn = 1500 * time.Millisecond
	l655Win     = 10 * time.Second
	// l671: لینکی که پس از تعویض به خدمت برگشت تا این اندازه دوباره خواسته نمی‌شود (l667: ۹ لینک از ۹۱، ۱۱ ثانیه پس از بازگشت). نشانش
	// همچنان گذاشته می‌شود، پس کاربر تازه روی آن نمی‌رود.
	l655Rest = 30 * time.Second
)

var l655Stat struct {
	marked, cleared atomic.Uint64
	now             atomic.Int64  // اکنون نشان‌دار
	heard           atomic.Uint64 // نشان‌دارشده در حالی که لینک می‌شنید
	first           atomic.Uint64 // نخستین انتخابی که از لینک نشان‌دار برداشته شد
	firstNo         atomic.Uint64 // لینک دیگری نبود
	open            atomic.Uint64 // گشایش‌هایی که نشان، نه خاموشی، گیرکرده شمرد (هر نگاه)
	early           atomic.Uint64 // نگاه‌های l502 که با نشان بیمار شمرده شد
	replaced, back  atomic.Uint64 // جایگزین خواسته شد؛ پس از آن نشان پاک شد
	capped          atomic.Uint64
	rest            atomic.Uint64 // l671: لینک برگشته‌ای که در l655Rest دوباره خواسته نشد
	// l659: نخستین زیراتصالی که l576Open جابه‌جا کرد: لینکش نشان داشت، یا تنها خاموش بود (سهم HS2_L627_FIRSTWAIT)
	fMark, fSil atomic.Uint64
	quiet       atomic.Uint64 // l662: نگاه‌هایی که لینک ایستاده بود ولی نشان نگرفت، چون نمی‌شنید
}

func l655LogPart() string {
	s := &l655Stat
	return fmt.Sprintf(" | l655 txstuck %v marked %d heard %d cleared %d now %d first %d firstno %d open %d early %d replaced %d back %d capped %d fmark %d fsil %d heardmark %v quiet %d rest %d ackdst %d", l655On.Load(),
		s.marked.Load(), s.heard.Load(), s.cleared.Load(), s.now.Load(), s.first.Load(), s.firstNo.Load(), s.open.Load(), s.early.Load(),
		s.replaced.Load(), s.back.Load(), s.capped.Load(), s.fMark.Load(), s.fSil.Load(), l662Heard.Load(), s.quiet.Load(), s.rest.Load(), l627Stat.ackSkip.Load())
}

// l655Stuck: تنها با کلید روشن می‌تواند درست باشد (نشان را تنها حلقه می‌گذارد).
// یا لینک درون حامل UDP مرده (lb_touwarm.go، تنها با via و HS2_TOU_KICK).
func l655Stuck(mtr *linkMeter) bool {
	return mtr != nil && (mtr.l655Tx.Load() || mtr.touDead.Load() || mtr.halfDead.Load())
}

// l655St وضع یک لینک در حلقه.
type l655St struct {
	seen   bool
	at     int64 // نوبت پیشین (l627Ack)
	acked  uint64
	progAt int64 // واپسین پیشرفت تأیید، یا واپسین بار که چیزی بی‌تأیید نبود
	good   int   // نوبت‌های پیاپی با پیشرفت
	stuck  bool
	since  int64
	hear   int64 // نشان‌دار و شنوا، پیوسته از این لحظه (۰: نه)
	repl   bool
	backAt int64 // l671: واپسین بازگشت به خدمت پس از تعویض (۰: هرگز)
	rested bool  // l671: این نشان یک بار در شمارندهٔ rest آمد
	l665   l665St
}

// step: یک نمونه؛ وضع تازهٔ نشان.
func (s *l655St) step(st tcpStat, now int64) bool {
	idle := st.unacked == 0
	prog := !s.seen || st.bytesAcked != s.acked
	s.seen, s.acked = true, st.bytesAcked
	if idle || prog {
		s.progAt = now
		s.good++
		if s.stuck && (idle || s.good >= 2) {
			s.stuck = false
		}
		return s.stuck
	}
	s.good = 0
	if s.stuck {
		return true
	}
	stall, rto := time.Duration(now-s.progAt), time.Duration(st.rtoUs)*time.Microsecond
	r3 := 3 * time.Duration(st.minRttUs) * time.Microsecond
	if rto >= l655RTO && stall >= max(l655Slow, r3) || rto >= l655RTOLong && stall >= max(l655Fast, r3) {
		s.stuck, s.since = true, now
	}
	return s.stuck
}

// l655Loop (Run): تا پایان ctx.
func (m *LinkManager) l655Loop(ctx context.Context) {
	t := time.NewTicker(l655Tick)
	defer t.Stop()
	sts := map[*managedLink]*l655St{}
	defer func() {
		for ml, s := range sts {
			l655Set(ml, s, false)
		}
	}()
	for n := 0; ; {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		m.l655Pass(sts, ctrlNow(), linkTCPStatsOf)
		if n++; n%l665Every == 0 {
			log.Print(l665Line(len(sts)))
		}
	}
}

func l655Set(ml *managedLink, s *l655St, on bool) {
	if ml.mtr.l655Tx.Swap(on) == on {
		return
	}
	if on {
		l655Stat.marked.Add(1)
		l655Stat.now.Add(1)
	} else {
		l655Stat.cleared.Add(1)
		l655Stat.now.Add(-1)
	}
}

func (m *LinkManager) l655Pass(sts map[*managedLink]*l655St, now int64, read func(Link) (tcpStat, bool)) {
	m.mu.RLock()
	mls := make([]*managedLink, 0, len(m.links))
	for _, ml := range m.links {
		if ml.mtr != nil && ml.aliveCheap() {
			mls = append(mls, ml)
		}
	}
	m.mu.RUnlock()
	live := make(map[*managedLink]bool, len(mls))
	edge := false
	var repl, back []*managedLink
	for _, ml := range mls {
		st, ok := read(ml.link)
		if !ok {
			continue
		}
		live[ml] = true
		s := sts[ml]
		if s == nil {
			s = &l655St{}
			sts[ml] = s
		}
		if s.seen && st.bytesAcked != s.acked {
			ml.mtr.l627Ack.Store(s.at) // کران پایین لحظهٔ تأیید
		}
		s.at = now
		was := ml.mtr.l655Tx.Load()
		rd := ml.mtr.lastRd.Load()
		heard := rd != 0 && time.Duration(now-rd) < l655HeardIn
		on := s.step(st, now)
		if on && !s.l662Mark(rd, heard) {
			on = false
			if !was {
				l655Stat.quiet.Add(1)
			}
		}
		if l665MarkLog {
			s.l665.note(ml, s, st, now, rd, was, on)
		}
		if on != was {
			edge = true
			l655Set(ml, s, on)
			if on && heard {
				l655Stat.heard.Add(1)
			}
		}
		if !on || !heard {
			s.hear = 0
		} else if s.hear == 0 {
			s.hear = now
		}
		switch {
		case s.repl && !on:
			s.repl, s.backAt, s.rested = false, now, false
			back = append(back, ml)
		case s.repl:
		case s.hear != 0 && time.Duration(now-s.hear) >= l655Hold && time.Duration(st.rtoUs)*time.Microsecond >= l655RTOLong:
			if s.backAt != 0 && time.Duration(now-s.backAt) < l655Rest {
				if !s.rested {
					s.rested = true
					l655Stat.rest.Add(1)
				}
				break
			}
			repl = append(repl, ml)
		}
	}
	for ml, s := range sts {
		if !live[ml] {
			l655Set(ml, s, false)
			delete(sts, ml)
		}
	}
	if !edge && len(repl) == 0 {
		return
	}
	var logs []string
	m.mu.Lock()
	m.b327Bump() // کلید انتخاب این لینک‌ها عوض شد
	for _, ml := range back {
		if !ml.degraded || ml.stuck { // قاعدهٔ دیگری آن را برداشته است
			continue
		}
		l655Stat.back.Add(1)
		ml.degraded, ml.draining, ml.drainNoted, ml.drainReplace = false, false, false, false
		ml.retiring, ml.retireSince, ml.healStreak = true, m.now(), 0
	}
	if now-m.l655WinAt >= int64(l655Win) {
		m.l655WinAt, m.l655WinN = now, 0
	}
	// l667: سقف مشترک با نگهبان‌های health (loss، stuck): هر لینکی که اکنون در حال تعویض است شمرده می‌شود، هر که خواسته باشد
	nrepl := 0
	for _, ml := range mls {
		if ml.degraded || ml.draining {
			nrepl++
		}
	}
	for _, ml := range repl {
		if ml.degraded || ml.draining || ml.retiring || ml.suspect || ml.zduOld {
			continue
		}
		if lim := l655Limit(len(mls)); nrepl >= lim || m.l655WinN >= lim {
			l655Stat.capped.Add(1)
			continue
		}
		nrepl++
		m.l655WinN++
		sts[ml].repl = true
		ml.degraded = true
		l655Stat.replaced.Add(1)
		logs = append(logs, fmt.Sprintf("l655: link %d (%s) hears but sends nothing for %s: replaced, its connections stay", ml.id, mlPath(ml), time.Duration(now-sts[ml].since).Round(time.Millisecond)))
	}
	m.mu.Unlock()
	for _, s := range logs {
		m.log("%s", s)
	}
}

// l655FirstPick (pickFirstLite، پس از همهٔ گام‌ها): l526 و دیگران شاید به لینک نشان‌دار برگشته باشند.
func (e *mconnEdge) l655FirstPick(l Link, rel func()) (Link, func()) {
	if !l655Stuck(linkMeterOf(l)) {
		return l, rel
	}
	skip := append([]Link(nil), e.failed...)
	nowc := ctrlNow()
	e.lm.mu.RLock()
	for _, ml := range e.lm.links {
		if l655Stuck(ml.mtr) || b399Stalled(ml) || l488Avoid(ml.mtr, nowc) {
			skip = append(skip, ml.link)
		}
	}
	e.lm.mu.RUnlock()
	if ol, orel, ok := e.lm.pickSkip(skip); ok {
		rel()
		l655Stat.first.Add(1)
		return ol, orel
	}
	l655Stat.firstNo.Add(1)
	return l, rel
}

// l655Watch (تنها با HS2_MCONN_TRACE و درگاه ردپا): گشایش نخستی که از یک ثانیه گذشت، با نام لینک و وضع سوکت.
// تابع بازگشتی در پایان گشایش صدا زده می‌شود.
func (e *mconnEdge) l655Watch(l Link) func(Link, bool) {
	if !mtraceOn || !mtracePorts[int(e.port)] {
		return func(Link, bool) {}
	}
	t0 := time.Now()
	st0, _ := linkTCPStatsOf(l)
	tm := time.AfterFunc(time.Second, func() { log.Printf("l655 slowfirst id=%x at 1s %s", e.id, l655Desc(l, st0.bytesAcked)+e.l627Try()) })
	return func(to Link, ok bool) {
		if tm.Stop() {
			return
		}
		moved := ""
		if to != nil && to != l {
			moved = " moved to " + l655Name(to)
		}
		log.Printf("l655 slowfirst id=%x end ok=%v after %dms%s %s", e.id, ok, time.Since(t0).Milliseconds(), moved, l655Desc(l, st0.bytesAcked)+e.l627Try())
	}
}

func l655Name(l Link) string {
	var tc *net.TCPConn
	if mtr := linkMeterOf(l); mtr != nil {
		tc = mtr.l488Tcp
	}
	if tc == nil {
		return "?"
	}
	return fmt.Sprintf("%v>%v", tc.LocalAddr(), tc.RemoteAddr())
}

func l655Desc(l Link, acked0 uint64) string {
	st, _ := linkTCPStatsOf(l)
	mtr := linkMeterOf(l)
	rd := int64(-1)
	if mtr != nil {
		rd = (ctrlNow() - mtr.lastRd.Load()) / 1e6
	}
	return fmt.Sprintf("link %s read=%dms acked+%d rto=%dms backoff=%d ca=%d unacked=%d notsent=%d rtt=%dms minrtt=%dms lastack=%dms ctrlwait=%dms mark=%v l488=%v mrtt=%dms", l655Name(l), rd,
		st.bytesAcked-acked0, st.rtoUs/1000, st.backoff, st.caState, st.unacked, st.notsent, st.rttUs/1000, st.minRttUs/1000,
		st.lastAck.Milliseconds(), ctrlWaitOf(mtr).Milliseconds(), l655Stuck(mtr), mtr != nil && mtr.l488Rec.Load() != 0, l98MeterRtt(mtr).Milliseconds())
}
