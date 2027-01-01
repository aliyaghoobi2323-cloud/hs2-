package tou

import (
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	mrand "math/rand/v2"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/chacha20poly1305"
)

// Keys of a carrier over GRE. The frames are wire.go's, but only hellos are
// sealed with keys of the shared key alone. A hello also carries the X25519
// key of its session id, and a session's packets use
//
//	HKDF(shared key | X25519 secret, both ids, both public keys, inner pair, direction)
//
// so who learns the shared key later cannot open what it recorded. An id and
// its private key serve one session: taking a session makes new ones.
//
// The initiating side changes the keys every greRekey or greRekeyPkts packets:
// tRekey and tRekeyed carry new X25519 keys inside the session, which itself
// (ids, counters, replay window) goes on. Nothing is lost: the initiator sends
// with the new keys once it has the answer, the other side once a packet under
// them arrived, and both still open the former ones for greOldKeep after that.
const (
	greSalt  = "hs2 tcp-over-gre v1"
	pubLen   = 32
	tRekey   = 5 // generation(4) public key(32)
	tRekeyed = 6 // the same, the answer

	greRekeyPkts = 1 << 32
	greOldKeep   = 10 * time.Second
	greAskEvery  = time.Second
)

// greRekey: HS2_TOU_REKEY (a duration, 5s at least) is for tests.
var greRekey = func() time.Duration {
	if d, err := time.ParseDuration(os.Getenv("HS2_TOU_REKEY")); err == nil && d >= 5*time.Second {
		return d
	}
	return time.Hour
}()

type offer struct {
	sess uint64
	priv *ecdh.PrivateKey
	pub  []byte
}

func newOffer() (*offer, error) {
	k, err := ecdh.X25519().GenerateKey(crand.Reader)
	if err != nil {
		return nil, err
	}
	return &offer{newSess(), k, k.PublicKey().Bytes()}, nil
}

type greState struct {
	shared []byte
	bind   string // the inner pair, initiator's first
	offer  atomic.Pointer[offer]

	mu  sync.Mutex
	due time.Time // initiator: the next change
	pkt uint64    // ... or at this many packets
	ask *ecdh.PrivateKey
	at  time.Time // ask was sent

	next     *epoch // responder: made, not proven by a packet yet
	nextAsk  []byte // for this public key
	nextPub  []byte
	prev     cipher.AEAD // receive key of the former generation
	prevTill time.Time   // zero: until a packet under the new one came
	room     [2048]byte
}

func newGREState(shared []byte, p *PathConfig) (*greState, error) {
	g := &greState{shared: slices.Clone(shared), bind: innerPair(p)}
	o, err := newOffer()
	g.offer.Store(o)
	return g, err
}

func innerPair(p *PathConfig) string {
	if p.Initiate {
		return p.inLoc.String() + ">" + p.inPeer.String()
	}
	return p.inPeer.String() + ">" + p.inLoc.String()
}

// derive fills e's keys. The caller's e has ids and generation.
func (g *greState) derive(e *epoch, initiate bool, priv *ecdh.PrivateKey, peerPub []byte) error {
	pk, err := ecdh.X25519().NewPublicKey(peerPub)
	if err != nil {
		return err
	}
	dh, err := priv.ECDH(pk) // refuses points of low order
	if err != nil {
		return err
	}
	ikm := slices.Concat(g.shared, dh)
	defer clear(ikm)
	defer clear(dh)
	ids, pubs := aadFor(e.own, e.peer), slices.Concat(priv.PublicKey().Bytes(), peerPub)
	if !initiate {
		ids, pubs = aadFor(e.peer, e.own), slices.Concat(peerPub, priv.PublicKey().Bytes())
	}
	info := func(dir string) string {
		return dir + " " + g.bind + " " + string(binary.BigEndian.AppendUint32(nil, e.gen)) + string(ids) + string(pubs)
	}
	mk := func(dir string) (cipher.AEAD, error) {
		k, err := hkdf.Key(sha256.New, ikm, []byte(greSalt+" session"), info(dir), chacha20poly1305.KeySize)
		if err != nil {
			return nil, err
		}
		defer clear(k)
		return chacha20poly1305.NewX(k)
	}
	i2r, err := mk("initiator to responder")
	if err != nil {
		return err
	}
	r2i, err := mk("responder to initiator")
	if err != nil {
		return err
	}
	if e.tx, e.rx = i2r, r2i; !initiate {
		e.tx, e.rx = r2i, i2r
	}
	return nil
}

// took starts the key life of a session just made with the current offer.
func (l *link) took(now time.Time, e *epoch, peerPub []byte) error {
	g := l.g
	o := g.offer.Load()
	if err := g.derive(e, l.p.Initiate, o.priv, peerPub); err != nil {
		return err
	}
	fresh, err := newOffer()
	if err != nil {
		return err
	}
	e.pub = o.pub
	g.offer.Store(fresh)
	g.mu.Lock()
	defer g.mu.Unlock()
	g.ask, g.next, g.nextAsk, g.nextPub, g.prev = nil, nil, nil, nil, nil
	g.plan(l, now)
	return nil
}

func (g *greState) plan(l *link, now time.Time) {
	g.due = now.Add(time.Duration(float64(greRekey) * (0.9 + 0.2*mrand.Float64())))
	g.pkt = l.ctr.Load() + l.h.rxCount.Load() + greRekeyPkts
}

// openData opens a packet of the session with whichever of its keys fits, and
// returns the epoch in force after it.
func (l *link) openData(b []byte, e *epoch, now time.Time) (frame, *epoch, error) {
	g := l.g
	if g == nil {
		f, err := open(e.rx, b, e.rxAAD)
		return f, e, err
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.prev != nil && !g.prevTill.IsZero() && now.After(g.prevTill) {
		g.prev = nil
	}
	if g.prev == nil && g.next == nil || len(b) > len(g.room) {
		f, err := open(e.rx, b, e.rxAAD)
		return f, e, err
	}
	keep := g.room[:copy(g.room[:], b)] // a failed open wipes b
	f, err := open(e.rx, b, e.rxAAD)
	if err == nil {
		if g.prev != nil && g.prevTill.IsZero() {
			g.prevTill = now.Add(greOldKeep)
		}
		return f, e, nil
	}
	if n := g.next; n != nil {
		copy(b, keep)
		if f, err = open(n.rx, b, e.rxAAD); err == nil {
			g.prev, g.prevTill = e.rx, now.Add(greOldKeep)
			g.next, g.nextAsk, g.nextPub = nil, nil, nil
			l.cur.Store(n)
			l.c.Rekeys.Add(1)
			return f, n, nil
		}
	}
	if g.prev != nil {
		copy(b, keep)
		f, err = open(g.prev, b, e.rxAAD)
	}
	return f, e, err
}

func rekeyBody(gen uint32, pub []byte) []byte {
	return append(binary.BigEndian.AppendUint32(nil, gen), pub...)
}

// rekey is the initiator's request when a change is due or not answered yet.
func (l *link) rekey(now time.Time) []byte {
	g, e := l.g, l.cur.Load()
	if g == nil || e == nil || !l.p.Initiate {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ask == nil {
		if g.prev != nil || now.Before(g.due) && l.ctr.Load()+l.h.rxCount.Load() < g.pkt {
			return nil
		}
		k, err := ecdh.X25519().GenerateKey(crand.Reader)
		if err != nil {
			return nil
		}
		g.ask = k
	} else if now.Sub(g.at) < greAskEvery {
		return nil
	}
	g.at = now
	return l.control(e.tx, tRekey, rekeyBody(e.gen+1, g.ask.PublicKey().Bytes()), padFor(0, greHelloPad), e.txAAD, now)
}

// onRekey is the responder's side: it can open the new keys from here on.
func (l *link) onRekey(body []byte, e *epoch, now time.Time) []byte {
	g := l.g
	if g == nil || l.p.Initiate || len(body) != 4+pubLen || binary.BigEndian.Uint32(body) != e.gen+1 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if pub := body[4:]; g.next == nil || !slices.Equal(pub, g.nextAsk) {
		k, err := ecdh.X25519().GenerateKey(crand.Reader)
		if err != nil {
			return nil
		}
		n := *e
		n.gen++
		if g.derive(&n, false, k, pub) != nil {
			l.c.Bad.Add(1)
			return nil
		}
		g.next, g.nextAsk, g.nextPub = &n, slices.Clone(pub), k.PublicKey().Bytes()
	}
	return l.control(e.tx, tRekeyed, rekeyBody(e.gen+1, g.nextPub), padFor(0, greHelloPad), e.txAAD, now)
}

// onRekeyed: the initiator sends with the new keys now, a ping first, so the
// other side does too.
func (l *link) onRekeyed(body []byte, e *epoch, now time.Time) []byte {
	g := l.g
	if g == nil || !l.p.Initiate || len(body) != 4+pubLen || binary.BigEndian.Uint32(body) != e.gen+1 {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.ask == nil {
		return nil
	}
	n := *e
	n.gen++
	if g.derive(&n, true, g.ask, body[4:]) != nil {
		l.c.Bad.Add(1)
		return nil
	}
	g.ask = nil
	g.prev, g.prevTill = e.rx, time.Time{}
	l.cur.Store(&n)
	l.c.Rekeys.Add(1)
	g.plan(l, now)
	return l.pingSized(false, padFor(0, greHelloPad), now)
}
