package engine

import (
	"fmt"
	"os"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// l607 HS2_L607_PACE (خارج، فرستندهٔ دانلود؛ بی تغییر سیم؛ تنها با HS2_L604_DLKEEP اثر دارد).
//
// l604 همهٔ بایت‌های خوانده‌نشدهٔ زیراتصال تاریک (تا l604ConnMax) را یک‌جا جلوی صف
// زیراتصال زنده می‌گذاشت. اکنون تکه‌تکه، به ترتیب جای بایت:
//   - هر نوبت (l595Every) حداکثر l607Piece، و تکهٔ بعدی تنها وقتی تکهٔ پیش از صف
//     زیراتصال مقصد بیرون رفته است؛
//   - هر لینک l607Link و کل فرایند l607Proc در هر پنجرهٔ l607Win؛
//   - تا وقتی سوکت لینک مقصد بیش از l607Queued بایت نفرستاده دارد (لینک پر است و
//     قاب سبک هم پشت همان صف می‌ماند) صبر، حداکثر l607HoldMax.
//
// بایت‌ها از همان نویسندهٔ زیراتصال و همان زمان‌بند smux (قاب کوچک جلوتر، HS2_SMUX_SMALL_FIRST) می‌روند.
// با مرگ زیراتصال تاریک، ماندهٔ داده‌نشده از راه همیشگی (stripeResendLocked) می‌رود.
var l607On atomic.Bool

// HS2_L607_LEND (پیش‌فرض روشن از l609؛ گیرنده، هر دو سو؛ third_party/smux/lend_l607.go): سطل دریافت پر
// لینک را نمی‌ایستاند؛ وام از بودجهٔ مشترک HS2_L607_LEND_MB (خالی: یک بیستم RAM، ۳۲ تا ۵۱۲).
func init() {
	l607On.Store(envBoolDefault("HS2_L607_PACE", true))
	if envBoolDefault("HS2_L607_LEND", true) {
		b := int64(envIntDefault("HS2_L607_LEND_MB", 0)) << 20
		if b <= 0 {
			b = min(max(rescueMemTotal()/20, 32<<20), 512<<20)
		}
		smux.LendMax.Store(b)
	}
	smux.UpdKeep.Store(envBoolDefault("HS2_L609_UPDKEEP", true))
	smux.SlowWin.Store(envBoolDefault("HS2_L609_SLOWWIN", true))
	if s := envIntDefault("HS2_L609_LOGS", 0); s > 0 { // آزمایشگاه: شمارنده‌ها هر s ثانیه
		go func() {
			for range time.Tick(time.Duration(s) * time.Second) {
				fmt.Fprintln(os.Stderr, "l609log"+l607LogPart())
			}
		}()
	}
}

// HS2_L609_SLOWWIN (گیرنده، هر دو سو، بی تغییر سیم؛ third_party/smux/slowwin_l609.go): وقتی نیمی از سطل لینک پر است،
// پنجرهٔ جریانی که کاربرش کند می‌خواند به اندازهٔ نیم ثانیه از خواندن همان کاربر کوچک می‌شود (کف ۲۵۶ کیلوبایت).
// HS2_L609_UPDKEEP (گیرنده، هر دو سو، بی تغییر سیم؛ third_party/smux/updkeep_l609.go): خبر پنجره‌ای که مهلت خواندن
// (بیدارباش ارتقا و نجات) آن را انداخت، گم نمی‌شود؛ وگرنه دانلود تا ۳۰ ثانیه می‌ایستاد.
// l609LendParks: نگاه‌های نگهبان به لینکی که با وام زیر فشار می‌چرخد (wedge.go).
var l609LendParks atomic.Uint64

const (
	l607Piece   = 256 << 10
	l607Link    = 512 << 10
	l607Proc    = 16 << 20
	l607Win     = int64(l595Every)
	l607Queued  = 64 << 10
	l607HoldMax = time.Second
)

// l607Bucket: بایت‌های داده‌شده در پنجرهٔ جاری.
type l607Bucket struct{ win, n atomic.Int64 }

// room: چند بایت از lim در پنجرهٔ nowc مانده است.
func (b *l607Bucket) room(nowc, lim int64) int64 {
	w := nowc / l607Win
	if b.win.Swap(w) != w {
		b.n.Store(0)
	}
	return lim - b.n.Load()
}

var (
	l607All  l607Bucket
	l607Stat struct{ pieces, bytes, queued, link, proc, busy atomic.Uint64 }
	// l607NotSent: بایت‌های نفرستادهٔ سوکت لینک مقصد (آزمون‌ها جایش را می‌گیرند).
	l607NotSent = func(s *msub) int {
		if tc := subTCP(s); tc != nil {
			if st, ok := tcpStats(tc); ok {
				return int(st.notsent)
			}
		}
		return 0
	}
)

func l607LogPart() string {
	s := &l607Stat
	n, no, now, w, wns := smux.LendCounts()
	sc, sl, sn := smux.SlowCounts()
	return fmt.Sprintf(" · l607 pace %v pieces %d (%d KB) wait queued %d link %d proc %d busy %d · l607 lend of %d MB: loans %d refused %d now %d MB, link waits %d (%d ms) peak %d MB, guard looks %d · l609 slowwin %v caps %d lifts %d now %d · l609 updkeep %v %d", l607On.Load(), s.pieces.Load(), s.bytes.Load()>>10,
		s.queued.Load(), s.link.Load(), s.proc.Load(), s.busy.Load(),
		smux.LendMax.Load()>>20, n, no, now>>20, w, wns/1e6, smux.LendPeak()>>20, l609LendParks.Load(), smux.SlowWin.Load(), sc, sl, sn, smux.UpdKeep.Load(), smux.UpdKept())
}

// l607CutLocked (زیر m.mu): پیشوندی از cs (به ترتیب جا) که اکنون از s به to می‌رود.
func (m *mConn) l607CutLocked(s, to *msub, cs []*mchunk, now time.Time) []*mchunk {
	if m.iran || !l607On.Load() || !dlKeepOn() || len(cs) == 0 {
		return cs
	}
	nowc := monoNano(now)
	// تکهٔ پیش هنوز در صف است: صف جلو با همان بایت‌ها آغاز می‌شود.
	if s.gaveTo == to && s.l595End > 0 && (len(to.q) > 0 && to.q[0].seq() && to.q[0].off < s.l595End || to.cur != nil && to.cur.seq() && to.cur.off < s.l595End) {
		l607Stat.queued.Add(1)
		return nil
	}
	var lb *l607Bucket
	lim := int64(l607Piece)
	if mtr := dcMeterOf(to); mtr != nil {
		lb = &mtr.l607
		if r := lb.room(nowc, l607Link); r <= 0 {
			l607Stat.link.Add(1)
			return nil
		} else {
			lim = min(lim, r)
		}
	}
	if r := l607All.room(nowc, l607Proc); r <= 0 {
		l607Stat.proc.Add(1)
		return nil
	} else {
		lim = min(lim, r)
	}
	if l607NotSent(to) > l607Queued {
		if s.l607Hold.IsZero() {
			s.l607Hold = now
		}
		if now.Sub(s.l607Hold) < l607HoldMax {
			l607Stat.busy.Add(1)
			return nil
		}
	}
	s.l607Hold = time.Time{}
	if r := l79Fit(to); l79On.Load() && r >= 0 {
		lim = min(lim, max(int64(r), l79PieceMin)) // l79 (mconn_l79_keepcopy.go)
	}
	n, k := int64(0), 0
	for k < len(cs) && (k == 0 || n+int64(cs[k].n) <= lim) {
		n += int64(cs[k].n)
		k++
	}
	if lb != nil {
		lb.n.Add(n)
	}
	l607All.n.Add(n)
	l607Stat.pieces.Add(1)
	l607Stat.bytes.Add(uint64(n))
	return cs[:k]
}
