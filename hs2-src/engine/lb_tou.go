package engine

import (
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"os"
	"slices"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/touaddr"
)

// The carrier of an lb path: plain TCP, or the same TCP inside an encrypted
// UDP carrier (package tou, a process of its own). cmd/hs2/lb_tou.go decides;
// here is what the engine needs for it: the block the two sides exchange, the
// links' mark, and the path probe.
//
// Block: at the very end of either side's lb advert (version 4), after the
// report, front and serving blocks:
//
//	[touBlockMagic][1][len u16 BE][JSON TouBlock]
//
// A side with nothing to say sends none and the bytes are as before. An older
// peer stops reading before it.

const (
	lbAdvertVerTou = 4
	touBlockMagic  = 0xF7
	touBlockVer    = 1
	touBlockMax    = 32 << 10 // 32 pairs need about 9 KB
	touBlockZip    = 2        // version: the JSON deflated, for a peer that said MaxPairs and only when longer
	touBlockRaw    = 1 << 20  // ... its most before that
)

var touBlockLost atomic.Uint64

// TouBlock is one side's part. Iran says what it wants, Kharej (which dials
// every link of a reverse tunnel, so it decides) what is.
type TouBlock struct {
	// either: as many carriers of a kind it takes, and it knows spare ones
	// (cmd/hs2/lb_swap.go); 0: an older hs2, 32 and none
	MaxPairs int       `json:"max_pairs,omitempty"`
	Spare    []TouPair `json:"spare,omitempty"` // Kharej
	// UDPPorts (Kharej): all its UDP ports, the first one included (tou/ports.go).
	// Ports (Iran): it can use them; PortUse: path -> what it found of them.
	UDPPorts []int                       `json:"udp_ports,omitempty"`
	Ports    bool                        `json:"ports,omitempty"`
	PortUse  map[string][]tou.PortStatus `json:"port_use,omitempty"`

	// Gone (Kharej): paths ("iranIP>exitIP") a reload removed whose links still
	// run: Iran gives them no new connection, and they end with their users
	Gone []string `json:"gone,omitempty"`

	// Fall: this side knows lb_dirfall.go. Kharej: "domain:port" of its direct
	// listener; Iran: "1"
	Fall string `json:"fall,omitempty"`
	// FallSplit (Kharej): it may ask for split in an emergency (lb_l105_fallsplit.go)
	FallSplit bool `json:"fall_split,omitempty"`

	// Direct (Kharej): its listener for the links Iran dials (cmd/hs2/lb_directfront.go).
	Direct *DirectSay `json:"direct,omitempty"`

	// Iran
	Want map[string]string `json:"want,omitempty"` // its address -> udp | auto | gre
	Auto *tou.AutoConf     `json:"auto,omitempty"`
	// Auto3: it can have two carriers on a path (TouPair.Alt)
	Auto3 bool               `json:"auto3,omitempty"`
	GRE6  bool               `json:"gre6,omitempty"` // ... on an IPv6 path too
	Loss  map[string]float64 `json:"loss,omitempty"` // path -> UDP loss of what Iran sends, %
	// Up: what Iran's plain links sent and resent (lb_dirauto.go), "iranIP>exitIP"
	// -> reverse links' segments, resent, direct links' segments, resent since
	// UpID, the start of its process (0: a side that does not count).
	Up   map[string][4]uint64 `json:"up,omitempty"`
	UpID int64                `json:"up_id,omitempty"`
	// Sent: path -> packets Iran's carrier sent and lost since its start
	Sent map[string][2]uint64 `json:"sent,omitempty"`
	// Raw: path -> what Iran misses of Kharej's packets there before repair, %
	Raw map[string]float64 `json:"raw,omitempty"`
	// Split: this side knows GRE whose two directions take different ways
	// (tou/split.go), and allows it. UpVia: path -> the way Iran's packets go.
	// UpTo: Kharej's addresses that take them, one IPv4 and one IPv6.
	Split bool              `json:"split,omitempty"`
	UpVia map[string]string `json:"up_via,omitempty"`
	UpTo  []string          `json:"up_to,omitempty"`
	// Kharej
	Dirs   map[string]string `json:"dirs,omitempty"`   // "iranIP>exitIP" -> dir=auto: the numbers and why
	Listen bool              `json:"listen,omitempty"` // it has a UDP port open
	Pairs  []TouPair         `json:"pairs,omitempty"`
	// TCPBad: paths whose plain TCP loses much of what Iran sends, or is shut
	TCPBad map[string]bool `json:"tcp_bad,omitempty"`
}

// DirectSay is what Iran needs to dial Kharej's direct listener: its port, its
// front (the public parts) and, with the reality front, its addresses.
type DirectSay struct {
	Port  int                      `json:"port"`
	Front *tlscarrier.FrontProfile `json:"front"`
	IPs   []string                 `json:"ips,omitempty"`
}

// ConnSegs: data segments c sent so far, and how many of them again.
func ConnSegs(c *net.TCPConn) (segs, resent uint64) {
	if c != nil {
		if st, ok := tcpStats(c); ok {
			return uint64(st.segsOut), st.retrans
		}
	}
	return
}

// LBUpRelay takes an up relay's connection from Kharej (cmd/hs2/lb_split.go)
// and returns when it ends.
var LBUpRelay atomic.Pointer[func(*tlscarrier.Carrier)]

// TouPair is one path's carrier.
type TouPair struct {
	// Spare "new", "old": not the path's carrier but the one on the outer address
	// to come, or on the former one
	Spare string `json:"spare,omitempty"`

	K   string `json:"k"`   // Kharej address of the path
	I   string `json:"i"`   // Iran address of the path
	UDP string `json:"udp"` // Kharej's outer ip:port
	// Proto "gre": IP protocol 47 between UDP's address and I, the port unused
	Proto string `json:"proto,omitempty"`
	// Alt: the GRE carrier beside the UDP one of an "auto" path
	Alt  bool   `json:"alt,omitempty"`
	KIn  string `json:"k_in"`          // inner addresses
	IIn  string `json:"i_in"`          //
	MTU  int    `json:"mtu,omitempty"` // outer
	On   bool   `json:"on,omitempty"`  // new links go through it now
	Why  string `json:"why,omitempty"` // of the last change
	At   int64  `json:"at,omitempty"`  // its time, unix s
	Loss string `json:"loss,omitempty"`
	// Kharej's carrier refuses Iran's hellos: Iran's clock is this many seconds behind
	Clock int64 `json:"clock,omitempty"`
	// Shut: the carrier does not get through since (unix s), Flaps: how often it
	// opened for a short time only, TCPShut: plain TCP lets nothing through since
	Shut    int64 `json:"shut,omitempty"`
	Flaps   int   `json:"flaps,omitempty"`
	TCPShut int64 `json:"tcp_shut,omitempty"`
}

// SetTou connects the carrier block (before the tunnel starts): mine builds
// this side's block, peer gets the other side's after each exchange (nil: it
// sent none).
func (a *LBAdvert) SetTou(mine func() *TouBlock, peer func(*TouBlock)) {
	a.mu.Lock()
	a.tou, a.onTou = mine, peer
	a.mu.Unlock()
}

// Kick asks for an exchange now (the edge's side only).
func (a *LBAdvert) Kick() {
	select {
	case a.kick <- struct{}{}:
	default:
	}
}

func (a *LBAdvert) touOut() []byte {
	a.mu.Lock()
	f := a.tou
	a.mu.Unlock()
	if f == nil {
		return nil
	}
	t := f()
	if t == nil {
		return nil
	}
	js, err := json.Marshal(t)
	if err == nil && len(js) > touBlockMax && a.touZip.Load() {
		if z := deflate(js); len(js) <= touBlockRaw && len(z) <= touBlockMax {
			b := []byte{touBlockMagic, touBlockZip, 0, 0}
			binary.BigEndian.PutUint16(b[2:], uint16(len(z)))
			return append(b, z...)
		}
	}
	if err == nil && len(js) > touBlockMax { // first without what is only shown
		c := *t
		c.Loss, c.Dirs, c.Pairs = nil, nil, slices.Clone(t.Pairs)
		for i := range c.Pairs {
			c.Pairs[i].Why, c.Pairs[i].Loss = "", ""
		}
		js, err = json.Marshal(&c)
	}
	if err != nil || len(js) > touBlockMax {
		if touBlockLost.Add(1) == 1 {
			log.Printf("lb via: the block about the UDP carriers is not sent to the other server: %d bytes, at most %d (%v)", len(js), touBlockMax, err)
		}
		return nil
	}
	b := []byte{touBlockMagic, touBlockVer, 0, 0}
	binary.BigEndian.PutUint16(b[2:], uint16(len(js)))
	return append(b, js...)
}

func (a *LBAdvert) gotTou(br *bufio.Reader, ver byte) {
	a.mu.Lock()
	f := a.onTou
	a.mu.Unlock()
	if f == nil {
		return
	}
	if ver < lbAdvertVerTou {
		a.touZip.Store(false)
		f(nil)
		return
	}
	if t, err := readTouBlock(br); err == nil {
		a.touZip.Store(t.MaxPairs > 0)
		f(t)
	}
}

var errTouBlock = errors.New("lb advert: malformed carrier block")

func readTouBlock(r io.Reader) (*TouBlock, error) {
	var h [4]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return nil, err
	}
	n := int(binary.BigEndian.Uint16(h[2:]))
	if h[0] != touBlockMagic || h[1] < 1 || n > touBlockMax {
		return nil, errTouBlock
	}
	b := make([]byte, n)
	if _, err := io.ReadFull(r, b); err != nil {
		return nil, err
	}
	if h[1] == touBlockZip {
		var err error
		if b, err = io.ReadAll(io.LimitReader(flate.NewReader(bytes.NewReader(b)), touBlockRaw+1)); err != nil || len(b) > touBlockRaw {
			return nil, errTouBlock
		}
	}
	var t TouBlock
	if json.Unmarshal(b, &t) != nil {
		return nil, errTouBlock
	}
	return &t, nil
}

func deflate(b []byte) []byte {
	var z bytes.Buffer
	w, _ := flate.NewWriter(&z, flate.BestSpeed)
	w.Write(b)
	w.Close()
	return z.Bytes()
}

// readReplyTail is readFrontTail that leaves a carrier block unread: with
// version 4 the report and the front block may both be absent before it.
func readReplyTail(br *bufio.Reader, l []LBAdvertIP, ver byte) (rep LBReport, got bool) {
	if ver < lbAdvertVerTou {
		return readFrontTail(br, l)
	}
	next := func(magic byte) bool {
		b, err := br.Peek(1)
		return err == nil && b[0] == magic
	}
	if next(lbReportMagic) {
		rep, got = readReport(br)
	}
	if next(frontExtMagic) {
		if m, err := readFrontExt(br); err == nil {
			attachFronts(l, m)
		}
	}
	return rep, got
}

// ---- links ---------------------------------------------------------------------

func insideTou(c net.Conn) bool { return touaddr.Inside(c) }

var (
	// LBUDPWant (Iran, set once before the tunnel starts): should links of a
	// path ("local>remote") run over UDP; known false: leave them.
	LBUDPWant func(path string) (udp, known bool)
	// LBViaOf: the configured carrier of a status row's path.
	LBViaOf func(local, remote string) string
)

// LBUDPDead (Iran, set once before the tunnel starts): the path's carrier is
// down now. Its links hear nothing, but the ordinary rule takes 12 s to see
// that; they take no new connections at once, and again when it is back.
var LBUDPDead func(path string) bool

// LBCarrierDead and LBCarrierLeft (Iran, set as LBUDPDead) tell a path's two
// carriers apart (via=auto with GRE): is the one of a link (gre: GRE, else
// UDP) down now; do the path's new links go over the other one.
var LBCarrierDead, LBCarrierLeft func(path string, gre bool) bool

// LBSpare (either side, set as LBUDPDead): the link with this side's inner
// address in runs in a carrier on a former outer address (cmd/hs2/lb_swap.go):
// is that one down; do the path's new links go over its successor.
var LBSpare func(in string) (dead, left, ok bool)

func spareOf(m *linkMeter) (dead, left, ok bool) {
	if LBSpare == nil || m == nil || !m.udp {
		return
	}
	return LBSpare(m.in)
}

// outOfCarrier (Iran): the path's new links go over another carrier than m's.
func outOfCarrier(m *linkMeter) bool {
	if _, left, ok := spareOf(m); ok {
		return left
	}
	return LBCarrierLeft != nil && LBCarrierLeft(m.path, m.gre)
}

func deadCarrier(m *linkMeter) bool {
	if LBUDPDead != nil {
		if dead, _, ok := spareOf(m); ok {
			return dead
		}
	}
	if LBCarrierDead != nil && LBUDPDead != nil && m != nil && m.udp {
		return LBCarrierDead(m.path, m.gre)
	}
	return LBUDPDead != nil && m != nil && m.udp && LBUDPDead(m.path)
}

// SpareLinks asks the pool for up to n links beyond its target (0: no pool,
// at its cap, or enough pending). It returns how many were started.
func (b *LB) SpareLinks(n int) int {
	b.mu.Lock()
	f := b.spare
	b.mu.Unlock()
	if f == nil {
		return 0
	}
	return f(n)
}

// LBPathGone (Iran, set as LBUDPDead): the path is in TouBlock.Gone.
var LBPathGone func(path string) bool

func pathGone(m *linkMeter) bool { return m != nil && LBPathGone != nil && LBPathGone(m.path) }

// LBCarrierSaid (Iran): what Kharej's last word puts the path's new links on,
// also while this side does not know whether that carrier works.
var LBCarrierSaid func(path string) (udp bool)

// warmLossOn: HS2_L100_WARMLOSS=0 (either side): as before, see asideLink.
var warmLossOn = os.Getenv("HS2_L100_WARMLOSS") != "0"

// asideLink (Iran): a plain link of a path whose links run in a carrier (one of
// the few kept warm, or one that still ends). What it loses is plain TCP's loss
// and says nothing of the path. wrongCarrier alone did not hold that: while the
// carrier's status is missing or "large packets do not pass" it knows nothing,
// the plain links counted, and all they had resent since they were last
// counted, minutes perhaps, came as one reading.
func asideLink(m *linkMeter) bool {
	return warmLossOn && !m.udp && LBCarrierSaid != nil && LBCarrierSaid(m.path)
}

func wrongCarrier(m *linkMeter) bool {
	if pathGone(m) || m.dirLeft.Load() {
		return true
	}
	if LBUDPWant == nil {
		return false
	}
	udp, known := LBUDPWant(m.path)
	return known && (udp != m.udp || udp && outOfCarrier(m))
}

// SetCarrier tells the balancer what carries a path's new links. On a change
// everything it measured there was about the other carrier: the path starts
// afresh, and links still on the other one do not count for it any more.
func (b *LB) SetCarrier(name string, udp bool, gre ...bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	g := udp && len(gre) > 0 && gre[0]
	if b.carrier[name] == udp && b.carrierGRE[name] == g {
		return
	}
	if b.carrier == nil {
		b.carrier = map[string]bool{}
	}
	b.carrier[name] = udp
	delete(b.turnedDir, name)
	if g != b.carrierGRE[name] {
		if b.carrierGRE == nil {
			b.carrierGRE = map[string]bool{}
		}
		b.carrierGRE[name] = g
	}
	b.afreshLocked(name)
}

// afreshLocked forgets what was measured on a path.
func (b *LB) afreshLocked(name string) {
	delete(b.acc2, name)
	delete(b.judgeCool, name)
	b.turnedLocked(name, b.now())
	if b.judge != nil {
		delete(b.judge.p, name)
	}
	if i := b.indexLocked(name); i >= 0 {
		b.until[i], b.fails[i], b.mult[i], b.qual[i] = time.Time{}, 0, 1, lbQual{}
		b.dials[i], b.dfails[i], b.cfails[i] = 0, 0, 0
		if i < len(b.backoff) {
			b.backoff[i] = time.Time{}
		}
	}
}

// onCarrierLocked: a link runs over what carries its path's new links.
func (b *LB) onCarrierLocked(name string, m *linkMeter) bool {
	if d, ok := b.turnedDir[name]; ok && !m.udp && linkWay(m) != d {
		return false // lb_dirfall.go: a link of the direction that was left
	}
	return m.udp == b.carrier[name] && (!m.udp || m.gre == b.carrierGRE[name])
}

// TurnGone closes one idle link of a path a reload removed.
func (b *LB) TurnGone() string {
	return b.turnIdle(func(p LBPath) (bool, bool) { return true, p.Gone }, func(*linkMeter) (bool, bool) { return false, true })
}

// TurnCarrier closes one idle link that runs over the other carrier than its
// path uses now (see TurnLinks). warm: the path keeps its plain links.
// left (may be nil): a link in a carrier runs in the path's other one.
func (b *LB) TurnCarrier(udp func(p LBPath) bool, warm func(path string) bool, left func(path string, gre bool) bool) string {
	return b.turnIdle(func(p LBPath) (bool, bool) { return udp(p), true }, func(m *linkMeter) (bool, bool) {
		if _, l, ok := spareOf(m); ok && l {
			return false, true
		}
		return m.udp && (left == nil || !left(m.path, m.gre)), m.udp || !warm(m.path)
	})
}

// LinkCount is one live link's TCP counters.
type LinkCount struct {
	Link         any
	Path         string
	UDP          bool
	GRE          bool   // of UDP: inside GRE
	In           string // ... this side's inner address
	Segs, Resent uint64

	Key      string // "exitIP>iranIP" of its socket
	Direct   bool   // Iran dialed it
	Down, Up uint64 // payload bytes sent and received
	Users    int    // open user streams on it
}

// LinkCounts reads the dialing side's live links.
func (b *LB) LinkCounts() []LinkCount {
	type one struct {
		LinkCount
		f func() (tcpStat, bool)
	}
	b.mu.Lock()
	var ls []one
	for k, h := range b.hooks {
		if i, ok := b.held[k]; ok && h.mtr != nil && h.stats != nil {
			ls = append(ls, one{LinkCount{Link: k, Path: b.paths[i].Name(), UDP: h.mtr.udp, GRE: h.mtr.gre, In: h.mtr.in, Key: h.mtr.path, Direct: h.mtr.direct, Down: h.mtr.wrBytes.Load(), Up: h.mtr.rdBytes.Load(), Users: int(h.mtr.users.Load())}, h.stats})
		}
	}
	b.mu.Unlock()
	out := make([]LinkCount, 0, len(ls))
	for _, l := range ls {
		if !l.UDP {
			st, ok := l.f()
			if !ok {
				continue
			}
			l.Segs, l.Resent = uint64(st.segsOut), st.retrans
		}
		out = append(out, l.LinkCount)
	}
	return out
}

// ---- the path probe ---------------------------------------------------------------

// A probe (tlscarrier/probe.go) carries probeBytes each way over the path's
// plain TCP, so its loss is known also while the links run over UDP or stand
// idle. Each side counts what it resent.
const (
	probeBytes = 128 << 10
	probeTO    = 12 * time.Second
	probeDead  = 40 // segments a failed dial counts as, all lost
)

// PathProbe is one probe's outcome: segments sent and resent by each side.
type PathProbe struct {
	Down, DownRe, Up, UpRe uint64
	Half                   bool // it failed, but all this side sent was acknowledged
}

// probeSegs: data segments only; segs_out also counts the bare ACKs of what
// came in, about as many here, and would halve the loss.
func probeSegs(st tcpStat) (segs, resent uint64) {
	return uint64(probeBytes/max(int(st.sndMss), 500)) + st.retrans, st.retrans
}

func servePathProbe(car *tlscarrier.Carrier) {
	defer car.Close()
	c := car.RawConn()
	c.SetDeadline(time.Now().Add(probeTO))
	if _, err := io.CopyN(io.Discard, c, probeBytes); err != nil {
		return
	}
	if _, err := c.Write(make([]byte, probeBytes)); err != nil {
		return
	}
	var one [1]byte
	if _, err := io.ReadFull(c, one[:]); err != nil { // all of it arrived: the counts are final
		return
	}
	var b [8]byte
	if tc := car.TCPConn(); tc != nil {
		if st, ok := tcpStats(tc); ok {
			n, re := probeSegs(st)
			binary.BigEndian.PutUint32(b[:], uint32(n))
			binary.BigEndian.PutUint32(b[4:], uint32(re))
		}
	}
	c.Write(b[:])
}

// ProbePath runs one probe from the Kharej side. A path that does not answer
// counts as lost both ways.
func ProbePath(ctx context.Context, dial func() (*tlscarrier.Carrier, error)) (p PathProbe, err error) {
	car, err := dial()
	if err != nil {
		return PathProbe{Down: probeDead, DownRe: probeDead, Up: probeDead, UpRe: probeDead}, err
	}
	return probeOn(ctx, car)
}

func probeOn(ctx context.Context, car *tlscarrier.Carrier) (p PathProbe, err error) {
	defer car.Close()
	c := car.RawConn()
	stop := context.AfterFunc(ctx, func() { c.SetDeadline(time.Now()) })
	defer stop()
	c.SetDeadline(time.Now().Add(probeTO))
	var b [8]byte
	step := func(f func() error) {
		if err == nil {
			err = f()
		}
	}
	step(func() error { _, e := c.Write(make([]byte, probeBytes)); return e })
	step(func() error { _, e := io.CopyN(io.Discard, c, probeBytes); return e })
	step(func() error { _, e := c.Write([]byte{1}); return e })
	step(func() error { _, e := io.ReadFull(c, b[:]); return e })
	if tc := car.TCPConn(); tc != nil {
		if st, ok := tcpStats(tc); ok {
			p.Down, p.DownRe = probeSegs(st)
			p.Half = err != nil && st.unacked == 0 && st.notsent == 0 && st.bytesAcked >= probeBytes
		}
	}
	if err != nil { // too slow or cut off: what was sent, and a dead stretch
		if tc := car.TCPConn(); tc != nil {
			tc.Close() // TLS would wait 5 s for room for its goodbye
		}
		p.Down, p.DownRe = p.Down+probeDead, p.DownRe+probeDead
		return p, err
	}
	p.Up, p.UpRe = uint64(binary.BigEndian.Uint32(b[:])), uint64(binary.BigEndian.Uint32(b[4:]))
	return p, nil
}

// PathLinks counts a path's live links on the dialing side by carrier.
func (b *LB) PathLinks(name string) (udp, plain int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for k, h := range b.hooks {
		if i, ok := b.held[k]; ok && h.mtr != nil && b.paths[i].Name() == name {
			if h.mtr.udp {
				udp++
			} else {
				plain++
			}
		}
	}
	return
}
