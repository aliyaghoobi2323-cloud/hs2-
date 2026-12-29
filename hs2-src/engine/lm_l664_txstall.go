package engine

import (
	"fmt"
	"sync/atomic"
	"time"
)

// HS2_L664_TXSTALL (تنها ایران، بی تغییر سیم، پیش‌فرض خاموش): مسیری که ارسال ایران روی آن بی تأیید مانده هم «ایستاده» است.
//
// قاعدهٔ ۱ در b399 می‌گوید یک خواندن روی هر لینک مسیر، همهٔ مسیر را سالم می‌کند. در قطع یک‌سویهٔ ایران به خارج، خارج
// همچنان روی همان لینک‌ها می‌فرستد و ایران می‌خواند؛ پس مسیر مرده تا چند ثانیه سالم دیده می‌شود و هر کاربر
// تازه روی آن می‌رود (l664 بذر 1001: نشان 0.8 تا 5.9 ثانیه پس از قطع، دو مسیر از ۱۴ هرگز؛ در قطع خارج به ایران 0.45 تا 0.66).
//
// با کلید: از هر مسیر تا l664Per لینکی که تازه نوشته‌اند TCP_INFO خوانده می‌شود. اگر دست‌کم دو لینک بایت بی تأیید دارند
// (در RTO، یا کهنه‌تر از srtt+X) و هیچ لینک نمونهٔ مسیر در X گذشته تأییدی نگرفته، «واپسین خواندن» لینک‌های آن مسیر تا واپسین تأیید
// عقب برده می‌شود؛ باقی قاعده‌های b399 (مسیر سالم دیگر، آغاز، بازنشان) همان‌اند.
var l664Tx atomic.Bool

// HS2_L664_TXMARK (تنها ایران، پیش‌فرض روشن، تنها با TXSTALL): همان حکم در linkMeter.l664At هم می‌نشیند و marks (l613)
// خواندن‌های پس از واپسین تأیید را نادیده می‌گیرد؛ پس نگهبان‌های هر اتصال (l596، l477، l478، cs226) هم که «لینک ساکت»
// را از خواندن می‌سنجند لینکی را که تنها ارسالش مرده تاریک می‌بینند.
var l664Mark atomic.Bool

func init() {
	l664Tx.Store(envBoolDefault("HS2_L664_TXSTALL", true))
	l664Mark.Store(envBoolDefault("HS2_L664_TXMARK", true))
}

// l671 (زیر همان دو کلید): سه گونه نشان نادرست که در قطع دوسویهٔ l667 دیده شد:
//
//  1. تیک دیررس: پروسه یا میزبان نیم ثانیه می‌ایستد و در بیداری هیچ مسیری تأیید تازه ندارد؛ همهٔ مسیرها، زنده هم، «ایستاده» می‌شدند
//     (l667 بذر dB1222 در لحظهٔ بازگشت: ۱۳۱ نشان تازه و مسیر زندهٔ 11). زمانی که حلقه ندیده به ایست افزوده نمی‌شود.
//  2. TXMARK پیش از قاعدهٔ ۳ در b399 می‌نشست: وقتی هیچ مسیر سالمی نیست b399 نشانی نمی‌گذارد ولی همهٔ لینک‌ها برای نگهبان‌های اتصال
//     تاریک می‌شدند و مقصدی نمی‌ماند (l477TargetOK). اکنون نشان تازه تنها با یک مسیر سالم دیگر؛ نشان پیشین می‌ماند.
//  3. لینک جامانده: پس از بازگشت، دو لینک که هنوز در RTO بلندند مسیر سالم را هر بار پس از X بی تأیید دوباره نشان می‌زدند. لینکی که ایستش
//     بیش از b399Live پیش از واپسین تأیید مسیر آغاز شده سند نیست (همان قاعدهٔ ۲ در b399).
//
// l683 (زیر همان دو کلید): حکم تنها وقتی که مسیر یک‌سویه مرده است: ایران پس از فرستادن، به اندازهٔ srtt+X همچنان روی مسیر خوانده و تأییدی نگرفته.
//
//   - قطع دوسویه و خارج به ایران: خواندن و تأیید با هم می‌ایستند، پس قاعدهٔ خود b399 کافی است و این‌جا هیچ کاری نمی‌شود. پیش از این هر مسیر
//     مرده در هر تیک «تنها با سند ارسال» شمرده می‌شد و TXMARK همهٔ لینک‌هایش را برای نگهبان‌ها تاریک می‌کرد.
//   - بازگشت قطع دوسویه: خارج زودتر بازمی‌فرستد و ایران می‌خواند، ولی لینک خودش هنوز در RTO بلند است و چیزی نفرستاده؛ سند تنها از
//     نخستین فرستادن (Data_segs_out) پس از آغاز خواندن تازه شمرده می‌شود.
//
// حکم گرفته‌شده تا نخستین تأیید می‌ماند، هرچند خارج هم (بی تأیید ایران) کم‌کم ساکت شود. شمارنده: two.
var l683Two atomic.Uint64

// l683Gap: سکوتی که خواندن پس از آن آغاز تازه است.
const l683Gap = int64(time.Second)

// l683Path: خواندن یک مسیر میان تیک‌ها.
type l683Path struct {
	rd, run int64 // واپسین خواندن؛ آغاز خواندن بی گسست
	one     bool  // حکم یک‌سویه
	seen    uint64
}

var l671Late, l671Held, l671Zombie atomic.Uint64

// l671LateAfter: فاصلهٔ دو تیک که بیش از آن «ندیده» است.
const l671LateAfter = int64(2 * b399Tick)

const l664Per = 8 // سقف نمونه در هر مسیر و هر تیک (۱۶ مسیر: ۱۲۸۰ خواندن در ثانیه)

// l664Paths: تیک × مسیری که تنها سند ارسال آن را ساکت کرد.
var l664Paths atomic.Uint64

// l664Marks: لینک‌هایی که TXMARK نشان کرد (هر آغاز نشان یک بار).
var l664Marks atomic.Uint64

func l664LogPart() string {
	if !l664Tx.Load() {
		return ""
	}
	return fmt.Sprintf(" l664 txstall %d txmark %d late %d held %d zombie %d two %d", l664Paths.Load(), l664Marks.Load(), l671Late.Load(), l671Held.Load(), l671Zombie.Load(), l683Two.Load())
}

type l664Link struct {
	acked    uint64
	at, prog int64 // واپسین پیشرفت یا لحظهٔ بی بایت در راه؛ واپسین پیشرفت راستین
	tx       int64 // l683: از این لحظه بایتی در راه است که پاسخش باید می‌آمد
	srtt     int64
	sent     uint32 // l683: Data_segs_out
	stuck    bool
	seen     uint64
}

// l664Judge: وضع لینک‌ها میان تیک‌ها (تنها حلقهٔ b399).
type l664Judge struct {
	ln   map[*linkMeter]*l664Link
	path map[string]*l683Path
	tick uint64
	last int64 // l671: ساعت تیک پیشین
}

type l664Info func(i int) (srtt time.Duration, acked uint64, unacked, sent uint32, rto, ok bool)

// apply obs را در جا عوض می‌کند؛ mtr[i] لینک obs[i] است.
func (j *l664Judge) apply(obs []b399Obs, mtr []*linkMeter, now, x int64, info l664Info) {
	if j.ln == nil {
		j.ln = map[*linkMeter]*l664Link{}
		j.path = map[string]*l683Path{}
	}
	j.tick++
	if miss := now - j.last - l671LateAfter; j.last != 0 && miss > 0 { // l671 ۱
		l671Late.Add(1)
		for _, l := range j.ln {
			l.at += miss
			l.tx += miss
			if l.prog != 0 {
				l.prog += miss
			}
		}
	}
	j.last = now
	type pst struct {
		n, stuck, one int
		prog, at      int64
	}
	ps := map[string]*pst{}
	for i, o := range obs { // l683: خواندن خام، پیش از عقب بردن TXMARK
		if o.path == "" {
			continue
		}
		rd, pp := mtr[i].lastRd.Load(), j.path[o.path]
		if pp == nil {
			pp = &l683Path{rd: rd, run: rd}
			j.path[o.path] = pp
		}
		if rd-pp.rd > l683Gap {
			pp.run = rd
		}
		pp.rd, pp.seen = max(pp.rd, rd), j.tick
	}
	for i, o := range obs {
		if o.path == "" {
			continue
		}
		p := ps[o.path]
		if p == nil {
			p = &pst{}
			ps[o.path] = p
		}
		l := j.ln[mtr[i]]
		if (l == nil || !l.stuck) && (p.n >= l664Per || now-mtr[i].lastWr.Load() > b399Live) {
			continue
		}
		srtt, acked, unacked, sent, rto, ok := info(i)
		if !ok {
			continue
		}
		p.n++
		switch {
		case l == nil:
			l = &l664Link{acked: acked, at: now, tx: now}
			j.ln[mtr[i]] = l
		case acked != l.acked:
			l.acked, l.at, l.prog, l.tx = acked, now, now, now
		case unacked == 0:
			l.at, l.tx = now, now
		case sent != l.sent && l.tx < j.path[o.path].run:
			l.tx = now
		}
		l.sent, l.seen, l.srtt = sent, j.tick, int64(srtt)
		l.stuck = unacked > 0 && now-l.at >= x && (rto || now-l.at >= x+int64(srtt))
		p.prog = max(p.prog, l.prog)
	}
	for i, o := range obs {
		if l := j.ln[mtr[i]]; o.path != "" && l != nil && l.stuck && l.seen == j.tick {
			p := ps[o.path]
			if p.prog-l.at > b399Live { // l671 ۳
				l671Zombie.Add(1)
				continue
			}
			p.stuck++
			p.at = max(p.at, l.at)
			if pp, g := j.path[o.path], x+l.srtt; l.tx >= pp.run && pp.rd-l.tx >= g && pp.rd-p.prog >= g {
				p.one++
			}
		}
	}
	dead := func(path string) bool { // l683
		p, pp := ps[path], j.path[path]
		return p != nil && pp.one && p.stuck >= 2 && now-p.prog >= x
	}
	for path, pp := range j.path {
		if pp.seen != j.tick {
			delete(j.path, path)
			continue
		}
		p := ps[path]
		switch cond := p != nil && p.stuck >= 2 && now-p.prog >= x; {
		case !cond:
			pp.one = false
		case pp.one:
		case p.one >= 2:
			pp.one = true
		default:
			l683Two.Add(1)
		}
		if dead(path) {
			l664Paths.Add(1)
		}
	}
	mark := l664Mark.Load()
	healthy := false // l671 ۲: قاعدهٔ ۳ در b399
	if mark {
		for _, o := range obs {
			if p := ps[o.path]; o.path != "" && now-o.lastRd < x && (p == nil || p.stuck < 2 || now-p.prog < x) {
				healthy = true
				break
			}
		}
	}
	for i := range obs {
		o := &obs[i]
		p := ps[o.path]
		if !dead(o.path) {
			if mtr[i].l664At.Load() != 0 {
				mtr[i].l664At.Store(0)
			}
			continue
		}
		a := max(p.prog, p.at)
		if l := j.ln[mtr[i]]; l != nil && l.stuck && l.seen == j.tick {
			o.pendSn = l.at + 1
			o.lastRd = min(o.lastRd, l.at)
		} else {
			o.lastRd = min(o.lastRd, a)
		}
		if mark && o.lastRd > 0 {
			if !healthy && mtr[i].l664At.Load() == 0 {
				l671Held.Add(1)
				continue
			}
			if mtr[i].l664At.Swap(o.lastRd) == 0 {
				l664Marks.Add(1)
			}
		}
	}
	for k, l := range j.ln {
		if l.seen != j.tick {
			delete(j.ln, k)
		}
	}
}
