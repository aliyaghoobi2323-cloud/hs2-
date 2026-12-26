package engine

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// HS2_L620_SOFTHC (تنها ایران، بی تغییر سیم): نجات نرم raw نیمه‌بسته.
//
// rescueStart راه raw را پیش از فرستادن RESCUE می‌برید؛ اگر خارج نمی‌پذیرفت (اتصال آن
// سو تمام شده بود) درخواستی که پاسخش در راه بود با RST می‌شکست (l613، اتلاف ۴٪).
//
// درخواست نیمه‌بسته چیزی برای نوشتن ندارد، پس RESCUE همان‌گونه روی پیوستن تازه می‌رود
// ولی خوانندهٔ raw کار خود را ادامه می‌دهد و تنها با رسیدن ACK یا NAK بریده می‌شود؛ بایت‌هایی
// که در این میان از raw آمد با آفست کنار می‌روند. تا تکلیف RESCUE روشن نشده EOF یا خطای
// raw نگه داشته می‌شود: خارجی که RESCUE را پذیرفته جریان raw را می‌بندد و آن بستن پایان
// پاسخ نیست. RST یا نیامدن پاسخ: پیوستن بسته و راه کهنه ادامه می‌یابد.
var l620Soft atomic.Bool

// l620Waits: انتظار برای پاسخ هر RESCUE، سپس همان RESCUE روی پیوستنی تازه. نخستین پیوستن پس از
// قطع گاه روی لینک مردهٔ دیگری می‌افتد (lab3: با ۲٫۵ ثانیه انتظار، پاسخ در ۳٫۱ ثانیه).
var l620Waits = []time.Duration{700 * time.Millisecond, 700 * time.Millisecond, 1400 * time.Millisecond, 2500 * time.Millisecond}

// l620DarkMin: لینکی که بایت بی‌پاسخ دارد و max(این، 2*rtt) نه خوانده و نه ACK گرفته برای
// نجات نرم تاریک است. l597Dark تا 3*srtt صبر می‌کند (پس از جهش تأخیر ۱ تا ۱٫۸ ثانیه)،
// چون نجات سخت اتصال سالم را می‌شکست؛ اینجا بهای خطا تنها یک پیوستن است.
const l620DarkMin = 450 * time.Millisecond

// l620Dark (l597Look با HCWATCH): سنجهٔ لینک برای نجات نرم.
func l620Dark(s *msub, key any, nowc int64) bool {
	if h := l608AckHook.Load(); h != nil { // آزمون‌ها
		return l596Silent(s, nowc) && (*h)(s) >= l620DarkMin
	}
	mtr := dcMeterOf(s)
	l, ok := key.(Link)
	if mtr == nil || !ok {
		return false
	}
	if rd, _, _ := mtr.marks(); rd == 0 || time.Duration(nowc-rd) < l620DarkMin {
		return false // پیش از TCP_INFO
	} else if ts, ok := linkTCPStatsOf(l); !ok || !ts.lastAckOK || ts.unacked == 0 ||
		min(ts.lastAck, time.Duration(nowc-rd)) < max(l620DarkMin, 2*time.Duration(ts.rttUs)*time.Microsecond) {
		return false
	}
	l613HcStat.dark.Add(1)
	return true
}

const (
	l620None    byte = iota
	l620Unknown      // RESCUE رفت و پاسخی نیامد
	l620Refused
)

type l620State struct {
	l620Ch   chan struct{} // نجات نرم در کار؛ بسته: خوانندهٔ raw ادامه دهد (زیر mu)
	l620Sent bool          // RESCUE نوشته شد: پایان raw نگه داشته شود
	l620Ri   uint64        // Ri نخستین RESCUE؛ تکرارش همان را می‌برد (rs169)
	l620St   byte
	l620Try  int    // شمارهٔ این RESCUE در l620Waits
	l620Done bool   // یک دور نجات نرم گذشت و پاسخی نگرفت یا رد شد
	l620Old  []mSub // پیوستن‌های بی پاسخ، تا پایان نجات نرم
	// خارج
	l620Kept *l620Ans // پاسخ برداشته‌شده، تا mconnTable.remove
	l620Data []byte   // جانشین: پاسخ
	l620Rk   uint64
}

var l620SStat struct {
	start, done, refused, lost, held, early atomic.Uint64
}

func init() { l620Soft.Store(envBoolDefault("HS2_L620_SOFTHC", false)) }

func l620SoftLogPart() string {
	s := &l620SStat
	return fmt.Sprintf(" softhc %v start %d done %d refused %d lost %d heldend %d early %d", l620Soft.Load(), s.start.Load(), s.done.Load(), s.refused.Load(), s.lost.Load(), s.held.Load(), s.early.Load())
}

// l620FreeLocked: نجات نرم تمام شد.
func (m *mConn) l620FreeLocked() {
	if m.l620Ch != nil {
		close(m.l620Ch)
		m.l620Ch = nil
	}
}

// l620EndHook: آزمون‌ها، میان خواندن پایان raw و l620Hold.
var l620EndHook atomic.Pointer[func(*mConn, error)]

// l620Hold (readRaw با rmu، پایان یا خطای raw): true یعنی تکلیف RESCUE روشن شد، دوباره بخوان.
func (m *mConn) l620Hold() bool {
	if !m.iran {
		return false
	}
	m.mu.Lock()
	if m.l620Sent && !m.ended && m.rscCut.Load() && !m.rawR.Load() {
		// ACK میان خواندن این پایان و اینجا رسید: خارج raw را با پذیرفتن RESCUE بست. بی این
		// بازبینی rawHalfFin آن را FIN می‌گرفت: پاسخ بریده با پایان تمیز.
		m.mu.Unlock()
		l620SStat.held.Add(1)
		return true
	}
	ch := m.l620Ch
	if ch == nil || !m.l620Sent || m.ended {
		m.mu.Unlock()
		return false
	}
	m.mu.Unlock()
	l620SStat.held.Add(1)
	select {
	case <-ch:
		return true
	case <-m.die:
		return false
	}
}

// l620Rescue (l597Look، lightOpening روشن): false یعنی نگاه دیگری لازم نیست.
func (m *mConn) l620Rescue() (again bool) {
	m.mu.Lock()
	if m.l620Done { // زنجیرهٔ دیگر l597Look (از نوشتن آخر و از FIN دو تا هست)
		m.lightOpening = false
		m.mu.Unlock()
		return false
	}
	l620SStat.start.Add(1)
	m.l620Ch, m.l620St, m.l620Try = make(chan struct{}), l620None, 0
	m.mu.Unlock()
	for try := 0; ; try++ {
		t0 := time.Now()
		m.rescueStart() // l620Ch: نرم
		m.mu.Lock()
		st := m.l620St
		m.l620Try = max(m.l620Try, try+1) // باز نشدن هم یک نوبت است
		if m.rscCut.Load() || m.ended || m.closing || m.peerFin || !m.rawW.Load() || st != l620Unknown || m.l620Try >= len(l620Waits) || m.lightOpening {
			m.l620FreeLocked()
			old := m.l620Old
			m.l620Old = nil
			m.l620Done = st != l620None
			m.mu.Unlock()
			for _, x := range old {
				x.Close()
			}
			if st == l620Refused {
				l620SStat.refused.Add(1)
			} else if st == l620Unknown && !m.rscCut.Load() {
				l620SStat.lost.Add(1)
			}
			return st == l620None
		}
		m.lightOpening = true
		m.mu.Unlock()
		// باز نشد، یا خارج پیوستن را بی پاسخ بست (EOF: اتصال آن سو همان دم تمام می‌شد)
		if d := l597Again - time.Since(t0); d > 0 {
			select {
			case <-time.After(d):
			case <-m.die:
			}
		}
	}
}

// l620Ask (rescueStart به جای cutRaw): RESCUE روی sub، و بریدن raw تنها با پاسخ آن.
func (m *mConn) l620Ask(sub mSub, key any, fresh bool) {
	bi := uint64(m.rawSent.Load())
	m.mu.Lock()
	if m.ended || m.closing || m.peerFin { // پاسخ در این میان کامل رسید
		m.lightOpening = false
		m.mu.Unlock()
		l620SStat.early.Add(1)
		sub.Close()
		return
	}
	if !m.l620Sent {
		m.l620Sent, m.l620Ri = true, uint64(m.rawRecvd.Load())
	}
	ri := m.l620Ri
	m.l620St = l620Unknown
	wait := l620Waits[m.l620Try]
	m.l620Try++
	m.tr.ev("l620: RESCUE(%d,%d) asked, raw stays", bi, ri)
	m.mu.Unlock()

	type answer struct {
		kind byte
		b    [mRescueLen - 1]byte
		err  error
	}
	ch := make(chan answer, 1)
	go func() {
		var a answer
		var b [mRescueLen]byte
		b[0] = mRecRescue
		binary.BigEndian.PutUint64(b[1:9], bi)
		binary.BigEndian.PutUint64(b[9:17], ri)
		if _, a.err = sub.Write(b[:]); a.err == nil {
			_, a.err = io.ReadFull(sub, b[:1])
		}
		if a.kind = b[0]; a.err == nil && (a.kind == mRecRescueAck || a.kind == mRecRescueNak) {
			_, a.err = io.ReadFull(sub, a.b[:])
		}
		ch <- a
	}()
	t := time.NewTimer(wait)
	defer t.Stop()
	a := answer{err: errL620Wait}
	select {
	case a = <-ch:
	case <-t.C:
	case <-m.die:
	}
	if a.err == nil && (a.kind == mRecRescueAck || a.kind == mRecRescueNak) {
		m.l620Switch(sub, key, fresh, a.kind, bi, ri, binary.BigEndian.Uint64(a.b[:8]), binary.BigEndian.Uint64(a.b[8:]))
		return
	}
	m.mu.Lock()
	if a.err == nil && a.kind == mRecRst {
		m.l620St = l620Refused
	}
	m.lightOpening = false
	// بسته نشود تا تکلیف روشن شود: شاید خارج RESCUE را پذیرفته و اتصال آن سو تنها همین
	// زیراتصال را دارد؛ با بستنش تکرار به اتصال تمام‌شده می‌رسید
	m.l620Old = append(m.l620Old, sub)
	m.tr.ev("l620: no answer (%v, kind %#x): raw goes on", a.err, a.kind)
	m.mu.Unlock()
}

var errL620Wait = errors.New("l620: no answer to RESCUE in time")

// l620Switch: بقیهٔ rescueStart، با پاسخی که پیش‌تر خوانده شده است.
func (m *mConn) l620Switch(sub mSub, key any, fresh bool, kind byte, bi, ri, bk, rk uint64) {
	m.cutRaw() // l620Ch را هم می‌بندد
	got := uint64(m.rawRecvd.Load())
	m.mu.Lock()
	m.rawW.Store(false)
	m.lightOpening = false
	m.sendOff = bi
	m.abandonRawLocked()
	s := m.addSubLocked(sub, key, false)
	m.rscPhase, m.rscBi, m.rscRi, m.rscSub = 1, bi, ri, s
	m.rscT0, m.rscFreshI = time.Now(), fresh
	ended := m.ended
	m.mu.Unlock()
	m.rescueSwitched(got)
	rescueStat.started.Add(1)
	l608HStat.hc.Add(1)
	l620SStat.done.Add(1)
	if ended {
		sub.Close()
		return
	}
	var ok bool
	if kind == mRecRescueAck {
		ok = m.onRescueAck(s, bk, rk)
	} else {
		ok = m.onRescueNak(s, bk, rk)
	}
	if !ok {
		m.end(errMConnProto, true)
	}
	m.startSub(s)
	m.goManage()
}
