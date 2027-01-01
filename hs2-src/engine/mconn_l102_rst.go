package engine

import (
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"time"
)

// The first link ends at once (an RST, its process or its judge), not in
// silence, in the middle of an upgrade. What was under way on it, raw bytes
// either way and the first records, was lost, and each side ended the
// connection the moment it saw the end ("neither side can tell what the other
// reads", subGone). Both still have those bytes, and the RESCUE in the upgrade
// (mconn_splithalf.go) says what each of them read: Iran sends it at once on
// another link, the exit waits for it as for a raw connection (l597Hold: Iran
// may hear of the end much later). Until then the first sub stays in place as
// a frozen one does: queued for, nothing written. If no RESCUE comes of it the
// connection ends as before.

const (
	l102RstTry  = 8 * time.Second // Iran: opening another link
	l102RstPoll = 50 * time.Millisecond
)

var errL102RstLost = errors.New("mconn: first link died in the upgrade")

type l102RstSt struct {
	l102RstCh   chan struct{} // under mu: the first sub's link ended in the upgrade; closed: decided
	l102RstOver bool
}

var l102RstStat struct{ iran, exit, saved, lost atomic.Uint64 }

func l102RstLogPart() string {
	s := &l102RstStat
	return fmt.Sprintf(" · link died iran %d exit %d saved %d lost %d", s.iran.Load(), s.exit.Load(), s.saved.Load(), s.lost.Load())
}

// l102RstLocked: the first sub's link ended; true: a RESCUE decides, not this end.
func (m *mConn) l102RstLocked() bool {
	if m.l102RstCh != nil {
		return !m.l102RstOver
	}
	s := m.raw1
	if !l102On.Load() || s == nil || s.dead || s.retired || !m.rscCap || m.rscPhase != 0 || m.ended || m.closing ||
		m.iran && m.rawW.Load() || !m.iran && !m.upgraded || // still raw: l587, l597
		!m.rawR.Load() && !s.gated && !m.l102Hold || // records only: their own rules
		!l102Link(s) {
		return false
	}
	if !m.iran && !l597TakeHold() {
		return false
	}
	s.gated = true
	m.l102RstCh = make(chan struct{})
	m.tr.ev("l102: first link died in the upgrade")
	if m.iran {
		l102RstStat.iran.Add(1)
		go m.l102RstIran()
	} else {
		l102RstStat.exit.Add(1)
		go m.l102RstExit(m.l102RstCh)
	}
	return true
}

// l102RawHold (readRaw with rmu: reader; writeRaw without a lock): the raw
// stream failed with err. true: the connection went on as records.
func (m *mConn) l102RawHold(err error, reader bool) bool {
	if !l102On.Load() || err == nil || err == io.EOF || isTimeout(err) {
		return false
	}
	m.mu.Lock()
	ok := m.raw1 != nil && m.l102RstLocked()
	ch := m.l102RstCh
	m.mu.Unlock()
	if !ok {
		return false
	}
	l587Wait(ch, reader, m)
	return m.rscCut.Load() && (!reader || !m.rawR.Load())
}

func (m *mConn) l102RstIran() {
	for end := time.Now().Add(l102RstTry); time.Now().Before(end); time.Sleep(l102RstPoll) {
		m.mu.Lock()
		over := m.ended || m.closing || m.rscPhase != 0
		run := !over && !m.splitHs // else one is under way
		if run && !l573Take(time.Now()) {
			run = false
			l102Stat.limited.Add(1)
		}
		if run {
			m.splitHs = true
		}
		m.mu.Unlock()
		if over {
			break
		}
		if run {
			m.splitHsRescue()
		}
	}
	m.l102RstEnd()
}

func (m *mConn) l102RstExit(ch chan struct{}) {
	t := time.NewTimer(l597Hold)
	defer t.Stop()
	select {
	case <-ch:
	case <-m.die:
	case <-t.C:
	}
	l597Holds.Add(-1)
	m.l102RstEnd()
}

// l102RstWake (rescueSwitched): the RESCUE took the connection over.
func (m *mConn) l102RstWake() {
	m.mu.Lock()
	m.l102RstDoneLocked(true)
	m.mu.Unlock()
}

func (m *mConn) l102RstDoneLocked(saved bool) bool {
	if m.l102RstCh == nil || m.l102RstOver {
		return false
	}
	m.l102RstOver = true
	close(m.l102RstCh)
	if saved {
		l102RstStat.saved.Add(1)
	} else {
		l102RstStat.lost.Add(1)
	}
	return true
}

func (m *mConn) l102RstEnd() {
	m.mu.Lock()
	lost := m.l102RstDoneLocked(false) && !m.ended
	s := m.raw1
	m.mu.Unlock()
	if lost {
		m.subDied(s, errL102RstLost)
	}
}
