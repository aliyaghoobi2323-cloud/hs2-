package engine

import (
	"errors"
	"time"
)

// RESCUE in the middle of an upgrade (split links, HS2_L97_HALFDEAD).
//
// A raw connection becomes one of records after 1.3 to 1.5 s (mconn_raw.go).
// Iran says where its raw bytes end, Kharej answers where its own do, and Iran
// reads the first sub up to there. When Kharej's half of that link is dead by
// then, those bytes never come. Kharej may not even answer: its raw writer is
// blocked on the link and only when it returns is the boundary known. Every
// rescue refuses a connection in this state ("handshaking"), so it stood until
// the link was closed, and ended with it: all the broken connections of step 97
// were these (the same happens on a reverse link).
//
// Both ends keep their raw ring for it (splitHsKeep). Iran sends the ordinary
// RESCUE(Bi, Ri) on a sub of another link; Kharej stops its raw writer, answers
// ACK(Bk, Rk), resends [Ri, Bk) and Iran [Rk, Bi), as for a connection that is
// still raw. Records written since then keep their offsets; those that only the
// first sub holds move to the other one. An exit takes this from a split link's
// peer only: an older one would call it a protocol error.

var errSplitHsLeft = errors.New("mconn: first sub left in the upgrade (dead half)")

// splitHsKeep (the sweeper, under wmu): the raw ring may still be asked for.
func (m *mConn) splitHsKeep(now time.Time) bool {
	if m.ring.last.Load() == 0 { // nothing written: raw1 may not be set yet (the sweeper holds no mu)
		return false
	}
	if m.l102RingKeep(now) { // any kind of link (mconn_l102_upgmove.go)
		return true
	}
	if !splitHalfOn || m.raw1 == nil || m.rawW.Load() {
		return false
	}
	keep := rescueKeep
	if m.iran && !m.rawR.Load() { // all of the exit's raw bytes came; our own last ones may be lost
		keep = l102Keep
	}
	return m.splitHsLink() && monoNano(now)-m.ring.last.Load() <= int64(keep)
}

// splitHsLink: the first sub is on a split link. Kharej's raw ring then grows
// to what Iran has not read yet (l604RawKeep): a download stuck with more than
// rescueRingCap in flight was answered with a NAK and ended.
func (m *mConn) splitHsLink() bool {
	if l102Link(m.raw1) { // HS2_L102_UPGMOVE: any kind of link
		return true
	}
	if !splitHalfOn || m.raw1 == nil {
		return false
	}
	mtr := dcMeterOf(m.raw1)
	return mtr != nil && mtr.split
}

// splitHsRescues (Iran, rescueWatch): the upgrades whose first sub is on a link
// of set. An Iran that has all of the exit's raw bytes (rawR off) is one too, as
// long as its own are kept: when its half of the link is the dead one the exit
// never gets them, and everything after them waits behind that hole for good.
func splitHsRescues(set map[any]bool) {
	now := monoNano(time.Now())
	rescueConns.Range(func(k, _ any) bool {
		m := k.(*mConn)
		if last := m.ring.last.Load(); !m.iran || m.rawW.Load() || !m.rawR.Load() && (last == 0 || now-last > int64(l102Keep)) {
			return true
		}
		m.mu.Lock()
		ok := m.rscCap && m.rscPhase == 0 && !m.splitHs && m.raw1 != nil && !m.raw1.dead && !m.ended && !m.closing && set[m.raw1.key]
		if ok {
			m.splitHs = true
		}
		m.mu.Unlock()
		if ok {
			go m.splitHsRescue()
		}
		return true
	})
}

// splitHsSubLocked: a sub to send RESCUE on (nil: none).
func (m *mConn) splitHsSubLocked() *msub {
	for _, s := range m.subs {
		if mtr := dcMeterOf(s); s != m.raw1 && !s.dead && !s.retired && !s.bulk.Load() && (mtr == nil || !mtr.halfDead.Load()) && !l102FrozenHas(s.key) {
			return s
		}
	}
	return nil
}

// splitHsRescue (Iran; splitHs set): see the head of this file.
func (m *mConn) splitHsRescue() {
	m.mu.Lock()
	s := m.splitHsSubLocked()
	avoid := append([]any{avoidKey(m.raw1.key)}, m.deadAvoidLocked()...)
	for _, x := range m.subs {
		if x != m.raw1 && x.key != nil {
			avoid = append(avoid, avoidKey(x.key))
		}
	}
	avoid = l102Avoid(avoid)
	m.mu.Unlock()
	var fresh *msub
	if s == nil {
		sub, key, err := m.open(planeLight, l480WithLiveAlways(avoid))
		m.mu.Lock()
		if err != nil || m.ended || m.closing {
			m.splitHs = false // the next look asks again
			m.mu.Unlock()
			if err == nil {
				sub.Close()
			}
			splitHalfStat.hsNo.Add(1)
			return
		}
		s = m.addSubLocked(sub, key, false)
		fresh = s
		m.mu.Unlock()
		splitHalfStat.hsOpen.Add(1)
	}
	if !m.splitHsCut() {
		if fresh != nil {
			m.startSub(fresh)
		}
		return
	}
	ri := uint64(m.rawRecvd.Load())
	m.mu.Lock()
	if s.dead { // it died while the locks were taken: nobody would report that death again
		if x := m.splitHsSubLocked(); x != nil {
			s, fresh = x, nil
		} else if !m.ended {
			avoid = append(avoid, avoidKey(s.key))
			m.mu.Unlock() // the reader and the writer wait for the switch either way
			sub, key, err := m.open(planeLight, l480WithLiveAlways(avoid))
			m.mu.Lock()
			if err == nil {
				s = m.addSubLocked(sub, key, false)
				fresh = s
			}
		}
	}
	m.splitHsLeaveLocked(s)
	m.rscPhase, m.rscBi, m.rscRi, m.rscSub, m.rscT0 = 1, m.hsBi, ri, s, time.Now()
	s.push(rescueRec(mRecRescue, m.hsBi, ri))
	m.sendCond.Broadcast()
	rtrace("%x iran RESCUE(%d,%d) in the upgrade, on sub %d", m.id, m.hsBi, ri, s.idx)
	m.tr.ev("split: first sub's half is dead: RESCUE(%d,%d) on sub %d", m.hsBi, ri, s.idx)
	lost := s.dead
	m.mu.Unlock()
	m.rescueSwitched(ri)
	splitHalfStat.hs.Add(1)
	if lost {
		m.end(errMConnSubsDied, false)
		return
	}
	if fresh != nil {
		m.mu.Lock()
		ended := m.ended
		m.mu.Unlock()
		if ended { // during an open above
			fresh.close()
			return
		}
		m.startSub(fresh)
	}
	m.goManage()
}

// splitHsCut is cutRaw for a side whose writer may have left raw already. true:
// rmu and wmu are held, and rescueSwitched must follow. false: the connection
// ended, nothing was touched. (Iran gave up here too when its reader had got all
// of the exit's raw bytes since it was chosen. Its own may still be lost.)
func (m *mConn) splitHsCut() bool {
	m.mu.Lock()
	if m.ended {
		m.mu.Unlock()
		return false
	}
	m.rscDone = make(chan struct{})
	m.rscCut.Store(true)
	m.rscOld = m.raw1 // switchRead, if it runs right now, starts no reader on it
	if m.rawR.Swap(false) {
		m.interruptRead()
	}
	if d, ok := m.raw1.rw.(interface{ SetWriteDeadline(time.Time) error }); ok && m.rawW.Load() {
		d.SetWriteDeadline(time.Unix(1, 0))
	}
	m.mu.Unlock()
	t0 := time.Now()
	m.rmu.Lock()
	m.wmu.Lock()
	if d := time.Since(t0); d > time.Second {
		rescueStat.cutSlow.Add(1)
		rtrace("%x cut slow %v iran=%v (in the upgrade)", m.id, d.Round(time.Millisecond), m.iran)
	}
	return true
}

// splitHsLeaveLocked: the first sub carries nothing more; the records only it
// holds go on s. Its end says nothing about the connection (rrAband).
func (m *mConn) splitHsLeaveLocked(s *msub) {
	old := m.raw1
	m.handshaking = false
	m.upgSafeDoneLocked()
	if cs := fx212SkipHeld(m.l102LeftLocked(old), s); len(cs) > 0 {
		pushFrontLocked(s, cs)
	}
	m.l102HoldEndLocked()
	old.rrAband = true
	m.abandonRawLocked()
}

// splitHsServeOKLocked (Kharej): RESCUE of a connection whose upgrade began.
func (m *mConn) splitHsServeOKLocked(s *msub, bi uint64) bool {
	if !splitHalfOn && !l102On.Load() || m.iran || !m.rscCap || m.rscPhase != 0 || m.raw1 == nil || s == m.raw1 || !m.upgraded || m.ended || bi != m.hsBi {
		return false
	}
	return l102On.Load() || m.splitHsLink()
}

func (m *mConn) splitHsServe(s *msub, bi, ri uint64) {
	m.mu.Lock()
	reading := m.rawR.Load()
	m.mu.Unlock()
	if !m.splitHsCut() {
		return
	}
	rk := bi
	if reading {
		rk = min(bi, uint64(m.rawRecvd.Load()))
	}
	m.mu.Lock()
	bk := m.hsBk
	if m.rawW.Load() { // our answer never went out: the writer stood on the dead link
		bk = uint64(m.rawSent.Load())
		m.hsBk, m.sendOff = bk, bk
		m.rawW.Store(false)
		m.setStateLocked(mStateDual)
		splitHalfStat.servedRe.Add(1)
	}
	data, covered := []byte(nil), true
	if ri < bk { // ri > bk: rs169 M5, a cut write went out whole
		data, covered = m.ring.get(ri, bk)
	}
	kind := byte(mRecRescueAck)
	if !covered {
		kind, data = mRecRescueNak, nil
		splitHalfStat.servedNak.Add(1)
	}
	old := m.raw1
	m.splitHsLeaveLocked(s)
	s.push(rescueRec(kind, bk, rk))
	pushResendLocked(s, ri, data)
	if m.wclosed {
		c := getChunk(mRecFin)
		c.setOff(m.sendOff)
		s.push(c)
	}
	m.sendCond.Broadcast()
	m.rscPhase, m.rscSub = 2, s
	m.rescueServedLocked(bi, ri, bk, rk, kind, data)
	m.rescueForgetLocked()
	m.tr.ev("split: RESCUE(%d,%d) in the upgrade: answer %#x (%d,%d), resent %d", bi, ri, kind, bk, rk, len(data))
	rtrace("%x exit served in the upgrade %#x (%d,%d) resent %d", m.id, kind, bk, rk, len(data))
	m.mu.Unlock()
	m.rescueSwitched(rk)
	splitHalfStat.served.Add(1)
	if covered { // else Iran still reads it
		go m.subDied(old, errSplitHsLeft)
	}
	m.goManage()
}
