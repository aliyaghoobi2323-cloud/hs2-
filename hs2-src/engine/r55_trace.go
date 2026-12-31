package engine

import (
	"bufio"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// مرحلهٔ ۵۵ (تنها آزمایشگاه): HS2_R55_TRACE=<پرونده>، پیش‌فرض خاموش و بی هیچ رفتار تازه.
//
// پیام کوچکی که ایران نوشته و پس از r55Steps هنوز پاسخی به کاربر نرسیده، وضع کامل اتصال را چاپ می‌کند و شناسه‌اش را در پرونده
// می‌نویسد؛ خارج (روی همان ماشین) پرونده را می‌خواند و همان اتصال را در همان لحظه از سوی خود چاپ می‌کند. از سنجش
// sendOff یک سو با r.next سوی دیگر جهت گیر پیداست.
var (
	r55File = os.Getenv("HS2_R55_TRACE")
	r55On   = r55File != ""
	r55Once sync.Once
	r55Set  sync.Map // *mConn -> struct{}
)

var r55Steps = []time.Duration{time.Second, 1500 * time.Millisecond, 2 * time.Second, 3 * time.Second, 5 * time.Second, 8 * time.Second, 12 * time.Second, 20 * time.Second}

const r55Small = 4096

// r55Ref: وضع ردپا تنها وقتی ردپا روشن است ساخته می‌شود؛ خاموش، هر اتصال ۸ بایت دارد نه نزدیک ۲۵۰.
type r55Ref struct{ p atomic.Pointer[r55State] }

func (r *r55Ref) st() *r55State {
	if p := r.p.Load(); p != nil {
		return p
	}
	r.p.CompareAndSwap(nil, new(r55State))
	return r.p.Load()
}

type r55State struct {
	reg         atomic.Bool
	pend, bytes atomic.Int64 // ایران: نخستین نوشتن بی‌پاسخ (ctrlNow) و بایت‌هایش
	rd, wr      atomic.Int64 // واپسین خواندن و نوشتن
	step        atomic.Int32
	w           [7]atomic.Int64 // فهرست l596: واپسین لحظهٔ 1 ورود، 2 پر، 3 خروج، 4 بی هدف، 5 چیزی نماند، 6 بازفرست
	wn          [7]atomic.Int32
	l           [7]atomic.Int64 // نگاه l597: 1 پایان، 2 تاریک نیست، 3 دوباره، 4 جانشین نیست، 5 نشد، 6 نجات
	ln          [7]atomic.Int32
}

func (r0 *r55Ref) watch(i int) {
	if r55On {
		r := r0.st()
		r.w[i].Store(ctrlNow())
		r.wn[i].Add(1)
	}
}

func (r0 *r55Ref) lone(i int) {
	if r55On {
		r := r0.st()
		r.l[i].Store(ctrlNow())
		r.ln[i].Add(1)
	}
}

func (m *mConn) r55Reg() {
	if !m.r55.st().reg.Swap(true) {
		r55Set.Store(m, struct{}{})
		r55Once.Do(func() {
			if m.iran {
				go r55Iran()
			} else {
				go r55Kharej()
			}
		})
	}
}

func (m *mConn) r55Write(n int) {
	m.r55Reg()
	now := ctrlNow()
	m.r55.st().wr.Store(now)
	if m.r55.st().pend.CompareAndSwap(0, now) {
		m.r55.st().bytes.Store(0)
		m.r55.st().step.Store(0)
		for i := range m.r55.st().wn {
			m.r55.st().wn[i].Store(0)
			m.r55.st().ln[i].Store(0)
		}
	}
	m.r55.st().bytes.Add(int64(n))
}

func (m *mConn) r55Read(n int) {
	if n <= 0 {
		return
	}
	now := ctrlNow()
	m.r55.st().rd.Store(now)
	if p := m.r55.st().pend.Swap(0); p != 0 && m.iran && m.r55.st().step.Load() > 0 {
		log.Printf("r55 end id=%d ms=%d", m.id, (now-p)/1e6)
	}
}

func r55Each(f func(*mConn)) {
	r55Set.Range(func(k, _ any) bool {
		m := k.(*mConn)
		select {
		case <-m.die:
			r55Set.Delete(m)
		default:
			f(m)
		}
		return true
	})
}

func r55Iran() {
	f, err := os.OpenFile(r55File, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		log.Printf("r55: %v", err)
		return
	}
	for range time.Tick(100 * time.Millisecond) {
		now := ctrlNow()
		var ids []string
		r55Each(func(m *mConn) {
			p, st := m.r55.st().pend.Load(), int(m.r55.st().step.Load())
			if p == 0 || st >= len(r55Steps) || m.r55.st().bytes.Load() > r55Small || time.Duration(now-p) < r55Steps[st] {
				return
			}
			m.r55.st().step.Store(int32(st + 1))
			ids = append(ids, strconv.FormatUint(m.id, 10)+" "+strconv.Itoa(st))
			m.r55Dump(st)
		})
		if len(ids) > 0 {
			f.WriteString(strings.Join(ids, "\n") + "\n")
		}
	}
}

func r55Kharej() {
	var f *os.File
	for f == nil {
		f, _ = os.Open(r55File)
		time.Sleep(50 * time.Millisecond)
	}
	r, part := bufio.NewReader(f), ""
	for range time.Tick(50 * time.Millisecond) {
		want := map[uint64]int{}
		for {
			l, err := r.ReadString('\n')
			part += l
			if err != nil {
				break
			}
			var id uint64
			var st int
			fmt.Sscanf(part, "%d %d", &id, &st)
			want[id], part = st, ""
		}
		if len(want) == 0 {
			continue
		}
		r55Each(func(m *mConn) {
			if st, ok := want[m.id]; ok {
				m.r55Dump(st)
				delete(want, m.id)
			}
		})
		for id, st := range want {
			log.Printf("r55 kh id=%d st=%d none", id, st)
		}
	}
}

func r55Ages(at *[7]atomic.Int64, n *[7]atomic.Int32, now int64) string {
	o := ""
	for i := 1; i < 7; i++ {
		if c := n[i].Load(); c > 0 {
			o += fmt.Sprintf("%d:%d@%d,", i, c, (now-at[i].Load())/1e6)
		}
	}
	return o
}

func (m *mConn) r55Dump(st int) {
	nowc := ctrlNow()
	age := func(at int64) int64 {
		if at == 0 {
			return -1
		}
		return (nowc - at) / 1e6
	}
	side := "kh"
	if m.iran {
		side = "ir"
	}
	m.r.mu.Lock()
	rnext, oooN, ready := m.r.next, len(m.r.ooo), m.r.readyBytes
	m.r.mu.Unlock()
	m.mu.Lock()
	defer m.mu.Unlock()
	o := fmt.Sprintf("r55 %s id=%d st=%d pend=%d b=%d wr=%d rd=%d so=%d rn=%d ooo=%d rdy=%d raw=%v/%v rs=%d rr=%d hs=%v mode=%d stN=%d heavy=%v call=%v h3=%v dupOff=%v lo=%v keep=%v reg=%v wT=%d off=%d w=%s l=%s stick=%v l511=%v", side, m.id, st,
		age(m.r55.st().pend.Load()), m.r55.st().bytes.Load(), age(m.r55.st().wr.Load()), age(m.r55.st().rd.Load()), m.sendOff, rnext, oooN, ready, m.rawW.Load(), m.rawR.Load(),
		m.rawSent.Load(), m.rawRecvd.Load(), m.handshaking, m.mode, m.stN, m.heavy, m.callOn, m.h3, m.dupOff, m.lightOpening, m.anyKeepLocked(), m.l596Reg, age(m.l596T), m.l596Off,
		r55Ages(&m.r55.st().w, &m.r55.st().wn, nowc), r55Ages(&m.r55.st().l, &m.r55.st().ln, nowc), m.l480Old != nil, !m.l511At.IsZero())
	p := m.primary.Load()
	for _, s := range m.subs {
		fl := ""
		for _, x := range []struct {
			on bool
			c  string
		}{{s.dead, "D"}, {s.retired, "R"}, {s == m.raw1, "W"}, {s == p, "P"}, {s.bulk.Load(), "B"}, {s.gated, "G"}, {s == m.l480Old, "K"}, {s.dc.isDark, "d"}, {s.dc.txDark, "t"}} {
			if x.on {
				fl += x.c
			}
		}
		lo, hi := uint64(0), uint64(0)
		for _, r := range s.sent {
			if hi == 0 {
				lo = r.c.off
			}
			hi = r.c.off + uint64(r.c.n)
		}
		o += fmt.Sprintf(" | s%d[%s] q=%d cur=%v sent=%d:%d-%d txE=%d rxE=%d push=%d", s.idx, fl, len(s.q), s.cur != nil, len(s.sent), lo, hi, s.txEnd, s.rxEnd, time.Since(s.lastPush).Milliseconds())
		if s.dead {
			continue
		}
		if mtr := dcMeterOf(s); mtr != nil {
			rd, wr, ps := mtr.marks()
			w, c, ok := darkcallMarks(s)
			o += fmt.Sprintf(" path=%s udp=%v dir=%v rd=%d lw=%d ps=%d rtt=%d l664=%d sil=%v tgt=%v fly=%v wc=%d/%v", mtr.path, mtr.udp, mtr.direct, age(rd), age(wr), age(ps), mtr.rttMicros.Load()/1000, age(mtr.l664At.Load()),
				l596Silent(s, nowc), l477TargetOK(s, nil, nowc), l596InFlight(s), int32(w-c), ok)
		}
		if tc := subTCP(s); tc != nil {
			o += " lp=" + tc.LocalAddr().String() + ">" + tc.RemoteAddr().String() + " " + r55TCP(tc)
		}
	}
	log.Print(o)
}
