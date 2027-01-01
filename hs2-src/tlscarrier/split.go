package tlscarrier

import (
	"context"
	"crypto/rand"
	"errors"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// A split link is one link over two TCP connections between the same two
// servers, one opened by each side. Some networks drop what the side that
// OPENED a connection sends after its first few data packets (pure ACKs pass)
// and let everything the side that ACCEPTED it sends through. So each side
// sends only on the connection the other one opened; on its own it sends the
// handshake (ClientHello, Finished, the key proof: 4 packets, 5 with the hello
// of a parked one) and nothing after that, keepalives included.
//
//	Iran opens B to Kharej's direct listener and parks it   (engine/lb_direct.go)
//	Kharej wants a link: it picks a random id, sends it on B and opens A to Iran
//	A proves SplitKey, a key derived from the shared one, with the id as the
//	  nonce of its auth record: no packet and no message of its own
//	Iran joins A and B by the id; Kharej writes on B, Iran on A
//
// Both connections went through the ordinary auth: each side has proven the
// shared key on each, bound to that TLS session (auth.go). The id travels only
// inside TLS; a repeated auth record fails on the exporter binding and the
// nonce memory as any other does, and an id joins one pair at most.

const (
	// SplitIDLen is the length of a pair's id.
	SplitIDLen    = authNonceLen
	splitMaxHalfs = 256
	// SplitWait is how long Iran keeps one half waiting for the other.
	SplitWait = 10 * time.Second
	// splitLinger: when the peer closed the half we write on, the link lives on
	// for this long: what the peer sent before is read from the other half, and
	// the connections on the link leave it (PeerHalfDead).
	splitLinger = 3 * time.Second
)

// AcceptSplit is set by the Iran side once an address of it is on split. Until
// then a connection proving SplitKey is a stranger and gets the cover site.
var AcceptSplit atomic.Bool

// SplitKey is the key Kharej's half of a split link proves.
func SplitKey(shared []byte) []byte { return mac(shared, []byte("hs2-split-half-v1")) }

// NewSplitID makes a pair's id.
func NewSplitID() []byte {
	b := make([]byte, SplitIDLen)
	rand.Read(b)
	return b
}

// SplitID is the pair this connection is a half of (nil: an ordinary one).
func (c *Carrier) SplitID() []byte { return c.half }

// splitAuth is makeClientAuth for a dial whose own packets are few: the id as
// the nonce (nil: a random one), and a pad that keeps the record in one packet
// whatever HS2_AUTH_PAD says.
func splitAuth(key, ekm, id []byte) (rec, nonce []byte) {
	nonce = id
	if nonce == nil {
		nonce = NewSplitID()
	}
	head := append(append([]byte{}, nonce...), clientTag(key, nonce, ekm, minuteBucket())...)
	return paddedN(head, randRange(clientPadMin, clientPadMax)), nonce
}

func (p DialPath) clientAuth(ekm []byte) (rec, nonce []byte) {
	if p.Tight {
		return splitAuth(p.Key, ekm, p.Nonce)
	}
	return makeClientAuth(p.Key, ekm)
}

// ---- Iran: the two halves find each other ------------------------------------

type splitHalves struct {
	mu sync.Mutex
	m  map[string]chan *Carrier
}

var halves = splitHalves{m: map[string]chan *Carrier{}}

func (h *splitHalves) get(id string) chan *Carrier {
	h.mu.Lock()
	defer h.mu.Unlock()
	ch := h.m[id]
	if ch == nil {
		if len(h.m) >= splitMaxHalfs {
			return nil
		}
		ch = make(chan *Carrier, 1)
		h.m[id] = ch
	}
	return ch
}

// drop forgets the id, and closes a half nobody took.
func (h *splitHalves) drop(id string, ch chan *Carrier) {
	h.mu.Lock()
	if h.m[id] == ch {
		delete(h.m, id)
	}
	h.mu.Unlock()
	select {
	case c := <-ch:
		c.Close()
	default:
	}
}

// OfferSplit hands an accepted half to whoever waits for its id, or keeps it
// until someone does (the id on the other connection may arrive later).
func OfferSplit(c *Carrier) { halves.offer(c, SplitWait) }

func (h *splitHalves) offer(c *Carrier, wait time.Duration) {
	id := string(c.half)
	ch := h.get(id)
	if ch == nil {
		c.Close()
		return
	}
	select {
	case ch <- c:
		time.AfterFunc(wait, func() { h.drop(id, ch) })
	default:
		c.Close() // a second one with the same id
	}
}

// ErrNoHalf: the other connection of a split link did not come.
var ErrNoHalf = errors.New("split link: the Kharej server's own connection did not arrive")

// AwaitSplit returns the half with this id.
func AwaitSplit(ctx context.Context, id []byte, wait time.Duration) (*Carrier, error) {
	return halves.await(ctx, string(id), wait)
}

func (h *splitHalves) await(ctx context.Context, id string, wait time.Duration) (*Carrier, error) {
	ch := h.get(id)
	if ch == nil {
		return nil, errors.New("split link: too many unpaired connections")
	}
	t := time.NewTimer(wait)
	defer t.Stop()
	defer h.drop(id, ch)
	select {
	case c := <-ch:
		return c, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-t.C:
		return nil, ErrNoHalf
	}
}

// ---- the pair as one connection ------------------------------------------------

// splitConn reads from the connection this side opened and writes to the one
// the peer opened.
type splitConn struct {
	rd, wr     net.Conn
	rtcp, wtcp *net.TCPConn
	once       sync.Once
	err        error
	done       chan struct{} // closed by Close
	halfDead   chan struct{} // closed when the peer ended the half we write on
	told       atomic.Bool
}

// Split is the pair under a split link.
type Split struct{ s *splitConn }

// SplitOf is c's pair; ok false: an ordinary connection.
func SplitOf(c net.Conn) (Split, bool) {
	s, ok := c.(*splitConn)
	return Split{s}, ok
}

// SendSock is the socket this side sends on.
func (p Split) SendSock() *net.TCPConn { return p.s.wtcp }

// Done is closed once the pair is closed here.
func (p Split) Done() <-chan struct{} { return p.s.done }

// TellHalfDead tells the peer that nothing we send arrives any more: a FIN on
// the other half, the one we opened and never send data on. The peer reads EOF
// where it only writes. What it sends there still arrives.
func (p Split) TellHalfDead() {
	if p.s.rtcp != nil && p.s.told.CompareAndSwap(false, true) {
		p.s.rtcp.CloseWrite()
	}
}

// PeerHalfDead is closed when the peer said that (or closed the link): expect
// nothing more from it here. The pair is closed splitLinger later.
func (p Split) PeerHalfDead() <-chan struct{} { return p.s.halfDead }

// readHalf: the receiving socket of a split link by its sending one.
var (
	readHalf  sync.Map // *net.TCPConn -> *net.TCPConn
	readHalfN atomic.Int32
)

// ReadHalf is the socket a split link receives on, given the one it sends on
// (Carrier.TCPConn); nil for an ordinary link.
func ReadHalf(tc *net.TCPConn) *net.TCPConn {
	if readHalfN.Load() == 0 {
		return nil
	}
	r, _ := readHalf.Load(tc)
	t, _ := r.(*net.TCPConn)
	return t
}

// IsSplit reports whether c is a split link's pair.
func IsSplit(c net.Conn) bool { _, ok := c.(*splitConn); return ok }

// JoinSplit makes one carrier of two: opened is the connection this side
// dialed, accepted the one the peer did. It owns both from here on.
func JoinSplit(opened, accepted *Carrier) *Carrier {
	s := &splitConn{rd: opened.conn, wr: accepted.conn, rtcp: opened.TCPConn(), wtcp: accepted.TCPConn(),
		done: make(chan struct{}), halfDead: make(chan struct{})}
	if s.wtcp != nil && s.rtcp != nil {
		readHalf.Store(s.wtcp, s.rtcp)
		readHalfN.Add(1)
	}
	go s.watch()
	return &Carrier{conn: s}
}

// DropHalf closes a connection this side opened without a word (a close_notify
// would be one more data packet).
func DropHalf(c *Carrier) { dropRaw(c.conn, c.TCPConn()) }

func dropRaw(c net.Conn, tc *net.TCPConn) {
	if tc != nil {
		tc.Close()
		return
	}
	c.Close()
}

// watch notices the end of the connection we only write on: nothing ever
// arrives there. The link dies with either half.
func (s *splitConn) watch() {
	var b [1]byte
	s.wr.Read(b[:])
	close(s.halfDead)
	t := time.NewTimer(splitLinger)
	defer t.Stop()
	select {
	case <-t.C:
	case <-s.done:
	}
	s.Close()
}

func (s *splitConn) Read(p []byte) (int, error)  { return s.rd.Read(p) }
func (s *splitConn) Write(p []byte) (int, error) { return s.wr.Write(p) }

func (s *splitConn) Close() error {
	s.once.Do(func() {
		if s.wtcp != nil && s.rtcp != nil {
			readHalf.Delete(s.wtcp)
			readHalfN.Add(-1)
		}
		close(s.done)
		dropRaw(s.rd, s.rtcp)
		s.err = s.wr.Close()
	})
	return s.err
}

func (s *splitConn) LocalAddr() net.Addr                { return s.wr.LocalAddr() }
func (s *splitConn) RemoteAddr() net.Addr               { return s.wr.RemoteAddr() }
func (s *splitConn) SetReadDeadline(t time.Time) error  { return s.rd.SetReadDeadline(t) }
func (s *splitConn) SetWriteDeadline(t time.Time) error { return s.wr.SetWriteDeadline(t) }
func (s *splitConn) SetDeadline(t time.Time) error {
	return errors.Join(s.rd.SetReadDeadline(t), s.wr.SetWriteDeadline(t))
}

// NetConn leads to the socket we send on: loss, congestion window, backlog and
// RTT of a link are read there (ReadHalf has the other one).
func (s *splitConn) NetConn() net.Conn { return s.wr }

// splitBatcher corks the writing half and buffers the reading one.
type splitBatcher struct {
	Batcher         // of wr
	rd      Batcher // of rd
}

func (b splitBatcher) BufferReads() {
	if b.rd != nil {
		b.rd.BufferReads()
	}
}

func (s *splitConn) batcher() Batcher {
	w := BatcherOf(s.wr)
	if w == nil {
		return nil
	}
	return splitBatcher{w, BatcherOf(s.rd)}
}
