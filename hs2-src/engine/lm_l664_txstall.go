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

// HS2_L664_TXMARK (تنها ایران، پیش‌فرض خاموش، تنها با TXSTALL): همان حکم در linkMeter.l664At هم می‌نشیند و marks (l613)
// خواندن‌های پس از واپسین تأیید را نادیده می‌گیرد؛ پس نگهبان‌های هر اتصال (l596، l477، l478، cs226) هم که «لینک ساکت»
// را از خواندن می‌سنجند لینکی را که تنها ارسالش مرده تاریک می‌بینند.
var l664Mark atomic.Bool

func init() {
	l664Tx.Store(envBoolDefault("HS2_L664_TXSTALL", false))
	l664Mark.Store(envBoolDefault("HS2_L664_TXMARK", false))
}

const l664Per = 8 // سقف نمونه در هر مسیر و هر تیک (۱۶ مسیر: ۱۲۸۰ خواندن در ثانیه)

// l664Paths: تیک × مسیری که تنها سند ارسال آن را ساکت کرد.
var l664Paths atomic.Uint64

// l664Marks: لینک‌هایی که TXMARK نشان کرد (هر آغاز نشان یک بار).
var l664Marks atomic.Uint64

func l664LogPart() string {
	if !l664Tx.Load() {
		return ""
	}
	return fmt.Sprintf(" l664 txstall %d txmark %d", l664Paths.Load(), l664Marks.Load())
}

type l664Link struct {
	acked    uint64
	at, prog int64 // واپسین پیشرفت یا لحظهٔ بی بایت در راه؛ واپسین پیشرفت راستین
	stuck    bool
	seen     uint64
}

// l664Judge: وضع لینک‌ها میان تیک‌ها (تنها حلقهٔ b399).
type l664Judge struct {
	ln   map[*linkMeter]*l664Link
	tick uint64
}

type l664Info func(i int) (srtt time.Duration, acked uint64, unacked uint32, rto, ok bool)

// apply obs را در جا عوض می‌کند؛ mtr[i] لینک obs[i] است.
func (j *l664Judge) apply(obs []b399Obs, mtr []*linkMeter, now, x int64, info l664Info) {
	if j.ln == nil {
		j.ln = map[*linkMeter]*l664Link{}
	}
	j.tick++
	type pst struct {
		n, stuck int
		prog, at int64
	}
	ps := map[string]*pst{}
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
		srtt, acked, unacked, rto, ok := info(i)
		if !ok {
			continue
		}
		p.n++
		switch {
		case l == nil:
			l = &l664Link{acked: acked, at: now}
			j.ln[mtr[i]] = l
		case acked != l.acked:
			l.acked, l.at, l.prog = acked, now, now
		case unacked == 0:
			l.at = now
		}
		l.seen = j.tick
		l.stuck = unacked > 0 && now-l.at >= x && (rto || now-l.at >= x+int64(srtt))
		p.prog = max(p.prog, l.prog)
		if l.stuck {
			p.stuck++
			p.at = max(p.at, l.at)
		}
	}
	mark := l664Mark.Load()
	for i := range obs {
		o := &obs[i]
		p := ps[o.path]
		if p == nil || p.stuck < 2 || now-p.prog < x {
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
			if mtr[i].l664At.Swap(o.lastRd) == 0 {
				l664Marks.Add(1)
			}
		}
	}
	for _, s := range ps {
		if s.stuck >= 2 && now-s.prog >= x {
			l664Paths.Add(1)
		}
	}
	for k, l := range j.ln {
		if l.seen != j.tick {
			delete(j.ln, k)
		}
	}
}
