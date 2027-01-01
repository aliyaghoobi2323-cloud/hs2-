package tou

import (
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"net/netip"
	"slices"

	"golang.org/x/crypto/chacha20poly1305"
)

// One datagram: nonce(24, random) | XChaCha20-Poly1305 sealed:
//
//	type(1) len(2) counter(8) time(4, ms on the sender's own clock) body(len) padding
//
// Nothing outside the seal but the nonce, so there is no fixed byte to match.
// Each direction has its own key. Data, ping and pong are also bound (as
// additional data) to the two sides' session ids, 64 random bits each process
// picks at start: a packet recorded before either side restarted opens
// nowhere. Hellos, which tell the ids, are bound to a fixed label instead.
const (
	nonceLen = chacha20poly1305.NonceSizeX
	tagLen   = chacha20poly1305.Overhead
	hdrLen   = 1 + 2 + 8 + 4
	overhead = nonceLen + hdrLen + tagLen

	tHello = 1 // sess(8) echo(8) wall-clock ms(8)
	tData  = 2 // one inner IP packet
	tPing  = 3 // opaque(8); full-size every few
	tPong  = 4 // opaque(8) highest counter(8) packets received(8)

	keySalt    = "hs2 tcp-over-udp v1"
	helloLabel = "hs2-tou hello"
)

type keys struct{ tx, rx cipher.AEAD }

// deriveKeys: one key per direction, under a label of its own, and bound to
// the inner address pair so two paths with one shared key do not mix.
func deriveKeys(shared []byte, p *PathConfig) (keys, error) {
	ini, res := p.inLoc, p.inPeer
	if !p.Initiate {
		ini, res = res, ini
	}
	salt := keySalt
	if p.Proto == protoGRE {
		salt = greSalt // these keys open its hellos only (gre_key.go)
	}
	mk := func(dir string) (cipher.AEAD, error) {
		k, err := hkdf.Key(sha256.New, shared, []byte(salt), fmt.Sprintf("%s %s>%s", dir, ini, res), chacha20poly1305.KeySize)
		if err != nil {
			return nil, err
		}
		return chacha20poly1305.NewX(k)
	}
	i2r, err := mk("initiator to responder")
	if err != nil {
		return keys{}, err
	}
	r2i, err := mk("responder to initiator")
	if err != nil {
		return keys{}, err
	}
	if p.Initiate {
		return keys{tx: i2r, rx: r2i}, nil
	}
	return keys{tx: r2i, rx: i2r}, nil
}

// aadFor binds a packet to the sender's and the receiver's session.
func aadFor(from, to uint64) []byte {
	b := make([]byte, 16)
	binary.BigEndian.PutUint64(b, from)
	binary.BigEndian.PutUint64(b[8:], to)
	return b
}

// seal closes the frame in b: the caller put body at b[nonceLen+hdrLen:]; pad
// bytes of padding follow it. b must have room for the tag. The nonce is
// already in place. Returns the datagram.
func seal(a cipher.AEAD, b []byte, typ byte, bodyLen, pad int, ctr uint64, ms uint32, aad []byte) []byte {
	return sealTail(a, b, typ, bodyLen, nil, pad, ctr, ms, aad)
}

// sealTail is seal with tail at the start of the padding (fec.go), if it fits.
func sealTail(a cipher.AEAD, b []byte, typ byte, bodyLen int, tail []byte, pad int, ctr uint64, ms uint32, aad []byte) []byte {
	h := b[nonceLen:]
	h[0] = typ
	binary.BigEndian.PutUint16(h[1:], uint16(bodyLen))
	binary.BigEndian.PutUint64(h[3:], ctr)
	binary.BigEndian.PutUint32(h[11:], ms)
	end := hdrLen + bodyLen + pad
	clear(h[hdrLen+bodyLen : end])
	if len(tail) <= pad {
		copy(h[hdrLen+bodyLen:], tail)
	}
	out := a.Seal(h[:0], b[:nonceLen], h[:end], aad)
	return b[:nonceLen+len(out)]
}

type frame struct {
	typ  byte
	ctr  uint64
	ms   uint32
	body []byte
	tail []byte // padding
}

var errFrame = errors.New("tou: bad frame")

// open decrypts b in place. A failed Open wipes b, so a caller that wants to
// try twice keeps a copy.
func open(a cipher.AEAD, b, aad []byte) (f frame, err error) {
	if len(b) < overhead {
		return f, errFrame
	}
	p, err := a.Open(b[nonceLen:nonceLen], b[:nonceLen], b[nonceLen:], aad)
	if err != nil {
		return f, errFrame
	}
	n := int(binary.BigEndian.Uint16(p[1:]))
	if hdrLen+n > len(p) {
		return f, errFrame
	}
	return frame{p[0], binary.BigEndian.Uint64(p[3:]), binary.BigEndian.Uint32(p[11:]), p[hdrLen : hdrLen+n], p[hdrLen+n:]}, nil
}

// padFor hides the telling sizes of small packets (bare acks, short writes);
// max is what still fits.
func padFor(n, max int) int {
	pad := 0
	switch {
	case n < 600:
		pad = mrand.IntN(200)
	case n < 1300:
		pad = mrand.IntN(64)
	}
	return min(pad, max)
}

// window is the anti-replay window over a session's counters.
const windowBits = 16384 // ~180 ms of reordering at 1 Gbit/s

type window struct {
	top  uint64 // highest accepted
	bits [windowBits / 64]uint64
}

// ok reports whether c is new, and marks it.
func (w *window) ok(c uint64) bool {
	if c == 0 {
		return false
	}
	if c > w.top {
		if c-w.top >= windowBits {
			clear(w.bits[:])
		} else {
			for i := w.top + 1; i <= c; i++ {
				w.bits[i/64%uint64(len(w.bits))] &^= 1 << (i % 64)
			}
		}
		w.top = c
	} else if w.top-c >= windowBits {
		return false
	}
	wd, bit := &w.bits[c/64%uint64(len(w.bits))], uint64(1)<<(c%64)
	if *wd&bit != 0 {
		return false
	}
	*wd |= bit
	return true
}

// ageGate refuses a packet that was held back far longer than its session's
// quickest recent ones. It compares differences only, so the two clocks need
// not agree; the reference moves with their drift (two half-minute windows).
type ageGate struct {
	started   bool
	prev, cur uint32
	turn      uint32
}

const (
	maxAgeMs  = 10_000
	ageTurnMs = 30_000
)

func (g *ageGate) ok(now, sent uint32) bool {
	off := now - sent
	if !g.started {
		*g = ageGate{true, off, off, now}
		return true
	}
	base := g.prev
	if int32(g.cur-base) < 0 {
		base = g.cur
	}
	if int32(off-base) > maxAgeMs {
		return false
	}
	if now-g.turn >= ageTurnMs {
		g.prev, g.cur, g.turn = g.cur, off, now
	} else if int32(off-g.cur) < 0 {
		g.cur = off
	}
	return true
}

// innerOK: b is an unfragmented IPv4 TCP packet from src to dst of the hs2
// port. toServer: it goes to the side where hs2 listens (the port is the
// destination), else it comes from there.
func innerOK(b []byte, src, dst netip.Addr, ports []uint16, toServer bool) bool {
	if len(b) < 40 || b[0]>>4 != 4 || b[9] != 6 || int(binary.BigEndian.Uint16(b[2:])) != len(b) {
		return false
	}
	ihl := int(b[0]&15) * 4
	if ihl < 20 || len(b) < ihl+20 || binary.BigEndian.Uint16(b[6:])&0x3fff != 0 {
		return false
	}
	if [4]byte(b[12:16]) != src.As4() || [4]byte(b[16:20]) != dst.As4() {
		return false
	}
	at := ihl
	if toServer {
		at += 2
	}
	return slices.Contains(ports, binary.BigEndian.Uint16(b[at:]))
}
