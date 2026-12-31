package engine

import (
	"fmt"
	"io"
	"net"
	"sync/atomic"
	"time"

	"github.com/xtaci/smux"
)

// HS2_L627_KEEPREC (تنها خارج، بی تغییر سیم، پیش‌فرض روشن): پاسخ کوچک اتصال records که درخواستش نیمه‌بسته بود.
//
// ردپای قطع با پیکربندی تولید (lab2، ۱۳۵ شکست): در ۸۵ مورد مقصد پاسخ داد و اتصال خارج
// تمیز تمام شد، ولی پاسخ روی لینک مرده ماند. زیراتصالی که ایران سپس روی لینک زنده باز
// کرد به سنگ‌قبر l502 رسید: تا ۳ ثانیه بی‌صدا بسته شد و پس از آن RST گرفت.
//
// اکنون اگر FIN ایران پیش از نخستین بایت پاسخ رسیده باشد، رونوشت پاسخ (از بایت صفر، تا
// l620ConnMax) برداشته می‌شود و پس از پایان تمیز در انبار l620 (همان سقف، زمان و سند ACK)
// می‌ماند. زیراتصال دیررس first، hedge یا join همان رکوردهای DATA و FIN را می‌گیرد؛ ایران
// بایت تکراری را با آفست دور می‌ریزد. مقصدی باز نمی‌شود، پس درخواست تکرار نمی‌شود، و
// تنها پاسخ کامل نگه داشته می‌شود، پس پاسخ بریده پایان تمیز نمی‌گیرد.
//
// HS2_L627_ACKPROOF (پیش‌فرض روشن، تنها با KEEPREC): پاسخ دوباره تنها با سند نرسیدن. هنگام پایان،
// جای پاسخ در جریان TCP لینکِ زیراتصالی که همهٔ آن را نوشته نشان می‌شود (bytes_acked + SIOCOUTQ).
// زیراتصال دیررس: ACK تا آن‌جا رسیده یعنی ایران پاسخ را دارد؛ همان راه بی کلید (بستن آرام l606).
// نرسیده: لینک بسته یا در RTO پیاپی، یا بیش از l627Wait از پایان گذشته: پاسخ دوباره. میان این دو،
// زیراتصال تا همان مهلت (بیشینه l627WaitMax از پایان اتصال) نگه داشته می‌شود.
//
// HS2_L627_LATEFIN (تنها خارج): زیراتصالی که پس از FIN خارج می‌پیوندد و همهٔ بایت‌ها را
// از بافر hedge می‌گیرد، FIN را هم می‌گیرد. پیش‌تر ایران پاسخ کامل داشت و پایانش را نه.
var (
	l627Rec atomic.Bool
	l627Fin atomic.Bool
	l627Ack atomic.Bool
)

const (
	l627WaitMin = 400 * time.Millisecond // TLP یا نخستین RTO پیوند ۸۴ میلی‌ثانیه‌ای گذشته است
	l627WaitMax = time.Second
	l627Poll    = 25 * time.Millisecond
)

func init() {
	l627Rec.Store(envBoolDefault("HS2_L627_KEEPREC", true))
	l627Fin.Store(envBoolDefault("HS2_L627_LATEFIN", false))
	l627Ack.Store(envBoolDefault("HS2_L627_ACKPROOF", true))
}

var l627Stat struct {
	kept, served, sent, bytes atomic.Uint64 // نگه داشته؛ زیراتصال دیررس؛ پاسخ کامل نوشته شد؛ بایت آن
	big, full, fin            atomic.Uint64 // پاسخ بزرگ‌تر از سقف؛ سقف سراسری پر؛ FIN دیررس
	live                      atomic.Int64  // رونوشت اتصال‌های باز
	acked, waited, unmarked   atomic.Uint64 // با سند ACK دوباره فرستاده نشد؛ برای سند صبر کرد؛ بی سند (لینک ناشناخته)
	look, gap, first          atomic.Uint64 // ایران (mconn_l627_iran.go)
	ackSkip                   atomic.Uint64 // HS2_L627_ACKDST: لینک شنیده‌شده بود ولی هیچ‌کدام تأیید تازه نداشت
}

func l627LogPart() string {
	s := &l627Stat
	return fmt.Sprintf(" · l627 keeprec %v kept %d served %d sent %d (%d B) big %d full %d live %d KB ackproof %v acked %d waited %d unmarked %d latefin %v fin %d hclook %v look %d gap %d firstwait %v opens %d", l627Rec.Load(),
		s.kept.Load(), s.served.Load(), s.sent.Load(), s.bytes.Load(), s.big.Load(), s.full.Load(), s.live.Load()>>10,
		l627Ack.Load(), s.acked.Load(), s.waited.Load(), s.unmarked.Load(), l627Fin.Load(), s.fin.Load(),
		l627Look.Load(), s.look.Load(), s.gap.Load(), l627First.Load(), s.first.Load()) + l637LogPart()
}

// l627State (زیر m.mu): رونوشت [0, len(buf)) پاسخ.
type l627State struct {
	l627Buf []byte
	l627EOF bool // CloseWrite: مقصد پاسخ را با EOF تمام کرد (Close تنها، شاید پیش از پایان مقصد باشد)
	l627Off bool // دیگر نه: پیش از FIN ایران آغاز شد، بزرگ است یا سقف پر بود
}

// l627KeepLocked (write0، پس از هر تکهٔ فرستاده‌شده): p همان بایت‌هایی است که به sendOff رسید.
func (m *mConn) l627KeepLocked(p []byte) {
	if m.iran || m.l627Off || !l627Rec.Load() {
		return
	}
	n := len(m.l627Buf)
	switch {
	case !m.peerFin || m.raw1 != nil || uint64(n+len(p)) != m.sendOff:
	case n+len(p) > l620ConnMax:
		l627Stat.big.Add(1)
	case l627Stat.live.Load()+int64(len(p)) > l620CapV.Load():
		l627Stat.full.Add(1)
	default:
		l627Stat.live.Add(int64(len(p)))
		m.l627Buf = append(m.l627Buf, p...)
		return
	}
	m.l627DropLocked()
}

func (m *mConn) l627DropLocked() {
	l627Stat.live.Add(-int64(len(m.l627Buf)))
	m.l627Buf, m.l627Off = nil, true
}

// l627Put (mconnTable.remove، پیش از رفتن m از جدول؛ clean: l606Clean).
func (t *mconnTable) l627Put(m *mConn, clean bool) {
	if m.iran {
		return
	}
	m.mu.Lock()
	data := m.l627Buf
	ok := clean && m.l627EOF && len(data) > 0 && uint64(len(data)) == m.sendOff
	p := m.primary.Load()
	m.l627DropLocked()
	m.mu.Unlock()
	if !ok || !l627Rec.Load() || !l502TombOn.Load() {
		return
	}
	a := &l620Ans{id: m.id, at: time.Now(), data: data, rec: true}
	switch {
	case p == nil:
	case l627Ack.Load():
		a.sub = p
	default:
		a.l620Mark(p)
	}
	l627Stat.kept.Add(1)
	t.l620.put(a)
	t.l620.l627Mark(a)
}

// l627SubMark: لینک s و جایی از bytes_acked آن که همهٔ بایت‌های نوشته‌شده تا اکنون را می‌پوشاند.
func l627SubMark(s *msub) (*net.TCPConn, uint64) {
	tc := subTCP(s)
	if tc == nil {
		return nil, 0
	}
	q, ok := tcpOutq(tc) // پیش از bytes_acked: ACK میان این دو نشان را تنها دیرتر می‌کند
	la, ok2 := subTCPAck(tc)
	if !ok || !ok2 {
		return nil, 0
	}
	return tc, la.acked + q
}

// l627Mark: نشان سند a، همین که زیراتصال همهٔ پاسخ را به سوکت داده باشد.
func (st *l620Store) l627Mark(a *l620Ans) {
	st.mu.Lock()
	s, n := a.sub, uint64(len(a.data))
	st.mu.Unlock()
	if s == nil || n == 0 {
		return
	}
	s.m.mu.Lock()
	ok := s.wrLo == 0 && s.wrHi >= n
	s.m.mu.Unlock()
	if !ok {
		return
	}
	mark := st.mark
	if mark == nil {
		mark = l627SubMark
	}
	tc, end := mark(s)
	st.mu.Lock()
	if a.sub != nil {
		a.sub, a.tc, a.acked = nil, tc, end
	}
	st.mu.Unlock()
}

// l627Lost: آیا پاسخ a باید دوباره برود؟ false: ایران آن را دارد یا پاسخ دیگر در انبار نیست.
func (st *l620Store) l627Lost(a *l620Ans, die <-chan struct{}) bool {
	look := st.ack
	if look == nil {
		look = subTCPAck
	}
	for first := true; ; first = false {
		st.l627Mark(a)
		st.mu.Lock()
		gone, s, tc, end := a.gone, a.sub, a.tc, a.acked
		st.mu.Unlock()
		wait := l627WaitMin
		switch {
		case gone:
			return false
		case tc != nil:
			la, ok := look(tc)
			if ok && la.acked >= end {
				l627Stat.acked.Add(1)
				st.mu.Lock()
				st.dropLocked(a)
				st.mu.Unlock()
				return false
			}
			if !ok || la.rtoLoss {
				return true
			}
			wait = min(max(4*la.srtt, l627WaitMin), l627WaitMax)
		case s == nil:
			l627Stat.unmarked.Add(1)
			return true
		}
		left := wait - time.Since(a.at)
		if left <= 0 {
			return true
		}
		if first {
			l627Stat.waited.Add(1)
		}
		select {
		case <-time.After(min(left, l627Poll)):
		case <-die:
			return false
		}
	}
}

// l627Late (serveMConnSub): زیراتصال دیررس اتصالی که پاسخش هست؛ true: پاسخ گرفت.
func l627Late(st *smux.Stream, t *mconnTable, id uint64, port int, role byte, traffic *exitTraffic, mtr *linkMeter) bool {
	if !l627Rec.Load() || role != mconnRoleFirst && role != mconnRoleHedge && role != mconnRoleJoin {
		return false
	}
	a, data := t.l620.getRec(id)
	if a == nil {
		return false
	}
	age := time.Since(a.at)
	if l627Ack.Load() && !t.l620.l627Lost(a, st.GetDieCh()) {
		rtrace("%x exit l627: port %d late sub role %d after %v: no resend", id, port, role, age.Round(time.Millisecond))
		return false
	}
	l627Stat.served.Add(1)
	rtrace("%x exit l627: port %d late sub role %d after %v gets the kept answer (%d B)", id, port, role, age.Round(time.Millisecond), len(data))
	c := traffic.openSub(mtr)
	mconnStat.exitSubs.Add(1)
	defer func() {
		st.Close()
		traffic.done(c)
		mconnStat.exitSubs.Add(-1)
	}()
	w := exitCountedStream{st, c}
	st.SetDeadline(time.Now().Add(l620For))
	fin := uint64(len(data))
	for off := 0; off < len(data); {
		k := min(len(data)-off, mChunkMax)
		b := getChunkN(mRecData, mDataHdr+k)
		copy(b.buf[mDataHdr:], data[off:off+k])
		b.buf[9], b.buf[10] = byte(k>>8), byte(k)
		b.setOff(uint64(off))
		_, err := w.Write(b.buf[:mDataHdr+k])
		putChunk(b)
		if err != nil {
			return true
		}
		off += k
	}
	b := getChunk(mRecFin)
	b.setOff(fin)
	_, err := w.Write(b.buf[:mFinLen])
	putChunk(b)
	if err == nil {
		l627Stat.sent.Add(1)
		l627Stat.bytes.Add(fin)
		io.Copy(io.Discard, st) // بازپخش درخواست دور ریخته می‌شود؛ ایران پس از پایان می‌بندد
	}
	return true
}

// l627FinLocked (attachWith): s پس از FIN خارج پیوست و همهٔ بایت‌ها را گرفت.
func (m *mConn) l627FinLocked(s *msub) {
	if m.iran || !l627Fin.Load() || !m.wclosed || m.sendOff == 0 || m.mode != planeLight || !s.lastHole.IsZero() {
		return
	}
	l627Stat.fin.Add(1)
	c := getChunk(mRecFin)
	c.setOff(m.sendOff)
	s.push(c)
	m.tr.ev("l627: sub %d joined after the FIN, FIN at %d", s.idx, m.sendOff)
}
