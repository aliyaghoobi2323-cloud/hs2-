package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// l663 HS2_L663_PICKPRIO (تنها ایران، بی تغییر سیم، از rc15p27 پیش‌فرض روشن، =0 خاموش): نجات اتصال تاریک پشت ارتقاهای عادی نمی‌ماند.
//
// l660 (قطع هفت نشانی از هشت): صف گزینش b457 در کل پروسه دو نوبت دارد و به ترتیب ورود است. موج ارتقای عادی به
// زیراتصال دوم (mconn.go، ۳۰۰۰ تا ۵۰۰۰ در صف) نجات‌ها را ثانیه‌ها نگه می‌داشت؛ سقف ۲۵۶ نجات در راه (l478) در تمام
// آن مدت گرفته بود؛ و ارتقای در صف همان اتصال، نجات آن را می‌بست (lightOpening). با کلید:
//   - نجات (b449، l498، l511، l612) دو نوبت جدا هم دارد (l663Lane)، افزون بر نوبت‌های مشترک؛ پس هرگز منتظر عادی
//     نیست، و عادی هم چون نجات در نوبت مشترک به ترتیب ورود می‌ایستد گرسنه نمی‌ماند. تماس مانند پیش از صف معاف است و
//     گشایش نخست نوبت نمی‌خواهد؛
//   - ارتقای عادی وقتی صف عادی‌ها پر است آغاز نمی‌شود و تیک بعدی (یک ثانیه) دوباره می‌پرسد. هر بار رد شدن سقف را برای
//     همان اتصال دو برابر می‌کند (l663Max تا l663Top)، پس آن که بیشتر مانده زودتر می‌رود؛
//   - ارتقایی که در صف است و نجات اتصالش خواسته می‌شود (و سهم سقف نجات را دارد) صف را رها می‌کند و نجات همان دم
//     آغاز می‌شود (l674، l663LeaveLocked)؛
//   - l517Pick فهرست‌هایش را با قفل خواندن و یک بار پیمودن می‌سازد.
//
// l672: همهٔ این‌ها تنها با نشانهٔ قطع (HS2_L668_SIGN)؛ بی آن هر چهار مسیر همان مسیر کلید خاموش است.
var l663On atomic.Bool

func init() { l663On.Store(envBoolDefault("HS2_L663_PICKPRIO", true)) }

const (
	l663Slots = 2
	l663Max   = 64  // صف عادی‌ها برای درخواست تازه
	l663Top   = 256 // و برای آن که دو بار یا بیشتر رد شده
)

var (
	l663Lane = make(chan struct{}, l663Slots)
	l663Norm atomic.Int64 // عادی‌های در صف
	l663Stat struct{ lane, held, yield, resc, peak atomic.Int64 }
)

func l663LogPart() string {
	if !l663On.Load() {
		return ""
	}
	s := &l663Stat
	return fmt.Sprintf(" · l663 pickprio lane %d held %d yield %d resc %d normal %d peak %d", s.lane.Load(), s.held.Load(), s.yield.Load(), s.resc.Load(), l663Norm.Load(), s.peak.Load())
}

// l663Rescue: گشایش‌های m تا فراخوانی تابع بازگشتی از دستهٔ نجات‌اند.
func (m *mConn) l663Rescue() func() {
	m.l663Resc.Add(1)
	return func() { m.l663Resc.Add(-1) }
}

func l663LaneRel() { <-l663Lane }

// l663Wait: گزینشی که در صف b457 نوبت آزاد نیافت. تا نشانهٔ قطع نیست (l668Cut) همهٔ کانال‌های l663 آن nil است و صف
// دقیقا صف بی کلید است؛ نشانه که پیش از ورود یا در میانهٔ انتظار آمد، enter آن را وارد قاعدهٔ l663 می‌کند.
type l663Wait struct {
	m    *mConn
	resc bool
	lane chan struct{}   // نوبت جدای نجات (nil: ندارد)
	drop chan struct{}   // بسته شدنش یعنی صف را رها کن (تنها عادی)
	sign <-chan struct{} // بسته شدنش یعنی نشانهٔ قطع آمد
}

func (e *mconnEdge) l663Queue() (q l663Wait) {
	if e == nil || !l663On.Load() {
		return q
	}
	m := e.b458MC.Load()
	if m == nil || !m.iran {
		return q
	}
	q.m, q.resc = m, m.l663Resc.Load() > 0
	q.sign = *l668Onset.Load() // پیش از l668Cut: نشانه‌ای که از این پس بیاید همین کانال را می‌بندد
	if l668Cut() {
		q.enter()
	}
	return q
}

// enter (بی m.mu): قاعدهٔ l663 از این دم.
func (q *l663Wait) enter() {
	q.sign = nil
	if q.resc {
		q.lane = l663Lane
		return
	}
	n := l663Norm.Add(1)
	for p := l663Stat.peak.Load(); n > p && !l663Stat.peak.CompareAndSwap(p, n); p = l663Stat.peak.Load() {
	}
	q.drop = make(chan struct{})
	q.m.mu.Lock()
	q.m.l663Up = q.drop
	q.m.mu.Unlock()
}

func (q *l663Wait) done() {
	if q.drop == nil {
		return
	}
	l663Norm.Add(-1)
	q.m.mu.Lock()
	if q.m.l663Up == q.drop {
		q.m.l663Up = nil
	}
	q.m.mu.Unlock()
}

// l663DarkLocked (زیر m.mu): همهٔ زیراتصال‌های زنده روی لینک خاموش‌اند (مرز l478).
func l663DarkLocked(live []*msub) bool {
	nowc, n := ctrlNow(), 0
	for _, s := range live {
		if s.dead {
			continue
		}
		if !l478Silent(s, nowc) {
			return false
		}
		n++
	}
	return n > 0
}

// l663HoldLocked (تیک، پیش از ارتقای عادی): صف عادی‌ها پر است، این بار نه.
func (m *mConn) l663HoldLocked(live *msub, now time.Time) bool {
	if !l663On.Load() {
		return false
	}
	if !l668Cut() { // l668 HS2_L668_SIGN (mconn_l668_sign.go): شبکهٔ سالم، مانند کلید خاموش
		m.l663N = 0
		return false
	}
	if l663Norm.Load() < min(int64(l663Max)<<m.l663N, l663Top) || m.rescueWantLocked(live) || l663DarkLocked([]*msub{live}) {
		m.l663N = 0
		return false
	}
	if at := m.b458LatAt.Load(); at != 0 && now.Sub(monoTime(at)) < callRescueTTL {
		return false // تماس: از صف معاف است
	}
	if m.l663N < 2 {
		m.l663N++
	}
	l663Stat.held.Add(1)
	return true
}

// l663TickLocked (تیک lite، پیش از b449): تا ارتقای این اتصال در صف است نگاه ادامه دارد. رها کردن صف کار خود راه‌های
// نجات است (l663LeaveLocked)، نه این‌جا.
//
// l674: پیش از این هر اتصال تاریک همین‌جا صف را رها می‌کرد. نجاتش پشت سقف ۲۵۶ (l478OpenOK) رد می‌شد و همان تیک دوباره
// ارتقای عادی می‌خواست (mconn.go؛ l663HoldLocked اتصال تاریک را نگه نمی‌دارد)، پس نوبتش می‌سوخت و چرخه هر ۲۵۰ تا
// ۱۰۰۰ میلی‌ثانیه تکرار می‌شد: ۴۲۲۳۴ بار در پنج اجرای l672، هم‌زمان با capped تا ۵۲۳۷۹.
func (m *mConn) l663TickLocked(live []*msub) (d time.Duration) {
	if m.l663Up == nil || !m.lightOpening || !l663On.Load() || !l668Cut() {
		return 0
	}
	if l663DarkLocked(live) {
		return mLitePoll // نجاتی که خواستنی است نوبت نزدیک‌تر خودش را دارد (b449DarkFast)
	}
	return b449DarkFast
}

// l663LeaveLocked (راه نجاتی که همهٔ شرط‌هایش برقرار است و تنها ارتقای در صف همین اتصال جلویش است): ارتقا صف را رها
// می‌کند و then(true) در پایان openLight، زیر همان m.mu، نجات را آغاز می‌کند؛ اگر ارتقا در همان دم نوبت گرفته و باز
// شده بود then(false). پس هر رها کردن یک نجات است و هر ایست حداکثر یک بار رها می‌شود. take (nil: ندارد) سهم سقف نجات
// را پیش از رها کردن می‌گیرد؛ نادرست یعنی سهمی نیست و ارتقا جایش را در صف نگه می‌دارد.
func (m *mConn) l663LeaveLocked(now time.Time, take func() bool, then func(ok bool)) bool {
	if m.l663Up == nil || !l663On.Load() || !l668Cut() || !m.lightOpening || m.lightOpenT0.IsZero() || m.lightOpen2 ||
		m.stOpening || now.Before(m.lightRetryAt) || m.l663Then != nil || take != nil && !take() {
		return false
	}
	close(m.l663Up)
	m.l663Up = nil
	m.l663Then = func(ok bool) {
		then(ok)
		if m.lightOpening {
			l663Stat.resc.Add(1)
		}
	}
	l663Stat.yield.Add(1)
	m.tr.ev("l663: rescue wanted, the queued upgrade leaves the pick queue")
	return true
}

// l674Live (زیر m.mu): همان فهرست live تیک.
func (m *mConn) l674Live() []*msub {
	live := make([]*msub, 0, 2)
	for _, s := range m.subs {
		if !s.retired {
			live = append(live, s)
		}
	}
	return live
}

// l674DarkLeaveLocked (b449DarkOpenInnerLocked، نجات خواسته و گشایشی در راه): fast سهم l478 را از پیش می‌گیرد.
func (m *mConn) l674DarkLeaveLocked(fast bool, now time.Time) bool {
	take := l478OpenOK
	if !fast {
		take = nil
	}
	return m.l663LeaveLocked(now, take, func(ok bool) {
		m.l674Resv = fast
		if ok {
			m.b449DarkOpenInnerLocked(m.l674Live(), time.Now())
		}
		if m.l674Resv { // به کار نیامد (داده رسید، اتصال پایان یافت یا ارتقا باز شد)
			m.l674Resv = false
			l478OpenDone()
		}
	})
}

// l674TakeResv: سهمی که پیش از رها کردن صف گرفته شد.
func (m *mConn) l674TakeResv() bool {
	r := m.l674Resv
	m.l674Resv = false
	return r
}

// l663WidenRLocked (m.mu دست‌کم برای خواندن): هر دو فهرست l517WidenNLocked، با یک بار پیمودن.
func (m *LinkManager) l663WidenRLocked(avoid []any, mk *l517DivMark) (wb, wi []any, nb, ni int) {
	var ir, kh []string // هر اتصال یک تا سه زیراتصال دارد
	has := func(l []string, h string) bool {
		for _, x := range l {
			if x == h {
				return true
			}
		}
		return false
	}
	for _, ml := range m.links {
		path := mlPath(ml)
		if path == "" || !avoided(ml.link, mk.keys) {
			continue
		}
		if h := pathHost(path); !has(ir, h) {
			ir = append(ir, h)
		}
		if h := pathPeer(path); h != "" && !has(kh, h) {
			kh = append(kh, h)
		}
	}
	if len(ir) == 0 {
		return nil, nil, 0, 0
	}
	wb = append(make([]any, 0, len(avoid)+len(m.links)), avoid...)
	wi = append(make([]any, 0, len(avoid)+len(m.links)), avoid...)
	for _, ml := range m.links {
		path := mlPath(ml)
		if path == "" {
			continue
		}
		i := has(ir, pathHost(path))
		if !i && !has(kh, pathPeer(path)) {
			continue
		}
		k := avoidKey(ml.link)
		wb, nb = append(wb, k), nb+1
		if i {
			wi, ni = append(wi, k), ni+1
		}
	}
	return wb, wi, nb, ni
}
