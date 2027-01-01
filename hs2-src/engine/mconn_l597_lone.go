package engine

import (
	"fmt"
	"io"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// l597: اتصالی که تنها یک زیراتصال دارد. کلیدها از rc15p21 پیش‌فرض روشن (=0 خاموش)، بی تغییر سیم.
//
// HS2_L597_LINKDEAD (هر دو سو): مرگ تنها لینک دیگر پایان اتصال نیست.
//   - اتصال records که زیراتصال نخستش hedge بود rscCap و حلقهٔ بایت ندارد؛
//     rstBaseOKLocked نجات rr156 را رد می‌کرد. اکنون در لحظهٔ مرگ حلقه از تکه‌هایی
//     که طرف هنوز نخوانده ساخته می‌شود (در حالت سالم هیچ هزینه‌ای نیست). پوشش را
//     R رکورد RRST می‌سنجد: اگر چیزی کم باشد پایان همان پایان پیشین است.
//   - اتصال raw با خطای لینک پایان می‌یافت (l587 تنها ۲ ثانیهٔ نخست). اکنون ایران از
//     راه RESCUE می‌رود و خارج منتظر آن می‌ماند.
//   - smux پایان نشست را گاه io.EOF می‌گفت (خواندنی که پس از Session.Close آغاز
//     شود)؛ خواننده آن را نیمه‌بستن طرف می‌گرفت و مقصد پایان درخواست را می‌دید.
//     اکنون خطای لینک است (smux.SessEndErr؛ کلید جدا: HS2_L597_SESSERR،
//     پیش‌فرضش همان LINKDEAD).
//   - لینک در خارج تا ۲۰ ثانیه زودتر از ایران می‌میرد؛ مهلت ۳ ثانیه‌ای rr156 پیش از
//     آگاه شدن ایران تمام می‌شد. خارج l597Hold صبر می‌کند (حداکثر l597HoldCap
//     اتصال)، و زیراتصال ساده‌ای که در این میان برسد خود پرسش RRST را می‌گیرد.
//   - پیوستن اتصال‌های بیکار پخش می‌شود (l597Slot، حداکثر l597Spread)؛ اتصالی که بایت
//     در راه دارد یا کاربرش چیزی بنویسد منتظر نمی‌ماند.
//
// HS2_L597_LONEDARK (ایران): پیام روی تنها زیراتصال و لینک تاریک. نجات‌های کنونی
// پس از ۲ تا ۴ ثانیه می‌رسند (er92، l511) و ارتقای raw روی لینک تاریک بایت‌های پیش
// از مرز را تا پایان تاریکی جا می‌گذارد (l596 BD6). اکنون ۳۰۰ میلی‌ثانیه پس از
// پیام لینک سنجیده می‌شود: اگر خاموش است و نشانی ایران دیگری همین حالا شنیده شده،
// raw به RESCUE می‌رود و records زیراتصال دوم می‌گیرد؛ سقف نرخ l573Take است.
var (
	l597Dead atomic.Bool
	l597Lone atomic.Bool

	l597Hold = 25 * time.Second
)

const (
	l597HoldCap = 20000
	l597Spread  = 10 * time.Second // بلندترین صف؛ بیش از آن: پایان پیشین
	l597PerSec  = 1000
	l597Tries   = 3
	l597Again   = 300 * time.Millisecond
	l597Probe   = 800 * time.Millisecond
	l597First   = 300 * time.Millisecond
	l597Poll    = 100 * time.Millisecond
	l597Until   = 1500 * time.Millisecond
)

func init() {
	l597Dead.Store(envBoolDefault("HS2_L597_LINKDEAD", true))
	l597Lone.Store(envBoolDefault("HS2_L597_LONEDARK", true))
	l597Hold = time.Duration(envIntDef("HS2_L597_HOLD_S", 25)) * time.Second
	smux.SessEndErr.Store(envBoolDefault("HS2_L597_SESSERR", l597Dead.Load()))
}

var (
	l597Holds atomic.Int64
	l597Next  atomic.Int64 // ns: جای آزاد بعدی در صف پیوستن
	l597Stat  struct {
		armed, held, holdFull, joinAsk, ranged      atomic.Uint64
		rawDead, rawSaved, rawLost, spread, hurried atomic.Uint64
		full, acked, tick                           atomic.Uint64
		looks, raw, rec, noAlt                      atomic.Uint64
	}
)

func l597LogPart() string {
	s := &l597Stat
	return fmt.Sprintf(" · l597 linkdead %v armed %d held %d (now %d, full %d) joinask %d ranged %d raw %d saved %d lost %d spread %d hurried %d queue-full %d · lonedark %v looks %d acked %d raw %d tick %d rec %d noalt %d",
		l597Dead.Load(), s.armed.Load(), s.held.Load(), l597Holds.Load(), s.holdFull.Load(), s.joinAsk.Load(), s.ranged.Load(),
		s.rawDead.Load(), s.rawSaved.Load(), s.rawLost.Load(), s.spread.Load(), s.hurried.Load(), s.full.Load(),
		l597Lone.Load(), s.looks.Load(), s.acked.Load(), s.raw.Load(), s.tick.Load(), s.rec.Load(), s.noAlt.Load()) + l88LogPart()
}

// l597State در mConn جاسازی است (زیر m.mu، جز l597At).
type l597State struct {
	l597Urgent bool          // زیراتصال مرده بایت نخوانده داشت
	l597Held   bool          // خارج: در شمار l597Holds
	l597Hurry  chan struct{} // ایران: پیوستن در نوبت است؛ نوشتن کاربر آن را می‌بندد
	l597Raw    chan struct{} // raw: خواننده و نویسنده منتظر نجات‌اند
	l597At     atomic.Int64  // ctrlNow واپسین نگاه LONEDARK
	l597Wr     atomic.Int64  // monoNano واپسین نوشتن raw (تنها ایران)
	l608FinAt  int64         // ctrlNow نیمه‌بستن raw این سو (l608)
	l597Join   bool          // ایران: RESCUE هرگز اتصال تازه نسازد (نقش ۱، نه ۴)
}

// ---- بایت‌های نخوانده ----

// l597TailLocked: پسوند پیوستهٔ [from, sendOff) از تکه‌های subs، نزولی گردآمده.
func (m *mConn) l597TailLocked(subs ...*msub) (from uint64, parts [][]byte) {
	var cs []*mchunk
	for _, s := range subs {
		if s != nil {
			cs = append(cs, subSeqChunks(s)...)
		}
	}
	cs = append(cs, m.orphan...)
	sortChunks(cs)
	from = m.sendOff
	for {
		// تکه‌ای که from را می‌پوشاند و زودتر از همه آغاز می‌شود
		var b *mchunk
		for i := len(cs) - 1; i >= 0; i-- {
			if c := cs[i]; c.kind == mRecData && c.n > 0 && c.off < from && c.off+uint64(c.n) >= from {
				b = c
			}
		}
		if b == nil {
			return from, parts
		}
		parts = append(parts, b.buf[mDataHdr:mDataHdr+int(from-b.off)])
		from = b.off
	}
}

// l597ArmLocked (subGone پیش از رها کردن تکه‌ها اگر مرگ پاک نبود، و
// rstAllDiedLocked): حلقه از تکه‌های نخوانده ساخته می‌شود تا نجات rr155 و rr156
// بتواند اجرا شود؛ هزینه تنها هنگام مرگ لینک است.
func (m *mConn) l597ArmLocked(dead *msub) {
	if !l597Dead.Load() || !rescueRstOn.Load() || dead == nil || m.ended || m.closing || m.handshaking || m.peerFin ||
		m.mode != planeLight || m.stN > 0 || m.rawW.Load() || m.rawR.Load() {
		return
	}
	from, parts := m.l597TailLocked(append([]*msub{dead}, m.subs...)...)
	m.l597Urgent = m.l597Urgent || len(parts) > 0
	m.rkMu.Lock()
	defer m.rkMu.Unlock()
	if m.rscCap && m.rk.on && m.rkEnd == m.sendOff && uint64(m.rk.n) >= m.sendOff-from {
		m.rk.l88Arm = l88Ring.Load() && l543On.Load() // it covers now; it has to until the answer
		return
	}
	m.rrReleaseLocked()
	if !m.rkInit {
		m.rkInit = true
		rrConns.Store(m, struct{}{})
		rrStat.conns.Add(1)
		rescueSweepOnce.Do(func() { go rescueSweeper() })
	}
	m.rk.on, m.rk.rec = true, true
	m.rk.l88ArmWhole(int(m.sendOff - from)) // HS2_L88_UPRING (mconn_l88_reply.go)
	for i := len(parts) - 1; i >= 0; i-- {
		m.rk.add(parts[i])
	}
	m.rk.on = true // add آن را با پر بودن بودجه خاموش می‌کند؛ پوشش با R سنجیده می‌شود
	m.rkEnd = m.sendOff
	m.rscCap = true
	l597Stat.armed.Add(1)
}

// l597RangeLocked (rstResendLocked، حلقه [from, sendOff) را ندارد): از تکه‌های
// نگه‌داشتهٔ زیراتصال‌ها.
func (m *mConn) l597RangeLocked(from uint64) ([]byte, bool) {
	if !l597Dead.Load() {
		return nil, false
	}
	lo, parts := m.l597TailLocked(m.subs...)
	if lo > from {
		return nil, false
	}
	var out []byte
	for i := len(parts) - 1; i >= 0; i-- {
		out = append(out, parts[i]...)
	}
	l597Stat.ranged.Add(1)
	return out[from-lo:], true
}

// ---- خارج: انتظار ----

func l597TakeHold() bool {
	if l597Holds.Add(1) > l597HoldCap {
		l597Holds.Add(-1)
		l597Stat.holdFull.Add(1)
		return false
	}
	l597Stat.held.Add(1)
	return true
}

// l597HoldLocked (rstAllDiedLocked، خارج): مهلت بلندتر.
func (m *mConn) l597HoldLocked() {
	if l597Dead.Load() && !m.l597Held && m.rstTimer != nil && l597TakeHold() {
		m.l597Held = true
		m.rstTimer.Reset(l597Hold)
	}
}

func (m *mConn) l597UnholdLocked() {
	if m.l597Held {
		m.l597Held = false
		l597Holds.Add(-1)
	}
}

// l597JoinLocked (attachWith): ایران از مرگ لینک خبر ندارد و زیراتصالی ساده باز
// کرده است: خارج خود می‌پرسد.
func (m *mConn) l597JoinLocked(s *msub) {
	if !l597Dead.Load() || m.iran || !m.rstHold || m.rstPhase != 1 || !rstPeerOK(s) {
		return
	}
	m.rstHold = false
	m.l597UnholdLocked()
	m.rstTimer.Reset(rstGrace)
	l597Stat.joinAsk.Add(1)
	m.rstAskLocked([]*msub{s})
}

// ---- ایران: پخش پیوستن‌ها ----

// l597Slot: نوبت این پیوستن: l597PerSec در ثانیه، یا یک سیزدهم اتصال‌های باز اگر
// بیشتر است (l573PerSec). مرگ یک لینک کسری از ثانیه صف می‌سازد و مرگ همهٔ لینک‌ها
// (بازآغازی خارج) هرگز از این نرخ نمی‌گذرد. منفی: صف از l597Spread پر است.
func l597Slot() time.Duration {
	gap := int64(time.Second) / l573PerSec(l597PerSec)
	now := monoNano(time.Now())
	for {
		o := l597Next.Load()
		at := max(o, now)
		if at-now > int64(l597Spread) {
			l597Stat.full.Add(1)
			return -1
		}
		if l597Next.CompareAndSwap(o, at+gap) {
			return time.Duration(at - now)
		}
	}
}

// l597DelayLocked: چه اندازه صبر و کانالی که آن را می‌بُرد (صفر: بی‌درنگ؛ منفی: جا نیست).
func (m *mConn) l597DelayLocked() (time.Duration, chan struct{}) {
	d := l597Slot()
	if d < 0 && !m.l597Urgent {
		return d, nil
	}
	if m.l597Urgent || d < time.Millisecond {
		return 0, nil
	}
	l597Stat.spread.Add(1)
	m.l597Hurry = make(chan struct{})
	return d, m.l597Hurry
}

func (m *mConn) l597Sleep(d time.Duration, hurry chan struct{}) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-hurry:
	case <-m.die:
	}
}

// l597HurryLocked: کاربر چیزی نوشت.
func (m *mConn) l597HurryLocked() {
	if m.l597Hurry != nil {
		close(m.l597Hurry)
		m.l597Hurry = nil
		l597Stat.hurried.Add(1)
	}
}

// l597RstJoinLocked (rstJoinStartLocked): پیوستن نقش ۵ در نوبتش، بیرون از نشانی
// لینک‌های مرده. false: راه پیشین.
func (m *mConn) l597RstJoinLocked(avoid []any) bool {
	if !l597Dead.Load() {
		return false
	}
	var d time.Duration
	var hurry chan struct{}
	if m.rstJoins == 1 && len(m.rrLiveSubsLocked()) == 0 {
		if d, hurry = m.l597DelayLocked(); d > 0 {
			m.rstTimer.Reset(rstGrace + d)
		} else if d < 0 {
			m.rstTimer.Reset(time.Millisecond) // rstExpire: پایان پیشین
			m.rstJoining = false
			return true
		}
	}
	gen, left := m.rstGen, append([]any(nil), m.rstLeft...)
	go func() {
		m.l597Sleep(d, hurry)
		m.rstJoin(gen, m.l573OffIP(avoid, left...))
		time.AfterFunc(l597Probe, func() { m.rstProbeFire(gen) }) // پاسخی نیامد: لینک دیگر
	}()
	return true
}

// l597JoinFailedLocked (rstJoin): باز نشد؛ true: دوباره.
func (m *mConn) l597JoinFailedLocked(gen int) bool {
	if !l597Dead.Load() || m.rstJoins >= rstMaxJoins {
		return false
	}
	time.AfterFunc(l597Again, func() { m.rstProbeFire(gen) })
	return true
}

// ---- raw ----

// l597RawDead (readRaw با rmu: reader؛ writeRaw بی قفل): لینک raw با err مرد.
// true: اتصال با records روی لینک دیگری ادامه یافت.
func (m *mConn) l597RawDead(err error, reader bool) bool {
	if !l597Dead.Load() || err == nil || err == io.EOF || isTimeout(err) {
		return false
	}
	m.mu.Lock()
	if m.rscCut.Load() && !m.ended { // نجاتی در کار است
		done := m.rscDone
		m.mu.Unlock()
		l587Wait(done, reader, m)
		return !reader || !m.rawR.Load()
	}
	ch := m.l597Raw
	if ch == nil {
		if !rescueOn.Load() || !m.rscCap || m.rscPhase != 0 || m.raw1 == nil || m.ended || m.closing || !m.rawW.Load() || !m.rawR.Load() ||
			m.handshaking || m.wclosed || m.peerFin || !m.iran && !l597TakeHold() {
			m.mu.Unlock()
			return false
		}
		ch = make(chan struct{})
		m.l597Raw = ch
		l597Stat.rawDead.Add(1)
		m.tr.ev("l597: raw link died (%v): %s", err, map[bool]string{true: "RESCUE", false: "held"}[m.iran])
		if m.iran {
			go m.l597RawIran()
		} else {
			go m.l597RawExit(ch)
		}
	} else if !reader {
		m.l597HurryLocked()
	}
	m.mu.Unlock()
	l587Wait(ch, reader, m)
	return m.rscCut.Load() && (!reader || !m.rawR.Load())
}

// l597Aband: FIN جریان raw پس از نشانهٔ «رها شده»ی hc213 آمد: طرف جریان را بی
// CloseWrite بست (RST کاربرش، یا پایان با خطا). رله این را تنها تا وقتی می‌دید که
// این سو هنوز raw می‌نوشت (goneValid)؛ اگر همان دم نجات یا ارتقایی در کار بود، FIN
// پایان تمیز دادهٔ ناقص شمرده می‌شد (lab P2: بارگذاری 192000 از 200339).
func (m *mConn) l597Aband() bool {
	if !smux.SessEndErr.Load() {
		return false
	}
	a, ok := m.raw1.rw.(peerAbandoner)
	if !ok {
		return false
	}
	select {
	case <-a.PeerAbandoned():
		return true
	default:
		return false
	}
}

func (m *mConn) l597RawWake() {
	m.mu.Lock()
	if m.l597Raw != nil {
		select {
		case <-m.l597Raw:
		default:
			close(m.l597Raw)
		}
	}
	m.mu.Unlock()
}

// l597RawExit: تا RESCUE ایران، پایان اتصال یا l597Hold.
func (m *mConn) l597RawExit(ch chan struct{}) {
	t := time.NewTimer(l597Hold)
	defer t.Stop()
	select {
	case <-ch: // rescueSwitched
	case <-m.die:
	case <-t.C:
	}
	l597Holds.Add(-1)
	m.l597RawDone()
}

func (m *mConn) l597RawDone() {
	if m.rscCut.Load() {
		l597Stat.rawSaved.Add(1)
	} else {
		l597Stat.rawLost.Add(1)
	}
	m.l597RawWake()
}

func (m *mConn) l597RawIran() {
	defer m.l597RawDone()
	m.mu.Lock()
	wr := m.l597Wr.Load()
	m.l597Urgent = wr != 0 && time.Since(monoTime(wr)) < 2*time.Second
	d, hurry := m.l597DelayLocked()
	m.mu.Unlock()
	if d < 0 {
		return
	}
	m.l597Sleep(d, hurry)
	for end, try, quiet := time.Now().Add(l597Hold/2), 0, 0; try < l597Tries && time.Now().Before(end); {
		m.mu.Lock()
		if m.ended || m.closing || m.rscCut.Load() || !m.rawW.Load() || m.handshaking {
			m.mu.Unlock()
			return
		}
		if m.lightOpening { // نجات یا ارتقایی دیگر در حال باز کردن است
			m.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
			continue
		}
		m.lightOpening = true
		// خارجی که اتصال را نمی‌شناسد (بازآغازی، یا سنگ‌قبر l502 که پس از ۳۰ ثانیه
		// می‌رود) نقش ۴ را اتصال تازه می‌گرفت و درخواست بار دوم به مقصد می‌رسید؛
		// l587 به همین سبب مرز سن دارد.
		m.l597Join = time.Since(m.rawBorn) > l587Age
		m.mu.Unlock()
		try++
		gave := m.rescueStart()
		if m.rscCut.Load() {
			if quiet > 0 {
				l88Stat.saved.Add(1)
			}
			return
		}
		if gave && l88Quiet.Load() { // HS2_L88_QUIETLINK (mconn_l88_quietlink.go): nothing was opened, no try used
			try--
			if quiet++; quiet == 1 {
				l88Stat.waited.Add(1)
			}
			time.Sleep(l590Fresh) // the window of l590Heard: no read goes unseen
			continue
		}
		time.Sleep(l597Again)
	}
}

// ---- LONEDARK ----

// l597Sent (ایران، با هر نوشتن روی اتصال تک‌زیراتصال؛ off: آغاز بایت‌ها):
// حداکثر یک نگاه در ثانیه برای هر اتصال.
func (m *mConn) l597Sent(off uint64) {
	nowc := ctrlNow()
	if at := m.l597At.Load(); at != 0 && time.Duration(nowc-at) < time.Second || !m.l597At.CompareAndSwap(at, nowc) {
		return
	}
	time.AfterFunc(l597First, func() { m.l597Look(nowc, off) })
}

// l597BeforeWrite (writeRaw با wmu، پیش از نوشتن): وقتی بافر سوکت لینک تاریک پر است
// خود Write تا مرگ لینک برنمی‌گردد؛ بایت‌ها در حلقه نیستند، ring.last کهنه می‌ماند و
// rescueEligibleLocked آن اتصال بیکار را هرگز نمی‌پذیرفت (lab l597 C1: همهٔ ۱۳
// پیام بی‌پاسخ). پس زمان و نگاه پیش از Write ثبت می‌شوند.
func (m *mConn) l597BeforeWrite() {
	if !m.iran || !m.ring.on {
		return
	}
	now := monoNano(time.Now())
	m.l597Wr.Store(now)
	if l597Lone.Load() {
		m.ring.last.Store(now)
		m.l597Sent(uint64(m.rawSent.Load()))
	}
}

// l597SentLocked (write0، records).
func (m *mConn) l597SentLocked(off uint64) {
	if len(m.subs) == 1 && m.lite && !m.heavy && !m.wantBulk && m.stN == 0 && m.mode == planeLight {
		m.l597Sent(off)
	}
}

func (m *mConn) l597Look(at int64, off uint64) {
	nowc, now := ctrlNow(), time.Now()
	age, poll := time.Duration(nowc-at), l597Poll
	m.mu.Lock()
	raw, hcw := m.rawW.Load(), m.l613HcLocked(at) // HS2_L613_HCWATCH (mconn_l613_hcwatch.go)
	if hcw {
		poll = l613HcNext(age)
	}
	if m.ended || m.closing || m.handshaking || m.peerFin || m.wclosed && !(raw && l608HcOK()) || len(m.subs) != 1 || m.mode != planeLight || m.stN > 0 ||
		age > l597Until && !(hcw && age <= l613HcUntil) {
		m.l613TraceLookLocked("end", at, nowc)
		m.r55.lone(1)
		m.mu.Unlock()
		return
	}
	s, fin := m.subs[0], m.l608FinAt
	key, rw := s.key, s.rw // l677: releaseRaw1 زیر m.mu آن‌ها را عوض می‌کند؛ نگاه‌های بی قفل پایین همین رونوشت را می‌خوانند
	m.mu.Unlock()          // نگاه به لینک قفل LinkManager را می‌گیرد
	l597Stat.looks.Add(1)
	soft := hcw && l620Soft.Load() // HS2_L620_SOFTHC: این نگاه چیزی را نمی‌شکند، پس زودتر
	if soft && !l620Dark(s, key, nowc) || !soft && !l597Dark(s, key, nowc) && (raw || !p55LoneSlow(s, at, nowc)) {
		m.l613TraceLook("notdark", at, nowc)
		m.r55.lone(2)
		if mtr := dcMeterOf(s); mtr == nil || mtr.lastRd.Load() <= at || hcw || !raw && p55LoneOpen(s, at, nowc) {
			m.r55.lone(3)
			if hcw {
				l613HcStat.looks.Add(1)
			}
			time.AfterFunc(poll, func() { m.l597Look(at, off) })
		}
		return
	}
	if !l597AltHeard(s, rw, nowc) {
		l597Stat.noAlt.Add(1)
		m.r55.lone(4)
		time.AfterFunc(poll, func() { m.l597Look(at, off) })
		return
	}
	hc := raw && fin != 0 && (soft || l608FinDark(s, key, nowc, fin)) // HS2_L608_HCRESCUE (mconn_l608_hcrescue.go)
	m.mu.Lock()
	ok := !m.ended && !m.closing && !m.lightOpening && !m.stOpening && !m.handshaking && len(m.subs) == 1 && m.subs[0] == s &&
		!s.dead && !s.retired && !now.Before(m.lightRetryAt) && m.rawW.Load() == raw && (!raw || m.rescueEligibleLocked(now) || m.wclosed && hc && m.l608EligibleLocked(now)) && l573Take(now)
	if !ok {
		m.l613TraceLookLocked("notok", at, nowc)
		m.r55.lone(5)
		m.mu.Unlock()
		time.AfterFunc(poll, func() { m.l597Look(at, off) })
		return
	}
	m.lightOpening = true
	m.r55.lone(6)
	m.tr.ev("l597: lone sub %d silent %v after a send: another link now (raw %v)", s.idx, time.Duration(nowc-at).Round(time.Millisecond), raw)
	if raw {
		m.mu.Unlock()
		l597Stat.raw.Add(1)
		if hc && l620Soft.Load() { // HS2_L620_SOFTHC
			if !m.l620Rescue() {
				return
			}
		} else {
			m.rescueStart()
		}
		if !m.rscCut.Load() {
			time.AfterFunc(poll, func() { m.l597Look(at, off) })
		}
		return
	}
	m.l511At = now
	avoid := l480WithLiveAlways(append([]any{avoidKey(s.key)}, m.deadAvoidLocked()...))
	m.mu.Unlock()
	l597Stat.rec.Add(1)
	m.l511Open(m.l573OffIP(avoid, key))
	m.mu.Lock()
	// l596 تماس‌ها (callOn) را رد می‌کند و rc15f تنها در خارج است: بایت‌های مانده روی
	// لینک تاریک باید همین‌جا روی زیراتصال تازه بروند (lab C5: دو تماس ۴.۸ ثانیه ساکت).
	for _, b := range m.subs {
		if m.l595UpLocked() && m.l596Reg { // بارگذاری: l595 و فهرست l596 بایت‌هایش را می‌دهند، هر کدام یک بار
			break
		}
		if b != s && !b.dead && !b.retired && !b.bulk.Load() && m.mode == planeLight {
			m.b270ResendKeptLocked(s, b, false, time.Now())
			break
		}
	}
	m.l596LoneLocked(off) // اگر زیراتصال تازه هم خاموش بود
	m.mu.Unlock()
}

// l597Dark: لینک نوشته‌ای بی‌پاسخ دارد، چیزی نخوانده و هستهٔ سیستم هم بسته‌ای (حتی
// ACK) از آن نشنیده است. مقصد کندی پشت لینکی آرام پاسخ نمی‌دهد ولی ACK می‌دهد:
// بی این شرط در اجرای سالم O1 ‏۲۲۹ نجات بی‌جا شمرده شد. key: s.key، خوانده‌شده زیر m.mu.
func l597Dark(s *msub, key any, nowc int64) bool {
	if !l596Silent(s, nowc) {
		return false
	}
	if l, ok := key.(Link); ok {
		if ts, ok := linkTCPStatsOf(l); ok && ts.lastAckOK && ts.heardAge() < max(l589Fresh, 2*time.Duration(ts.rttUs)*time.Microsecond) {
			l597Stat.acked.Add(1)
			return false
		}
	}
	return true
}

// l597AltHook: آزمون‌ها جای نگاه به مخزن لینک‌ها می‌گذارند.
var l597AltHook atomic.Pointer[func(*msub) bool]

// l597AltHeard: لینکی از نشانی ایران دیگری همین حالا شنیده شده (پرش همهٔ شبکه یا
// کندی خود پروسه چیزی را جابه‌جا نمی‌کند).
// rw: s.rw، خوانده‌شده زیر m.mu.
func l597AltHeard(s *msub, rw mSub, nowc int64) bool {
	if h := l597AltHook.Load(); h != nil {
		return (*h)(s)
	}
	ms, ok := rw.(*mconnSub)
	mtr := dcMeterOf(s)
	return ok && mtr != nil && ms.edge != nil && ms.edge.lm != nil && ms.edge.lm.l580Alt(pathHost(mtr.path), nowc)
}

// l597TickLocked (rawTick، پیش از ارتقا): لینک خاموش و بایت تازه در راه: RESCUE، نه
// ارتقایی که آن بایت‌ها را روی لینک تاریک جا می‌گذارد.
func (m *mConn) l597TickLocked(now time.Time) (rescue, wait bool) {
	if !l597Lone.Load() || m.raw1 == nil || now.Before(m.lightRetryAt) || !m.rescueEligibleLocked(now) || !m.l619HeldLocked() && !m.l580WroteLocked(m.raw1) || !l597Dark(m.raw1, m.raw1.key, ctrlNow()) {
		return false, false
	}
	if !l573Take(now) {
		return false, true
	}
	if m.l619HeldLocked() {
		l619Stat.rescued.Add(1)
	}
	return true, false
}

// l597TickRun (rawTick، lightOpening روشن، بی قفل).
func (m *mConn) l597TickRun() {
	m.mu.Lock()
	rw := m.raw1.rw
	m.mu.Unlock()
	if l597AltHeard(m.raw1, rw, ctrlNow()) {
		l597Stat.tick.Add(1)
		m.l578Rescue()
		return
	}
	l597Stat.noAlt.Add(1)
	m.mu.Lock()
	m.lightOpening = false
	if !m.ended && !m.closing && m.rawW.Load() {
		m.rawTimer.Reset(l573Poll)
	}
	m.mu.Unlock()
}
