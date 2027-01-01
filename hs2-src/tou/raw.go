package tou

import (
	"encoding/binary"
	mrand "math/rand/v2"
	"net/netip"
	"os"
	"strconv"
	"sync"
	"time"
)

// The "rawtcp" way of split.go: packets with a TCP header between the pair's
// own two addresses, for routes that let nothing else out of Iran and of TCP
// only what the other end began. It is no TCP: nothing is sent again, nothing
// waits for an acknowledgement, and a datagram is a packet.
//
// Kharej begins: SYN from a port of its own, Iran's SYN-ACK, then a sealed
// beat every second with which Iran learns the flow (the port to send
// to, the numbers to go on with) and which it answers. No answer for rawDead:
// a new flow from another port. Iran's port follows from the shared key and
// the pair; when another program has it, the next of rawPorts is taken.
//
// Each packet carries one TLS-framed record. Flags RST and FIN are ignored:
// anyone can forge them, and a flow that is really shut stops answering.
const (
	tRaw   = 7 // sealed with the hello keys: unix ms(8) Kharej's port(2) Iran's port(2)
	tRawOK = 8 // Iran's answer, the same body

	rawHead    = 32 + 5 // TCP with timestamps, record header
	rawPorts   = 4
	rawDead    = 5 * time.Second
	rawQueueMs = 200                     // longest queue at the cap
	rawLive    = 10 * time.Second        // Iran sends this long after the last beat
	rawHold    = rawLive + 5*time.Second // ... so the port of a flow given up stays silent longer: else the kernel answers with RST

	flFIN, flSYN, flRST, flPSH, flACK = 1, 2, 4, 8, 16
)

// rawCap (HS2_GRE_RAW_MBIT, default 100): this way has no congestion control
// of its own, the TCP inside has; the cap bounds what it can do until then. What is over
// it waits in the fair queue (runner.pace), light connections first.
var rawCap = func() int {
	if n, err := strconv.Atoi(os.Getenv("HS2_GRE_RAW_MBIT")); err == nil && n > 0 {
		return n
	}
	return 100
}()

// rawPort is Iran's n-th port of a pair, below the kernel's own range.
func (k tagKey) rawPort(n int) uint16 { return uint16(20000 + k.sum(0x72617774, uint32(n))%12000) }

// rawFlow is one end's numbers.
type rawFlow struct {
	mu         sync.Mutex
	me, to     netip.Addr
	sport      uint16
	dport      uint16
	snd, rcv   uint32
	ts, tsPeer uint32
	tsAt       time.Time
}

func (f *rawFlow) clock(now time.Time) uint32 {
	if f.tsAt.IsZero() {
		f.ts, f.tsAt = mrand.Uint32(), now
	}
	// never the same twice: receive offload must not glue packets together
	if t := f.ts + uint32(now.Sub(f.tsAt)/time.Millisecond); int32(t-f.ts) > 0 {
		f.ts, f.tsAt = t, now
	} else {
		f.ts++
	}
	return f.ts
}

// packet builds the next segment into b (mu held).
func (f *rawFlow) packet(b []byte, flags byte, data []byte, now time.Time) []byte {
	b = append(b[:0], make([]byte, 20)...)
	binary.BigEndian.PutUint16(b, f.sport)
	binary.BigEndian.PutUint16(b[2:], f.dport)
	binary.BigEndian.PutUint32(b[4:], f.snd)
	win := uint16(501 + f.snd%13)
	if flags&flSYN != 0 {
		win = 64240
		b = append(b, 2, 4, 5, 180, 4, 2)
	} else {
		b = append(b, 1, 1)
	}
	b = append(b, 8, 10)
	b = binary.BigEndian.AppendUint32(b, f.clock(now))
	if flags&flACK != 0 {
		binary.BigEndian.PutUint32(b[8:], f.rcv)
		b = binary.BigEndian.AppendUint32(b, f.tsPeer)
	} else {
		b = append(b, 0, 0, 0, 0)
	}
	if flags&flSYN != 0 {
		b = append(b, 1, 3, 3, 8)
	}
	b[12], b[13] = byte(len(b)/4)<<4, flags
	binary.BigEndian.PutUint16(b[14:], win)
	if len(data) > 0 {
		b = append(b, 0x17, 3, 3, byte(len(data)>>8), byte(len(data)))
		b = append(b, data...)
		f.snd += uint32(len(data) + 5)
	}
	if flags&flSYN != 0 {
		f.snd++
	}
	binary.BigEndian.PutUint16(b[16:], tcpSum(f.me, f.to, b))
	return b
}

// tcpSum is the TCP checksum of b, whose own field is zero.
func tcpSum(src, dst netip.Addr, b []byte) uint16 {
	var s uint64
	add := func(b []byte) {
		for ; len(b) >= 4; b = b[4:] {
			s += uint64(binary.BigEndian.Uint32(b))
		}
		if len(b) >= 2 {
			s += uint64(binary.BigEndian.Uint16(b)) << 16
			b = b[2:]
			if len(b) == 1 {
				s += uint64(b[0]) << 8
			}
		} else if len(b) == 1 {
			s += uint64(b[0]) << 24
		}
	}
	add(src.AsSlice())
	add(dst.AsSlice())
	s += 6 + uint64(len(b))
	add(b)
	for s>>16 != 0 {
		s = s>>16 + s&0xffff
	}
	return ^uint16(s)
}

type rawSeg struct {
	sport, dport uint16
	seq, ack, ts uint32
	flags        byte
	data         []byte // the record's, nil: none
	n            uint32 // of sequence space
}

// parseRaw reads a segment from its TCP header on. The checksum is not looked
// at: what counts is sealed.
func parseRaw(b []byte) (s rawSeg, ok bool) {
	if len(b) < 20 {
		return
	}
	h := int(b[12]>>4) * 4
	if h < 20 || h > len(b) {
		return
	}
	s = rawSeg{sport: binary.BigEndian.Uint16(b), dport: binary.BigEndian.Uint16(b[2:]), seq: binary.BigEndian.Uint32(b[4:]),
		ack: binary.BigEndian.Uint32(b[8:]), flags: b[13], n: uint32(len(b) - h)}
	for o := b[20:h]; len(o) > 0; {
		if o[0] == 1 {
			o = o[1:]
			continue
		}
		if o[0] == 0 || len(o) < 2 || o[1] < 2 || int(o[1]) > len(o) {
			break
		}
		if o[0] == 8 && o[1] == 10 {
			s.ts = binary.BigEndian.Uint32(o[2:])
		}
		o = o[o[1]:]
	}
	if d := b[h:]; len(d) > 5 && d[0] == 0x17 && int(d[3])<<8|int(d[4]) == len(d)-5 {
		s.data = d[5:]
	}
	if s.flags&flSYN != 0 {
		s.n++
	}
	return s, true
}

// saw takes the peer's numbers (mu held).
func (f *rawFlow) saw(s rawSeg, first bool) {
	if e := s.seq + s.n; first || int32(e-f.rcv) > 0 {
		f.rcv, f.tsPeer = e, s.ts
	}
}

// beat is a sealed tRaw or tRawOK.
func (l *link) beat(typ byte, kh, ir uint16, now time.Time) []byte {
	var b [12]byte
	binary.BigEndian.PutUint64(b[:], uint64(now.UnixMilli()))
	binary.BigEndian.PutUint16(b[8:], kh)
	binary.BigEndian.PutUint16(b[10:], ir)
	return l.sealOwn(l.k.tx, typ, b[:], padFor(0, helloPad), []byte(helloLabel), now)
}

// openBeat checks one. Its time must be newer than after: a copy moves nothing.
func (l *link) openBeat(d []byte, typ byte, kh, ir uint16, after uint64, now time.Time) (ms uint64, ok bool) {
	if len(d) > helloMax {
		return
	}
	f, err := open(l.k.rx, append([]byte(nil), d...), []byte(helloLabel))
	if err != nil || f.typ != typ || len(f.body) != 12 || binary.BigEndian.Uint16(f.body[8:]) != kh || binary.BigEndian.Uint16(f.body[10:]) != ir {
		return
	}
	ms = binary.BigEndian.Uint64(f.body)
	return ms, ms > after && now.Sub(time.UnixMilli(int64(ms))).Abs() <= l.p.maxSkew
}
