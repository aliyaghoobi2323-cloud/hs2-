package engine

import (
	"context"
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l666 HS2_L666_EARLYLANE (تنها ایران، بی تغییر سیم، از rc15p27 پیش‌فرض روشن، =0 خاموش؛ تنها همراه HS2_L663_PICKPRIO): نجات زود با پر بودن
// نوبت گزینش دور انداخته نمی‌شود.
//
// نجات پیش از نخستین بایت (l501، l502، l499) نقش hedge دارد و openNoLock آن را مانند hedge معمول وقتی هر دو نوبت
// b457 پر است بی انتظار رد می‌کند (HS2_RC15_HEDGE_NOWAIT)؛ l662: نیمی از پروب‌های کند هنگام قطع همین‌ها بودند و
// بیشترشان در لحظهٔ رد شدن حتی صفی جلوی خود نداشتند. با کلید، این گشایش‌ها (l666Mark) نوبت مشترک یا نوبت جدای نجات
// (l663Lane) را می‌گیرند، هر کدام زودتر آزاد شد، با انتظار حداکثر l666Wait. پس از آن مانند امروز رد می‌شود و نجات
// b449 (حدود ۱٫۲ ثانیه پس از آغاز) سر جایش است. hedge معمول، هر بار یک نجات برای هر اتصال و سقف‌های l478 عوض نمی‌شوند؛
// منتظران این‌جا هم خودشان کران دارند (l666Max) و پروسهٔ در حال تخلیه (ZDU) منتظر نمی‌ماند.
var l666On atomic.Bool

func init() { l666On.Store(envBoolDefault("HS2_L666_EARLYLANE", true)) }

const (
	l666Wait = 500 * time.Millisecond
	l666Max  = 256 // برابر l478Global
)

var l666Stat struct {
	asked, shared, lane, expired, full atomic.Int64
	waiting                            atomic.Int64
}

func l666LogPart() string {
	if !l666On.Load() {
		return ""
	}
	s := &l666Stat
	return fmt.Sprintf(" · l666 earlylane asked %d shared %d lane %d expired %d full %d", s.asked.Load(), s.shared.Load(), s.lane.Load(), s.expired.Load(), s.full.Load())
}

// l666Mark (در فهرست avoid): این گشایشِ نقش hedge نجات اتصالی است که هنوز هیچ نگرفته، نه hedge معمول.
type l666Mark struct{}

// l666MarkAvoid (زیر m.mu): avoid با نشان، اگر کلید روشن است.
func (m *mConn) l666MarkAvoid(avoid []any) []any {
	if !m.iran || !l666On.Load() || !l663On.Load() {
		return avoid
	}
	if !l668Cut() { // l668 HS2_L668_SIGN: شبکهٔ سالم، مانند کلید خاموش
		return avoid
	}
	return append(avoid, l666Mark{})
}

func takeL666Mark(avoid []any) ([]any, bool) {
	for i, a := range avoid {
		if _, ok := a.(l666Mark); ok {
			return append(avoid[:i:i], avoid[i+1:]...), !ZDUDraining()
		}
	}
	return avoid, false
}

// l666Acquire (openNoLock، بی قفل): نوبتی برای نجات زود. ok نادرست: در این مدت نوبتی نبود، گشایش رد می‌شود.
func l666Acquire(ctx context.Context) (rel func(), ok bool) {
	st := &l666Stat
	st.asked.Add(1)
	if rel, ok = b457PickTry(); ok {
		st.shared.Add(1)
		return rel, true
	}
	if st.waiting.Add(1) > l666Max {
		st.waiting.Add(-1)
		st.full.Add(1)
		return nil, false
	}
	defer st.waiting.Add(-1)
	c := *b457PickCap.Load() // b457PickTry با سقف خاموش همیشه می‌گذرد؛ سقف تنها در آغاز و آزمون عوض می‌شود
	var done <-chan struct{}
	if ctx != nil {
		done = ctx.Done()
	}
	t := time.NewTimer(l666Wait)
	defer t.Stop()
	select {
	case c <- struct{}{}:
		st.shared.Add(1)
		return func() { <-c }, true
	case l663Lane <- struct{}{}:
		st.lane.Add(1)
		return l663LaneRel, true
	case <-done:
	case <-t.C:
		st.expired.Add(1)
	}
	return nil, false
}

// l666KeysLoop: یک سطر برای کلیدهای تازهٔ rc15p27 هر ۱۰ ثانیه اگر شمارنده‌ای تکان خورده باشد (تنها با کلید روشن).
// l675: کلیدها پیش‌فرض روشن‌اند، پس حلقه در هر اجرای برنامه (منو هم) هست؛ تا تونلی آغاز نشده چیزی نمی‌نویسد.
var l675Up atomic.Bool // RunIran یا RunKharej آغاز شد

func init() {
	if l650On.Load() || l655On.Load() || l663On.Load() || l666On.Load() || l664Tx.Load() || l677On.Load() || l676On.Load() {
		go l666KeysLoop()
	}
}

func l666KeysLoop() {
	last := ""
	for range time.Tick(10 * time.Second) {
		if !l675Up.Load() {
			continue
		}
		if s := l663LogPart() + l666LogPart() + l668LogPart() + l655LogPart() + l650LogPart() + l664LogPart() + l677LogPart() + l676LogPart() + splitHalfLogPart() + l102LogPart(); s != last {
			last = s
			log.Printf("rc15p27 keys:%s", s)
		}
	}
}
