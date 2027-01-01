package engine

import (
	"fmt"
	"slices"
	"sync/atomic"
	"time"
)

// The records a side wrote on the first sub right after the upgrade. When that
// link is frozen they wait behind raw bytes that never come. The connection
// then leaves the sub (mconn_splithalf.go) and with it went what only that sub
// had carried: nothing else keeps them for every connection (the sub resend
// stops at 256 KB, and by age while the link still reads). The other side had
// a hole for good; the unit test of step 97b hung on it once in 10 to 20 runs.
//
// So they are held here from the moment the first sub opens until the other
// side consumed them, or l102Keep after the upgrade when the raw bytes before
// them were consumed by then; at most l102HoldConn each and l102HoldAll in the
// process. Over that the move goes on without them (hole counted).

const (
	l102HoldConn = 8 << 20
	l102HoldAll  = 128 << 20
	l102HoldMax  = 15 * time.Second
)

var l102HoldStat struct {
	now, max           atomic.Int64
	conns, moved, full atomic.Uint64
}

type l102Held struct {
	c *mchunk
	w uint32 // the sub's written mark after it (darkcallMarks, wraps)
}

// l102HoldSt (mConn, under mu).
type l102HoldSt struct {
	l102Hold bool // the first sub's records are held now
	l102Gap  bool // ... and one could not be
	l102List []l102Held
	l102B    int
	l102RawW uint32 // the written mark at the end of the raw bytes
	l102T0   time.Time
}

func l102HoldLogPart() string {
	s := &l102HoldStat
	return fmt.Sprintf(" · hold conns %d now %d KB max %d KB moved %d full %d", s.conns.Load(), s.now.Load()>>10, s.max.Load()>>10, s.moved.Load(), s.full.Load())
}

// l102HoldStartLocked: the first sub opens for records (steps 3 and 4).
func (m *mConn) l102HoldStartLocked() {
	if !m.rscCap || m.l102Hold || !m.splitHsLink() {
		return
	}
	m.l102Hold, m.l102T0 = true, time.Now()
	m.l102RawW, _, _ = darkcallMarks(m.raw1)
	l102HoldStat.conns.Add(1)
	time.AfterFunc(l102Keep, m.l102HoldTick)
}

func (m *mConn) l102HoldTick() {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.l102Hold {
		return
	}
	if !m.ended && m.rscPhase == 0 && time.Since(m.l102T0) < l102HoldMax {
		if _, c, ok := darkcallMarks(m.raw1); ok && int32(c-m.l102RawW) < 0 { // a slow link still brings the raw bytes
			time.AfterFunc(l102Keep/4, m.l102HoldTick)
			return
		}
	}
	m.l102HoldEndLocked()
}

func (m *mConn) l102HoldEndLocked() {
	m.l102Hold = false
	m.l102DropLocked(len(m.l102List))
	m.l102List = nil
}

func (m *mConn) l102DropLocked(n int) {
	b := 0
	for _, h := range m.l102List[:n] {
		b += h.c.n
		h.c.unref()
	}
	clear(m.l102List[:n])
	m.l102List = m.l102List[n:]
	m.l102B -= b
	l102HoldStat.now.Add(-int64(b))
}

// l102HoldLocked (the first sub's writeLoop): cs were just written on s.
func (m *mConn) l102HoldLocked(s *msub, cs []*mchunk) {
	if m.ended {
		m.l102HoldEndLocked()
		return
	}
	w, c, ok := darkcallMarks(s)
	if ok {
		n := 0
		for n < len(m.l102List) && int32(c-m.l102List[n].w) >= 0 {
			n++
		}
		if n > 0 {
			m.l102DropLocked(n)
		}
	}
	for _, x := range cs {
		if x == nil || !x.seq() {
			continue
		}
		if m.l102B+x.n > l102HoldConn || l102HoldStat.now.Load()+int64(x.n) > l102HoldAll {
			if !m.l102Gap {
				m.l102Gap = true
				l102HoldStat.full.Add(1)
			}
			continue
		}
		x.refs.Add(1)
		m.l102List = append(m.l102List, l102Held{x, w})
		m.l102B += x.n
		if v := l102HoldStat.now.Add(int64(x.n)); v > l102HoldStat.max.Load() {
			l102HoldStat.max.Store(v)
		}
	}
}

// l102LeftLocked: what only the first sub old may have: its queue, what it is
// writing and what is held, in offset order, each once.
func (m *mConn) l102LeftLocked(old *msub) []*mchunk {
	cs := subSeqChunks(old)
	if len(m.l102List) == 0 {
		return cs
	}
	for _, h := range m.l102List {
		cs = append(cs, h.c)
	}
	sortChunks(cs)
	l102HoldStat.moved.Add(1)
	return slices.CompactFunc(cs, func(a, b *mchunk) bool { return a == b })
}
