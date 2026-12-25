package engine

import (
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// HS2_L620_KEEPANS (تنها خارج، بی تغییر سیم): پاسخ کوچک اتصال raw نیمه‌بسته‌ای که تمیز پایان یافت.
//
// لینک در لحظهٔ قطع: مقصد پاسخ داد و بست، پاسخ در بافر لینک مرده ماند و اتصال از جدول
// رفت. RESCUE ایران سنگ‌قبر l502 را می‌یافت و RST می‌گرفت (lab3 l613: ۵۵ از ۵۷).
//
// اکنون پاسخ (از بایت صفر، تا l620ConnMax) هنگام پایان از حلقهٔ raw برداشته و کنار
// سنگ‌قبر نگه داشته می‌شود. پیوستن دیررس همان شناسه به «جانشین» می‌رسد: یک mConn
// بی مقصد که تنها RESCUE را با ACK، همان بایت‌ها و FIN پاسخ می‌دهد. جانشین هرگز dial
// نمی‌کند، پس درخواست دوباره به مقصد نمی‌رسد.
//
// پس از l620Min پاسخی که هستهٔ سیستم ACK آن را از ایران گرفته رها می‌شود و بقیه پس از
// l620For. سقف سراسری از RAM است؛ سقف پر: کهنه‌ترین‌ها می‌روند.
var l620Keep atomic.Bool

var (
	l620ConnMax = 64 << 10
	l620CapV    atomic.Int64
)

const (
	l620For = 10 * time.Second
	l620Min = 3 * time.Second // RESCUE در راه: خوانندهٔ raw ایران بریده و بایت ACK‌شده را دور ریخته
)

const l620Over = 256 // سربار هر پاسخ در شمارش سقف

var l620Stat struct {
	kept, served, repeat   atomic.Uint64 // نگه داشته، جانشین ساخته، RESCUE پاسخ گرفته
	proven, expired, evict atomic.Uint64 // رها شده: با ACK، با زمان، با سقف
	big, idle              atomic.Uint64 // بزرگ‌تر از سقف یا حلقهٔ ناقص؛ جانشین بی RESCUE
	mem, peak              atomic.Int64
}

func init() {
	l620Keep.Store(envBoolDefault("HS2_L620_KEEPANS", false))
	if kb := envIntDef("HS2_L620_KEEP_KB", 64); kb > 0 {
		l620ConnMax = kb << 10
	}
	l620CapV.Store(l620CapFrom(envDefault("HS2_L620_KEEP_MB"), rescueMemTotal))
}

// l620CapFrom: HS2_L620_KEEP_MB، بی آن RAM/128 میان ۱۶ و ۱۲۸ مگابایت.
func l620CapFrom(v string, total func() int64) int64 {
	if n, err := strconv.ParseInt(v, 10, 64); err == nil && n > 0 {
		return n << 20
	}
	return min(max(total()/128, 16<<20), 128<<20)
}

func l620LogPart() string {
	s := &l620Stat
	return fmt.Sprintf(" · l620 keepans %v kept %d served %d ghosts %d proven %d expired %d evicted %d big %d idle %d mem %d KB peak %d KB", l620Keep.Load(),
		s.kept.Load(), s.repeat.Load(), s.served.Load(), s.proven.Load(), s.expired.Load(), s.evict.Load(), s.big.Load(), s.idle.Load(), s.mem.Load()>>10, s.peak.Load()>>10) + l620SoftLogPart() + l627LogPart()
}

// l620Ans: پاسخ کامل [0, len(data)) و بایت‌های درخواستی که خارج گرفته بود (rk، تا FIN).
type l620Ans struct {
	id    uint64
	at    time.Time
	data  []byte
	rk    uint64
	tc    *net.TCPConn // لینک raw؛ nil: ناشناخته
	acked uint64       // ACK لازم برای سند رسیدن
	gone  bool
	rec   bool  // l627: اتصال records، بی جانشین (mconn_l627_keeprec.go)
	sub   *msub // l627: زیراتصال حامل، تا نوشتن همهٔ پاسخ و گرفتن نشان سند
}

func (a *l620Ans) cost() int64 { return int64(len(a.data)) + l620Over }

type l620Store struct {
	mu    sync.Mutex
	m     map[uint64]*l620Ans
	q     []*l620Ans // به ترتیب زمان
	mem   int64
	sweep bool
	// آزمون‌ها؛ صفر: l620Min، l620For و subTCPAck
	min, life time.Duration
	ack       func(*net.TCPConn) (linkAck, bool)
	mark      func(*msub) (*net.TCPConn, uint64) // l627SubMark
}

func (st *l620Store) times() (keep, life time.Duration) {
	if st.life > 0 {
		return st.min, st.life
	}
	return l620Min, l620For
}

func (st *l620Store) step() time.Duration {
	keep, _ := st.times()
	return max(keep/3, 5*time.Millisecond)
}

// l620TakeAns (rawClose، پیش از end): پاسخ m از حلقه، اگر همهٔ شرط‌ها هست.
func (m *mConn) l620TakeAns() {
	if m.iran || !l620Keep.Load() || !l502TombOn.Load() || !m.wmu.TryLock() {
		return
	}
	defer m.wmu.Unlock()
	n := m.rawSent.Load()
	m.mu.Lock()
	ok := m.peerFin && m.wclosed && !m.ended && !m.rscCut.Load() && m.raw1 != nil && n > 0
	m.mu.Unlock()
	if !ok || !m.ring.on {
		return
	}
	if n > int64(l620ConnMax) || n > int64(m.ring.n) {
		l620Stat.big.Add(1)
		return
	}
	data, ok := m.ring.get(0, uint64(n))
	if !ok {
		return
	}
	a := &l620Ans{id: m.id, at: time.Now(), data: data, rk: uint64(m.rawRecvd.Load())}
	a.l620Mark(m.raw1)
	m.l620Kept = a
}

// l620Mark: سند ACK لازم روی لینک s، در لحظهٔ پایان.
func (a *l620Ans) l620Mark(s *msub) {
	if a.tc = subTCP(s); a.tc != nil {
		if la, ok := subTCPAck(a.tc); ok {
			// بایت‌های در راه، و سقفی برای آنچه هسته هنوز نفرستاده
			a.acked = la.acked + uint64(la.unacked)*1500 + 1<<20
		} else {
			a.tc = nil
		}
	}
}

// l620Put (mconnTable.remove، پیش از رفتن m از جدول).
func (t *mconnTable) l620Put(mc *mConn) {
	a := mc.l620Kept
	if a == nil {
		return
	}
	mc.l620Kept = nil
	l620Stat.kept.Add(1)
	t.l620.put(a)
}

func (st *l620Store) put(a *l620Ans) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.m == nil {
		st.m = map[uint64]*l620Ans{}
	}
	if o := st.m[a.id]; o != nil {
		st.dropLocked(o)
	}
	st.m[a.id] = a
	st.q = append(st.q, a)
	st.mem += a.cost()
	l620Stat.mem.Add(a.cost())
	for lim := l620CapV.Load(); st.mem > lim && len(st.q) > 0; st.q = st.q[1:] {
		if !st.q[0].gone {
			l620Stat.evict.Add(1)
			st.dropLocked(st.q[0])
		}
	}
	if v := l620Stat.mem.Load(); v > l620Stat.peak.Load() {
		l620Stat.peak.Store(v)
	}
	if !st.sweep {
		st.sweep = true
		time.AfterFunc(st.step(), st.run)
	}
}

func (st *l620Store) dropLocked(a *l620Ans) {
	if a.gone {
		return
	}
	a.gone = true
	if st.m[a.id] == a {
		delete(st.m, a.id)
	}
	st.mem -= a.cost()
	l620Stat.mem.Add(-a.cost())
	a.data, a.tc, a.sub = nil, nil, nil
}

// l620LogAt: خط شمارنده‌ها در خارج، هر ۳۰ ثانیه تا انبار کار می‌کند (خط darkcall در خارج آرام چاپ نمی‌شود).
var l620LogAt atomic.Int64

// run: هر ثانیه تا انبار تهی شود؛ هر لینک یک TCP_INFO در هر نوبت، بیرون از قفل.
func (st *l620Store) run() {
	now := time.Now()
	if n, at := monoNano(now), l620LogAt.Load(); (at == 0 || n-at >= int64(30*time.Second)) && l620LogAt.CompareAndSwap(at, n) {
		log.Print("l620 store" + l620LogPart())
	}
	acks, look := map[*net.TCPConn]linkAck{}, st.ack
	keep, life := st.times()
	if look == nil {
		look = subTCPAck
	}
	st.mu.Lock()
	var late []*l620Ans // l627: هنوز بی نشان
	for _, a := range st.q {
		if now.Sub(a.at) < keep {
			break
		}
		if a.sub != nil {
			late = append(late, a)
		}
		if !a.gone && a.tc != nil {
			acks[a.tc] = linkAck{}
		}
	}
	st.mu.Unlock()
	for _, a := range late {
		st.l627Mark(a)
	}
	for tc := range acks {
		if la, ok := look(tc); ok {
			acks[tc] = la
		} else {
			delete(acks, tc)
		}
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	k := st.q[:0]
	for _, a := range st.q {
		if a.gone {
			continue
		}
		if age := now.Sub(a.at); age >= life {
			l620Stat.expired.Add(1)
			st.dropLocked(a)
			continue
		} else if age >= keep && a.tc != nil {
			if la, ok := acks[a.tc]; ok && (la.unacked == 0 && !(a.rec && l627Ack.Load()) || la.acked >= a.acked) {
				l620Stat.proven.Add(1)
				st.dropLocked(a)
				continue
			}
		}
		k = append(k, a)
	}
	clear(st.q[len(k):])
	st.q = k
	if st.sweep = len(k) > 0; st.sweep {
		time.AfterFunc(st.step(), st.run)
	}
}

func (st *l620Store) get(id uint64) (data []byte, rk uint64, ok bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a := st.m[id]
	if _, life := st.times(); a == nil || a.rec || time.Since(a.at) >= life {
		return nil, 0, false
	}
	return a.data, a.rk, true
}

// getRec: پاسخ اتصال records (l627)، یا nil.
func (st *l620Store) getRec(id uint64) (*l620Ans, []byte) {
	st.mu.Lock()
	defer st.mu.Unlock()
	a := st.m[id]
	if _, life := st.times(); a == nil || !a.rec || time.Since(a.at) >= life {
		return nil, nil
	}
	return a, a.data
}

// l620Ghost (serveMConnSub، پیوستن): جانشین id، اگر پاسخش هست و اتصال زنده‌ای نیست.
func (t *mconnTable) l620Ghost(id uint64) *mConn {
	if !l620Keep.Load() {
		return nil
	}
	data, rk, ok := t.l620.get(id)
	if !ok || t.peek(id) != nil {
		return nil // اتصال زنده یا جانشین پیشین: راه پیوستن همیشگی
	}
	mc := newMConnExit(id)
	mc.l620Data, mc.l620Rk = data, rk
	mc.r.mu.Lock()
	mc.r.next = rk
	mc.r.mu.Unlock()
	if !t.reserve(id, mc) {
		mc.Close()
		return nil
	}
	t.publish(id, mc)
	l620Stat.served.Add(1)
	go func() {
		// کار رله: خواندن تا FIN ایران، سپس بستن
		tm := time.AfterFunc(l620For, func() { mc.Close() })
		io.Copy(io.Discard, mc)
		tm.Stop()
		mc.mu.Lock()
		if mc.rscPhase == 0 {
			l620Stat.idle.Add(1)
		}
		mc.mu.Unlock()
		mc.Close()
		select {
		case <-mc.die:
		case <-time.After(mCloseLinger + time.Second):
			mc.end(errMConnClosed, false)
		}
		t.remove(id, mc)
	}()
	return mc
}

// l620ServeLocked (onRescue، زیر m.mu): RESCUE(bi, ri) روی s برای جانشین.
func (m *mConn) l620ServeLocked(s *msub, bi, ri uint64) bool {
	if m.ended || m.rscPhase != 0 || bi != m.l620Rk {
		return false
	}
	bk := uint64(len(m.l620Data))
	data := m.l620Data[min(ri, bk):]
	m.upgraded, m.wclosed = true, true
	m.sendOff = bk
	s.push(rescueRec(mRecRescueAck, bk, m.l620Rk))
	pushResendLocked(s, min(ri, bk), data)
	c := getChunk(mRecFin)
	c.setOff(bk)
	s.push(c)
	m.rscPhase, m.rscSub = 2, s
	m.rescueServedLocked(bi, ri, bk, m.l620Rk, mRecRescueAck, data) // تکرار RESCUE روی پیوستن تازه
	l620Stat.repeat.Add(1)
	rtrace("%x exit l620: kept answer for RESCUE(%d,%d): %d bytes", m.id, bi, ri, len(data))
	return true
}
