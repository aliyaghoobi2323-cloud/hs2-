package engine

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// l562 HS2_L562_RAWUP (default on since rc15p17, =0 turns it off; both
// sides; no wire change; Iran's half carries the gain, l562 VERDICT).
//
// lab1 l562 HB14/da994d: half the links were cut while connections were in
// the raw -> records handshake (mconn_raw.go). Kharej had read UPGRADE(Bi)
// and sent UPGRADE(Bk); Iran got it, finished step 3 and pushed UPACK on both
// subs, both on cut links. Iran then opened fresh subs on live links and went
// on. Kharej never saw an UPACK, so it still counted as handshaking when its
// raw first sub died 20 s later, and subGone ended the connection with two or
// three live subs (38 connections in that run).
//
// The handshake protects one thing: no record may be written on the first sub
// while Iran may still read it raw. Once that sub is dead here nothing is
// written on it any more. With the key Kharej then treats the handshake as
// over and the death as any records sub's death, if
//   - our boundary is fixed (rawW false: Bk was sent or is queued), so all we
//     send from now on is a record with its own offset;
//   - our raw reader read every raw byte of Iran's up to Bi and switched. (If
//     bytes are missing the raw reader itself ends the connection.)
//
// What Kharej cannot know is whether Iran read all Bk raw bytes. It does not
// have to: Iran's reader leaves raw only at exactly Bk bytes, and records
// before that wait in reassembly by offset. If raw bytes are missing Iran's
// raw reader ends the connection on the dead sub, as today. Nothing is ever
// delivered twice or with a hole.
//
// Iran may not have seen Bk (its handshake sub died): it asks again with
// UPGRADE(Bi) on another sub (b449j), and Kharej still answers with Bk
// (upgSafeRepeatLocked). The death then goes through subGone's ordinary
// rules: a lost chunk or no sub left end the connection as for any sub.
//
// Iran's half (HD31/498706: UPGRADE itself was lost, 22-58 connections a
// run): when the handshake sub dies b449j asks again on a fresh sub, but that
// open took any link, and in a cut the silent ones look the emptiest: none of
// the repeats reached Kharej and all ended at upgSafeWait. With the key the
// fresh sub is opened on a link heard from lately (l480WithLiveAlways, what
// l511's replacement opens use).
//
// Iran's third part (round 3): the raw first sub's end while Iran waits for
// Bk ended the connection in readRaw, silently (EOF counts as a close). But
// Iran knows how many raw bytes it has delivered, so the reader waits for Bk
// (l562RawWait, at most upgSafeWait): all Bk bytes here = nothing was lost and
// the records go on; fewer = the old end. b449j's repeat goes on meanwhile,
// also after that sub's death (l562RawGoneOKLocked).
//
// Iran's fourth part (round 4, MR62/MR64): most of what was left died because
// the UPGRADE was lost on a cut link and both ends of the raw sub's link died
// at the same second: the exit, which never saw an UPGRADE, was gone before
// Iran asked again. So Iran asks early (l562AskEarly): no Bk within l562AskK
// srtt (l562AskMin..l562AskMax; l562AskDef without a srtt) of the UPGRADE →
// UPGRADE(Bi) again on a fresh sub over a link heard lately, once more after
// twice that. Nothing is closed and no death is needed. Safe when the first
// one was only late, and with an older exit: the boundary is the same; an exit
// that saw one UPGRADE answers the second with the same Bk (b449j, on by
// default) or ignores it once the handshake is over; Iran ignores
// a second Bk; the extra sub is an ordinary join, and goes again once idle
// (l562ExtraLocked).
var l562RawUp atomic.Bool

func init() { l562RawUp.Store(envBoolDefault("HS2_L562_RAWUP", true)) }

var l562RawStat struct {
	kept    atomic.Uint64 // raw first sub deaths in the handshake survived
	refused atomic.Uint64 // ... not: raw bytes unread, or no reply yet
	reply   atomic.Uint64 // repeated UPGRADEs answered after that
	wait    atomic.Uint64 // Iran: raw ends that waited for Bk
	whole   atomic.Uint64 // ... and had every raw byte
	ask     atomic.Uint64 // ... and asked for Bk again at once
	early   atomic.Uint64 // Iran: UPGRADE asked again with no death, no Bk in time
	askNo   atomic.Uint64 // ... or after a raw end: no fresh sub opened
	short   atomic.Uint64 // ... and lacked some, or no Bk came: ended
	extra   atomic.Uint64 // l569: subs over two closed after a repeat
}

func l562RawLogPart() string {
	return fmt.Sprintf(" · l562 rawup on %v kept %d refused %d reply %d wait %d ask %d whole %d short %d early %d askno %d extra %d", l562RawUp.Load(),
		l562RawStat.kept.Load(), l562RawStat.refused.Load(), l562RawStat.reply.Load(),
		l562RawStat.wait.Load(), l562RawStat.ask.Load(), l562RawStat.whole.Load(), l562RawStat.short.Load(),
		l562RawStat.early.Load(), l562RawStat.askNo.Load(), l562RawStat.extra.Load())
}

// l562RawUpLocked (subGone, m.handshaking, s removed): true when the
// handshake is over by the first sub's death and the connection may live on.
// Caller holds m.mu.
func (m *mConn) l562RawUpLocked(s *msub) bool {
	if !l562RawUp.Load() || m.iran || s != m.raw1 || !m.upgraded || m.ended || m.closing {
		return false
	}
	lim := m.rLimit.Load()
	if m.rawW.Load() || m.rawR.Load() || lim < 0 || m.rawRecvd.Load() < lim {
		l562RawStat.refused.Add(1)
		return false
	}
	m.handshaking = false
	m.hsRawDead = true
	// s was gated until now: it carried none of our records, so a live sub that
	// joined within mHoleSafe lacks nothing by its death (subGone's lost still
	// counts a chunk queued on s alone).
	s.l554Moved = true
	m.upgSafeDoneLocked()
	l562RawStat.kept.Add(1)
	m.tr.ev("l562: raw sub %d died before UPACK, records go on (subs=%d)", s.idx, len(m.subs))
	if b462Dbg {
		log.Printf("l562 rawup %x: raw sub died before UPACK, kept: Bi=%d Bk=%d subs=%d", m.id&0xffffff, m.hsBi, m.hsBk, len(m.subs))
	}
	return true
}

// l562RawGoneOKLocked (upgSafeKeepLocked, Iran): the first sub's death does
// not decide yet, the reader has every byte it got and waits for Bk.
func (m *mConn) l562RawGoneOKLocked() bool {
	return l562RawUp.Load() && m.iran && m.h6 == nil && m.rawR.Load() && !m.peerFin && !m.wclosed
}

// l562RawWait (readRaw, the raw stream failed with err): true once Bk is known
// and every raw byte below it was delivered: the caller's loop switches to the
// records. false: the old end.
func (m *mConn) l562RawWait(err error) bool {
	if !l562RawUp.Load() || !m.iran {
		return false
	}
	m.mu.Lock()
	ok := !m.ended && !m.closing && (m.handshaking || m.rLimit.Load() >= 0) && m.upgSafeOn() && m.l562RawGoneOKLocked()
	if ok && !m.hsRawGone {
		m.hsRawGone = true
		l562RawStat.wait.Add(1)
		if m.handshaking {
			m.upgSafeArmLocked()
			// MR55: the UPGRADE's sub was on a cut link too and lived longer than
			// the wait (59 of 87 waits got no Bk): ask at once on a heard link.
			// The exit answers any number of UPGRADE(Bi) with one Bk.
			if m.rLimit.Load() < 0 && m.hsTries < upgSafeTries {
				m.hsTries++
				l562RawStat.ask.Add(1)
				go m.upgSafeReopen(true)
			}
		}
	}
	m.mu.Unlock()
	if !ok {
		return false
	}
	for end := time.Now().Add(upgSafeWait); ; time.Sleep(20 * time.Millisecond) {
		if lim := m.rLimit.Load(); lim >= 0 {
			got := m.rawRecvd.Load()
			if b462Dbg {
				log.Printf("l562 rawup %x: iran raw sub ended (%v), Bk=%d recvd=%d", m.id&0xffffff, err, lim, got)
			}
			if got >= lim {
				l562RawStat.whole.Add(1)
				return true
			}
			break
		}
		m.mu.Lock()
		over := m.ended || m.closing || !m.rawR.Load()
		m.mu.Unlock()
		if over || time.Now().After(end) {
			break
		}
	}
	l562RawStat.short.Add(1)
	return false
}

// The early repeat's delay after an UPGRADE: l562AskK srtt of the raw sub's
// link (1.5 s at 75 ms), within the bounds. At most l562AskMaxN per handshake.
const (
	l562AskK    = 20
	l562AskMin  = time.Second
	l562AskMax  = 4 * time.Second
	l562AskDef  = 1500 * time.Millisecond
	l562AskMaxN = 2
)

func l562AskDelay(srtt time.Duration, ok bool) time.Duration {
	if !ok || srtt <= 0 {
		return l562AskDef
	}
	return min(max(l562AskK*srtt, l562AskMin), l562AskMax)
}

// l562AskArmLocked (upgradeRawPlane, handshaking just set): the first early
// repeat is due in l562AskDelay. Caller holds m.mu.
func (m *mConn) l562AskArmLocked() {
	if !l562RawUp.Load() || !m.upgSafeOn() {
		return
	}
	d := l562AskDelay(callLateSRTT(m.raw1))
	time.AfterFunc(d, func() { m.l562AskEarly(d) })
}

// l562AskEarly (timer): still no Bk: UPGRADE(Bi) again on a fresh sub.
func (m *mConn) l562AskEarly(d time.Duration) {
	m.mu.Lock()
	if !m.handshaking || m.ended || m.closing || m.rLimit.Load() >= 0 || m.hsAsks >= l562AskMaxN {
		m.mu.Unlock()
		return
	}
	m.hsAsks++
	l562RawStat.early.Add(1)
	if m.hsAsks == 1 && m.rawRecvd.Load() == 0 {
		l578Stat.noBk.Add(1)
	}
	m.tr.ev("l562: no answer to UPGRADE(%d) in %v, asking again (%d)", m.hsBi, d, m.hsAsks)
	if b462Dbg {
		log.Printf("l562 rawup %x: early ask %d after %v, Bi=%d subs=%d", m.id&0xffffff, m.hsAsks, d, m.hsBi, len(m.subs))
	}
	again := m.hsAsks < l562AskMaxN
	m.mu.Unlock()
	if again {
		time.AfterFunc(2*d, func() { m.l562AskEarly(2 * d) })
	}
	m.upgSafeReopen(true)
}

// l562ExtraLocked (l569; the Iran lite tick, s idle for its limit, p the
// primary, m.mu held): true: close s, do not keep it. After repeats of the
// UPGRADE a connection can have three or four live subs. Before rc15p15 the
// idle close took every one but the primary; l560 IDLEKEEP keeps each idle
// one for 10-12.5 min, l568 one on a cut link for as long as it is cut. Two
// are kept as for every connection; over that the worst goes first: on a dark
// link, then a cut one, then a lowered one, then the newest. A call's subs are
// left alone (HS2_MCONN_CALL_SUBS). Once only (rc15p17): from the first time
// the connection is down to two live subs after the handshake it is like any
// other, and a later third sub (a rescue's or l511's replacement, opened before
// the old one closes) is not touched (TestL569ExtraOnce).
func (m *mConn) l562ExtraLocked(s, p *msub) bool {
	if !l562RawUp.Load() || !m.iran || m.hsAsks+m.hsTries == 0 || m.hsExtraOff || p == nil || m.callOn || m.callUp {
		return false
	}
	n, worst, rank := 0, (*msub)(nil), 0
	for _, x := range m.subs {
		if x.retired || x.dead || x.stripe || x.bulk.Load() {
			continue
		}
		n++
		if x == p {
			continue
		}
		r := 3
		switch {
		case b262DarkLocked(x):
			r = 0
		case rescueCutKey(x.key):
			r = 1
		case rescueLowKey(x.key):
			r = 2
		}
		if worst == nil || r <= rank {
			worst, rank = x, r
		}
	}
	if n <= 2 {
		m.hsExtraOff = !m.handshaking
		return false
	}
	if s != worst {
		return false
	}
	l562RawStat.extra.Add(1)
	m.tr.ev("l569: extra sub %d closed (%d live after a repeated UPGRADE)", s.idx, n)
	return true
}

// l562ExtraBusyLocked (as l562ExtraLocked, s not idle): with bytes going both
// ways the exit and Iran may choose different pairs of the three subs, so none
// goes idle. mLiteIdle after the upgrade began the extra one goes by the close
// handshake (no byte rides only there), unless the primary's link was silent
// lately or a receive hole is open.
func (m *mConn) l562ExtraBusyLocked(s, p *msub, now time.Time) bool {
	return m.hsAsks+m.hsTries > 0 && !m.hsExtraOff && now.Sub(m.hsStart) >= mLiteIdle && m.mode == planeLight && m.stN == 0 &&
		mconnCloseHS.Load() && subCloseHS(s.rw) && !m.l537IdleHoldLocked(s, now) && !m.l568ShakyLocked(p, now) &&
		m.l562ExtraLocked(s, p)
}

// l562ExtraAddLocked (addSubLocked, before the new sub is in m.subs): with two
// live subs or fewer after the handshake the new one is not the handshake's
// (upgSafeReopen adds none once it is over): the extra rule ends here, also
// when no tick saw the two.
func (m *mConn) l562ExtraAddLocked() {
	if m.hsAsks+m.hsTries == 0 || m.hsExtraOff || !m.iran || m.handshaking {
		return
	}
	n := 0
	for _, x := range m.subs {
		if !x.retired && !x.dead && !x.stripe && !x.bulk.Load() {
			n++
		}
	}
	m.hsExtraOff = n <= 2
}
