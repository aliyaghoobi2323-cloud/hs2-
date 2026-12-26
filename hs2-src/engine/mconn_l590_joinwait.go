package engine

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// l590 (rc15p19). دو کلید، هر دو تنها سوی ایران و بی تغییر سیم.
//
// HS2_L590_JOINWAIT (پیش‌فرض روشن از rc15p19): پیوستن روی پیوند خاموش رها و تکرار می‌شود.
// OpenStream و نوشتن سرآیند پشت نویسندهٔ پیوند می‌مانند. وقتی پربارترین نشانی
// ایران یک‌باره خاموش شود بافر سوکت پر است، نویسنده برنمی‌گردد و پیوستن تا مرگ
// پیوند (حدود ۲۰ ثانیه) می‌ماند؛ lightOpening هم روشن است و نجات و ارتقا منتظرند.
// سازوکار همان l576 است (رها کردن در مرحلهٔ SYN بی سرآیند، پیوستن سادهٔ دیررس
// یدک می‌شود، حداکثر l576Moves تکرار، سقف نرخ l576Take)، با چهار تفاوت:
//   - اگر نشان‌های گزینش (l590NoWish) پیوندی نگذارند، بی آن‌ها گزیده می‌شود؛
//   - hedge هم زیر پوشش است (در آزمایشگاه همهٔ باز کردن‌های ۲۰ ثانیه‌ای از آن
//     بودند)؛ چون مقصد را باز می‌کند تنها در مرحلهٔ SYN رها می‌شود؛
//   - مهلت max(300ms, 3×srtt) است، نه 600ms؛
//   - اگر هیچ نشانی دیگری پیوند شنیده‌شده ندارد، پیوند دیگری از همان نشانی که
//     همین حالا (l590Fresh) خوانده شده پذیرفته است.
//
// جابه‌جایی پیش از باز کردن عمدا نیست: پیوند بیکاری که واپسین نوشتنش پاسخ
// نمی‌خواست از پیوند خاموش جدا نمی‌شود (۶ تا ۱۴ جابه‌جایی بی‌مورد در آغاز بار سالم).
//
// goroutine باز کردن رهاشده تا بازگشت نویسنده یا مرگ پیوند می‌ماند، پس شمارشان
// به پیوستن‌های آن چند ثانیه کران‌دار است (linger).
//
// HS2_L590_ONEIP (پیش‌فرض روشن): نجات در تونل تک‌نشانی. نشان‌های نجات همهٔ
// مسیر یا نشانی را کنار می‌گذارند؛ با یک نشانی ایران چیزی نمی‌ماند، open تا
// mconnNextWait صبر می‌کند و شکست می‌خورد. با کلید، وقتی پیوند زنده‌ای از نشانی
// ایران دیگری نیست، پیوند شنیده‌شدهٔ دیگری (اول از نشانی خارج دیگر) برداشته
// می‌شود و اگر نیست نجات بی انتظار رها می‌شود.
// HS2_L590_ONEIP=2 (آزمایشگاه): تنها رها کردن بی‌درنگ.
var (
	l590Join  atomic.Bool
	l590OneIP atomic.Int32
)

const (
	l590Min   = 300 * time.Millisecond
	l590Fresh = 200 * time.Millisecond
)

func init() {
	l590Join.Store(envBoolDefault("HS2_L590_JOINWAIT", true))
	l590OneIP.Store(int32(envIntDefZero("HS2_L590_ONEIP", 1)))
}

var l590Stat struct {
	same   atomic.Uint64 // جابه‌جایی به پیوند دیگری از همان نشانی
	linger atomic.Int64  // باز کردن‌های رهاشده که هنوز برنگشته‌اند
	one    atomic.Uint64 // نجات تک‌نشانی روی پیوند شنیده‌شده
	oneExt atomic.Uint64 // از آن‌ها: از نشانی خارج دیگر
	none   atomic.Uint64 // نجات رهاشده: پیوند شنیده‌شده‌ای نبود
}

func l590LogPart() string {
	s := &l590Stat
	return fmt.Sprintf(" | l590 joinwait %v same %d linger %d oneip %d placed %d exit-ip %d none %d", l590Join.Load(),
		s.same.Load(), s.linger.Load(), l590OneIP.Load(), s.one.Load(), s.oneExt.Load(), s.none.Load())
}

func l590OpenMove(hedge bool) bool { return l590Join.Load() || l576On.Load() && !hedge }

func l590StuckMin() time.Duration {
	if l590Join.Load() {
		return l590Min
	}
	return l478SilMin
}

// l590Heard: همین حالا خوانده شده، پس خاموشی تازهٔ نشانی به آن نرسیده است.
func l590Heard(mtr *linkMeter, nowc int64) bool {
	if mtr == nil || l655Stuck(mtr) {
		return false
	}
	rd := mtr.lastRd.Load()
	return rd != 0 && nowc-rd < int64(l590Fresh)
}

// l590NoWish: avoid بی نشان‌هایی که «یا چنین پیوندی یا هیچ» می‌خواهند. وقتی همهٔ
// نشانی‌های دیگر نشان‌دارند همان‌ها پیوستن را روی پیوند خاموش نگه می‌داشتند.
func l590NoWish(avoid []any) []any {
	return slices.DeleteFunc(slices.Clone(avoid), func(a any) bool {
		switch a.(type) {
		case callRescueMark, callMoveMark, l507Mark, l512LiveMark, callAvoidMark, l491ApartMark, l480PendMark, l501FastMark:
			return true
		}
		return false
	})
}

func (m *mConn) l590LM() *LinkManager {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, s := range append([]*msub{m.raw1}, m.subs...) {
		if s == nil {
			continue
		}
		if ms, ok := s.rw.(*mconnSub); ok && ms.edge != nil && ms.edge.lm != nil {
			return ms.edge.lm
		}
	}
	return nil
}

// l590RescueAvoid (rescueStart، rescueRetry، rrStart؛ بی قفل): پس از l573OffIP.
// give: پیوندی برای نجات نیست، بی انتظار رها شود.
func (m *mConn) l590RescueAvoid(avoid []any, keys ...any) (out []any, give bool) {
	mode := l590OneIP.Load()
	if mode == 0 {
		return avoid, false
	}
	lm := m.l590LM()
	if lm == nil {
		return avoid, false
	}
	return lm.l590RescueAvoid(avoid, keys, mode == 1)
}

func (m *LinkManager) l590RescueAvoid(avoid, keys []any, place bool) ([]any, bool) {
	nowc := ctrlNow()
	m.mu.RLock()
	defer m.mu.RUnlock()
	hosts, paths := map[string]bool{}, map[string]bool{}
	add := func(p string) {
		if p != "" {
			hosts[pathHost(p)], paths[p] = true, true
		}
	}
	for _, k := range keys {
		if l, ok := k.(Link); ok {
			if mtr := linkMeterOf(l); mtr != nil {
				add(mtr.path)
			}
		}
	}
	if len(hosts) == 0 {
		return avoid, false
	}
	// همان پیوندهای خاموش و مرده کنار می‌مانند، ولی نشان‌های مسیر نه
	links := slices.DeleteFunc(slices.Clone(avoid), func(a any) bool {
		switch a.(type) {
		case callStuckMark, rescueJoinMark, l480LiveMark:
			return true
		}
		return false
	})
	skip := l480SkipSet(links)
	var same, ext []*managedLink
	for _, ml := range m.links {
		if !ml.aliveCheap() {
			continue
		}
		if !hosts[pathHost(mlPath(ml))] {
			return avoid, false // نشانی ایران دیگری هست: رفتار کنونی
		}
		if !place || !ml.up() || skip[avoidKey(ml.link)] || !l590Heard(ml.mtr, nowc) || zduPinAvoids(ml.link, avoid) {
			continue
		}
		if paths[mlPath(ml)] {
			same = append(same, ml)
		} else {
			ext = append(ext, ml)
		}
	}
	use := ext
	if len(use) == 0 {
		use = same
	}
	if len(use) == 0 {
		l590Stat.none.Add(1)
		return avoid, true
	}
	l590Stat.one.Add(1)
	if len(ext) > 0 {
		l590Stat.oneExt.Add(1)
	}
	ok := map[*managedLink]bool{}
	for _, ml := range use {
		ok[ml] = true
	}
	for _, ml := range m.links {
		if !ok[ml] {
			links = append(links, avoidKey(ml.link))
		}
	}
	return links, false
}

// l590GiveUp: نجات بی باز کردن رها شد؛ lightOpening آزاد می‌شود.
func (m *mConn) l590GiveUp() {
	m.mu.Lock()
	m.lightOpening = false
	m.lightRetryAt = time.Now().Add(mReopenBackoff)
	m.mu.Unlock()
}
