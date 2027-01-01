package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l689: the direction of an lb path. In a reverse tunnel the exit (Kharej)
// dials every link. An Iran address may instead be "direct" (the edge dials
// the exit's domain) or "auto". Everything above the TLS session is the same
// either way: the exit still decides how many links a path carries. Only the
// way it gets a carrier changes:
//
//   - the edge keeps a few authenticated connections parked at the exit's
//     direct listener (DirectKeeper). After the tunnel auth it says who it is
//     (a hello, inside TLS) and waits;
//   - when the exit wants a link on that path it takes a parked connection
//     (DirectHub.Take), writes one start byte and uses it like a dialed one;
//     the edge reads the byte, serves the link as if it had been accepted and
//     parks a new connection in its place.
//
// The hello carries the wish (direct or auto), so nothing is added to the lb
// advert and a peer without this code never sees it: it has no listener.
//
// A path is never lost to this: with no parked connection for directGrace the
// exit dials the path in reverse as before.

const (
	DirReverse = "reverse"
	DirDirect  = "direct"
	DirAuto    = "auto"
)

// NormDir is a configured direction in canonical form ("" = reverse).
func NormDir(s string) (string, error) {
	switch s {
	case "", DirReverse:
		return DirReverse, nil
	case DirDirect, DirAuto, DirSplit:
		return s, nil
	}
	return "", fmt.Errorf(`"dir" %q: must be "reverse", "direct", "auto" or "split"`, s)
}

const (
	directMagic   = "HS2D"
	directVer     = 1
	directStart   = 'G'
	directPark    = 2                // parked connections per path
	directHelloTO = 10 * time.Second // the exit waits this long for the hello
	directMaxHub  = 64               // parked connections the exit holds in all
)

// vars for the tests
var (
	directFresh   = 45 * time.Second // the exit takes no older one ...
	directLife    = 30 * time.Second // ... and the edge replaces it before that
	directGrace   = 30 * time.Second // no parked one for this long: reverse again
	directHold    = 5 * time.Minute  // auto: the least time between two switches
	directSettle  = 10 * time.Second // auto leaves direct when nothing new parked for this long
	directBackMin = 300 * time.Millisecond
	directBackMax = 30 * time.Second
)

// ---- which links are direct (status) ---------------------------------------

var directPorts sync.Map // exit's direct listen ports seen by this process

// NoteDirectPort: port is an exit's direct listener. Its number tells a direct
// link from a reverse one on either side: the kernel never gives a listening
// port to an outgoing connection.
func NoteDirectPort(port int) { directPorts.Store(port, true) }

func isDirectConn(c net.Conn, edge bool) bool {
	if c == nil {
		return false
	}
	a := c.LocalAddr()
	if edge {
		a = c.RemoteAddr()
	}
	t, ok := a.(*net.TCPAddr)
	if !ok {
		return false
	}
	_, ok = directPorts.Load(t.Port)
	return ok
}

// ---- exit side --------------------------------------------------------------

type parkedConn struct {
	car   *tlscarrier.Carrier
	at    time.Time
	probe bool // it takes directProbe
	ask   bool // ... and splitAsk
}

type directPath struct {
	q      []parkedConn
	want   string // the edge's latest wish
	last   time.Time
	direct bool // auto: the direction in use
	since  time.Time
	a      *dirAuto // auto: its numbers (lb_dirauto.go)
	udp    bool     // its links run inside a UDP carrier (SetUDP)

	// lb_l105_fallsplit.go
	askable bool   // its last parked connection takes splitAsk
	fell    bool   // want is split for an emergency only
	was     string // ... and what it was before

	pairs, noPair int // split: links made, and not
	pairErr       string
}

// DirectHub is the exit's store of parked connections.
type DirectHub struct {
	mu     sync.Mutex
	m      map[string]*directPath // "exitIP>iranIP"
	n      int
	wake   chan struct{} // closed and replaced at each arrival
	closed bool
	logf   func(string, ...any)
	now    func() time.Time

	last map[any]LinkCount // lb_dirauto.go
	up   map[string][4]uint64
	upID int64
	upAt time.Time
	kept map[string]bool // auto paths' directions of the process before (Restore)
	fall map[string]bool // paths in an emergency, true: direct (lb_dirfall.go)

	wish   map[string]string // of the process before (lb_hand103.go)
	wishAt time.Time

	ended map[string]time.Time // lb_l105_fallsplit.go: EndSplit
}

func NewDirectHub(logf func(string, ...any)) *DirectHub {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &DirectHub{m: map[string]*directPath{}, wake: make(chan struct{}), logf: logf, now: time.Now}
}

// Serve accepts on ln until ctx ends or a handover drains this process.
func (h *DirectHub) Serve(ctx context.Context, ln net.Listener, srv tlscarrier.Acceptor) {
	go func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for i := 0; ; i++ {
			select {
			case <-ctx.Done():
			case <-t.C:
				if !ZDUDraining() {
					if zduLinksMoved() { // lb_hand103.go
						h.Release()
					}
					if i%5 == 0 {
						h.sweep()
					}
					continue
				}
			}
			ln.Close()
			h.Close()
			return
		}
	}()
	var bo acceptBackoff
	for {
		c, err := ln.Accept()
		if err != nil {
			if errors.Is(err, net.ErrClosed) || !bo.wait(ctx, err, h.logf, "direct link listener") {
				return
			}
			continue
		}
		bo.ok()
		go guardAccept(ctx, srv, c, h.logf, h.park)
	}
}

// park reads the hello of an authenticated connection and stores it.
func (h *DirectHub) park(car *tlscarrier.Carrier) {
	c := car.RawConn()
	c.SetReadDeadline(time.Now().Add(directHelloTO))
	var b [6]byte
	_, err := io.ReadFull(c, b[:])
	c.SetReadDeadline(time.Time{})
	split := b[4] == splitHelloVer && (b[5] == splitWish || b[5] == splitWishFall) // lb_split.go
	fell := split && b[5] == splitWishFall                                         // lb_l105_fallsplit.go
	ask := !split && b[5]&helloSplit != 0
	if !split {
		b[5] &^= helloSplit
	}
	if fell {
		lo, re := pathIPs(connPathKey(c))
		h.mu.Lock()
		at, over := h.ended[lo+">"+re]
		over = over && h.now().Sub(at) < splitKeep
		h.mu.Unlock()
		if over {
			c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			c.Write([]byte{splitEnd})
			car.Close()
			return
		}
	}
	if err != nil || string(b[:4]) != directMagic || b[4] != directVer && !split {
		car.Close()
		return
	}
	want := DirDirect
	switch {
	case split:
		want = DirSplit
		c.SetWriteDeadline(time.Now().Add(3 * time.Second))
		_, err = c.Write([]byte{splitTaken})
		c.SetWriteDeadline(time.Time{})
		if err != nil {
			car.Close()
			return
		}
	case b[5]&^helloProbe == 1:
		want = DirAuto
	case b[5]&^helloProbe == helloFall:
		want = dirFall
	}
	lo, re := pathIPs(connPathKey(c))
	k := lo + ">" + re
	h.mu.Lock()
	if h.closed || h.n >= directMaxHub {
		h.mu.Unlock()
		car.Close()
		return
	}
	now := h.now()
	p := h.m[k]
	if p == nil {
		p = &directPath{}
		h.m[k] = p
		if h.kept[k] && want == DirAuto { // lb_dirauto.go
			p.direct, p.since = true, now
			a := p.autoState(now)
			a.why, a.whyAt = "direct kept over the restart", now
			h.logf("lb direct: path %s: auto: direct kept over the restart", k)
			delete(h.kept, k)
		}
		h.logf("lb direct: path %s: the Iran side dials it now (wish: %s)", k, want)
	} else if p.want != want {
		h.logf("lb direct: path %s: wish %s -> %s", k, p.want, want)
	}
	if fell && !p.fell && p.want != DirSplit {
		p.was = p.want
	}
	p.want, p.last, p.fell, p.askable = want, now, fell, ask
	p.q = append(p.q, parkedConn{car, now, !split && b[5]&helloProbe != 0, ask})
	h.n++
	close(h.wake)
	h.wake = make(chan struct{})
	h.mu.Unlock()
}

// sweep closes parked connections past their age and forgets paths the edge
// stopped offering.
func (h *DirectHub) sweep() {
	h.mu.Lock()
	var dead []*tlscarrier.Carrier
	now := h.now()
	for k, p := range h.m {
		keep := p.q[:0]
		for _, x := range p.q {
			if now.Sub(x.at) >= directLife+20*time.Second || !connUp(x.car) {
				dead = append(dead, x.car)
				h.n--
			} else {
				keep = append(keep, x)
			}
		}
		p.q = keep
		if len(p.q) == 0 && now.Sub(p.last) > 2*directLife {
			delete(h.m, k)
			h.logf("lb direct: path %s: the Iran side offers it no more, reverse again", k)
		}
	}
	h.mu.Unlock()
	for _, c := range dead {
		c.Close()
	}
}

// Close drops every parked connection (exit, or this process is draining:
// the edge parks new ones at the new process).
func (h *DirectHub) Close() {
	h.mu.Lock()
	h.closed = true
	var dead []*tlscarrier.Carrier
	for _, p := range h.m {
		for _, x := range p.q {
			dead = append(dead, x.car)
		}
		p.q = nil
	}
	h.n = 0
	close(h.wake)
	h.wake = make(chan struct{})
	h.mu.Unlock()
	for _, c := range dead {
		c.Close()
	}
}

// pathLocked is the path's state; local "" (the default route) takes the first
// one with that Iran address.
func (h *DirectHub) pathLocked(local, remote string) (string, *directPath) {
	if local == "*" {
		local = ""
	}
	k := local + ">" + remote
	if local != "" {
		return k, h.m[k]
	}
	for x, p := range h.m {
		if _, re := pathIPs(x); re == remote {
			return x, p
		}
	}
	return k, nil
}

// Use reports whether the next link of path local>remote should be direct.
// cut: the balancer holds the path cut now. auto starts in reverse; when it
// changes says lb_dirauto.go.
func (h *DirectHub) Use(local, remote string, cut bool) bool { return h.use(local, remote, cut, true) }

func (h *DirectHub) use(local, remote string, cut, dial bool) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	k, p := h.pathLocked(local, remote)
	if p == nil || p.want != DirAuto && p.want != DirSplit { // without a parked one too: Iran parks as soon as it sees its carrier closed
		if d, on := h.fallLocked(local, remote); on {
			return d
		}
	}
	if p == nil {
		return h.keptWishLocked(local, remote) == DirDirect
	}
	if p.want == dirFall {
		return false
	}
	now := h.now()
	if len(p.q) == 0 && now.Sub(p.last) > directGrace {
		return false
	}
	if p.want == DirDirect {
		return true
	}
	if p.want == DirSplit { // Split says it
		return false
	}
	if p.udp { // nothing to compare: lb_dirauto.go
		return p.direct
	}
	if yes, wait := h.scoredLocked(p, now); yes {
		h.stepLocked(k, p, cut, now)
		if a := p.a; dial && a.trial && a.links[dirIdx(!p.direct)]+a.given < dirTrialLinks {
			a.given++
			return !p.direct
		}
	} else if !wait && cut && now.Sub(p.since) >= directHold {
		h.flipLocked(k, p, now, "the path is cut")
	}
	return p.direct
}

// Failed: a dial in the given direction failed; auto tries the other one.
func (h *DirectHub) Failed(local, remote string, direct bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	k, p := h.pathLocked(local, remote)
	if p != nil && p.a != nil && p.a.trial && p.direct != direct {
		p.a.dialBad++ // of the try: the path itself does not depend on it
	}
	if p == nil || p.want != DirAuto || p.direct != direct {
		return
	}
	now := h.now()
	if !direct && (len(p.q) == 0 || now.Sub(p.since) < directBackMax) {
		return // nothing to change to, or just changed
	}
	if direct && now.Sub(p.last) < directSettle {
		return // the edge gets through; it only had none ready (a burst, a restart)
	}
	h.flipLocked(k, p, now, "a dial failed")
}

func (h *DirectHub) flipLocked(k string, p *directPath, now time.Time, why string) {
	p.direct, p.since = !p.direct, now
	d := DirReverse
	if p.direct {
		d = DirDirect
	}
	p.a.flipped(now, why)
	h.logf("lb direct: path %s: auto -> %s (%s)", k, d, why)
}

var errNoParked = errors.New("lb direct: no connection from the Iran side is waiting on this path")

// Take returns a parked connection of the path, started, waiting up to wait.
func (h *DirectHub) Take(ctx context.Context, local, remote string, wait time.Duration) (*tlscarrier.Carrier, error) {
	return h.take(ctx, local, remote, wait, []byte{directStart})
}

// take writes start, whose first byte says what the connection is for.
func (h *DirectHub) take(ctx context.Context, local, remote string, wait time.Duration, start []byte) (*tlscarrier.Carrier, error) {
	tm := time.NewTimer(wait)
	defer tm.Stop()
	for {
		h.mu.Lock()
		wake := h.wake
		var car *tlscarrier.Carrier
		var dead []*tlscarrier.Carrier
		if _, p := h.pathLocked(local, remote); p != nil {
			for len(p.q) > 0 && car == nil { // the newest first
				x := p.q[len(p.q)-1]
				if start[0] == directProbe && !x.probe {
					break // an older Iran side
				}
				if start[0] == splitAsk && !x.ask {
					break
				}
				p.q = p.q[:len(p.q)-1]
				h.n--
				if h.now().Sub(x.at) < directFresh && connUp(x.car) {
					car = x.car
					// It was waiting until now: the other dials of the same moment
					// wait for the next one, they do not go back to reverse.
					p.last = h.now()
				} else {
					dead = append(dead, x.car)
				}
			}
		}
		closed := h.closed
		h.mu.Unlock()
		for _, c := range dead {
			c.Close()
		}
		if car != nil {
			c := car.RawConn()
			c.SetWriteDeadline(time.Now().Add(3 * time.Second))
			_, err := c.Write(start)
			c.SetWriteDeadline(time.Time{})
			if err == nil {
				return car, nil
			}
			car.Close()
			continue
		}
		if closed {
			return nil, errNoParked
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-tm.C:
			return nil, errNoParked
		case <-wake:
		}
	}
}

// ---- edge side ---------------------------------------------------------------

// DirectTarget is one path the edge keeps connections parked on.
type DirectTarget struct {
	Local string // this server's source IP
	Addr  string // the exit's ip:port (resolved from Host)
	Host  string // its domain: the TLS SNI
	Auto  bool
	Fall  bool // for an emergency only (lb_dirfall.go)
	Probe bool // the exit knows directProbe
	Split bool // lb_split.go
	// AskSplit: the exit may ask for split on it (lb_l105_fallsplit.go)
	AskSplit bool
	// Front: the listener's, nil = its certificate (the same pointer as long as
	// it does not change: a new one replaces the parked connections)
	Front *tlscarrier.FrontProfile
}

// DirectKeeper keeps the edge's parked connections. Targets is read again
// every 2 s, so a reload of the lb section takes effect at once.
type DirectKeeper struct {
	Targets func() []DirectTarget
	Dial    func(ctx context.Context, t DirectTarget) (*tlscarrier.Carrier, error)
	Log     func(string, ...any)

	mu     sync.Mutex
	wanted map[string]time.Time // Local: when a target last asked for it
	auto   map[string]bool      // Local: its targets are auto (the exit decides)
	works  map[string]time.Time // Local>exit IP: when a parked connection was last seen accepted
	splits map[string]bool      // Local: its targets are split (lb_split.go)
	split  map[string]splitNote
	// splitNow: the split targets of the last round (SplitInfo).
	splitNow map[string]DirectTarget
	ask      map[string]bool // Local>Addr: split for an emergency (lb_l105_fallsplit.go)
	askN     atomic.Int64    // changes of it
}

// WantTurn reports whether a link of this path and direction should give way
// to one the other way: to direct only while the exit accepts connections
// from here, to reverse once it has seen that none are offered any more.
func (k *DirectKeeper) WantTurn(path string, direct bool) bool {
	if zduLinksMoved() {
		return false // the new process does it
	}
	lo, re := pathIPs(path)
	k.mu.Lock()
	defer k.mu.Unlock()
	at, ok := k.wanted[lo]
	if !ok {
		return direct
	}
	if time.Since(at) > 5*time.Second { // not a target now
		return direct && time.Since(at) > directGrace+5*time.Second
	}
	if k.splits[lo] {
		return direct
	}
	return !k.auto[lo] && !direct && time.Since(k.works[lo+">"+re]) < directGrace
}

func (k *DirectKeeper) note(want map[string]DirectTarget) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.wanted == nil {
		k.wanted, k.auto = map[string]time.Time{}, map[string]bool{}
		k.splits = map[string]bool{}
	}
	if k.works == nil {
		k.works = map[string]time.Time{}
	}
	now := time.Now()
	k.splitNow = map[string]DirectTarget{}
	for _, t := range want {
		if t.Split {
			k.splitNow[t.Local+">"+t.Addr] = t
			tlscarrier.AcceptSplit.Store(true)
		}
		k.wanted[t.Local], k.auto[t.Local], k.splits[t.Local] = now, t.Auto || t.Fall, t.Split
		if ap, err := netip.ParseAddrPort(t.Addr); t.Fall && err == nil {
			fallParked.Store(t.Local+">"+ap.Addr().Unmap().String(), now)
		} else if (t.Auto || t.Split) && err == nil {
			turnParked.Store(t.Local+">"+ap.Addr().Unmap().String(), now) // lb_l105_way.go
		}
	}
}

// accepted notes that a parked connection of t was kept by the exit.
func (k *DirectKeeper) accepted(t DirectTarget) {
	ap, err := netip.ParseAddrPort(t.Addr)
	if err != nil {
		return
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.works == nil {
		k.works = map[string]time.Time{}
	}
	k.works[t.Local+">"+ap.Addr().String()] = time.Now()
}

// Taken: an exit keeps connections parked from this address of ours now.
func (k *DirectKeeper) Taken(local string) bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	for x, at := range k.works {
		if lo, _ := pathIPs(x); lo == local && time.Since(at) < directGrace {
			return true
		}
	}
	return false
}

func (k *DirectKeeper) run(ctx context.Context, serve func(car *tlscarrier.Carrier, from string)) {
	stops := map[string]context.CancelFunc{}
	defer func() {
		for _, s := range stops {
			s()
		}
	}()
	t := time.NewTicker(2 * time.Second)
	defer t.Stop()
	began := time.Now()
	for {
		want := map[string]DirectTarget{}
		moved, asks := zduLinksMoved(), k.askN.Load()
		if !moved { // the new process parks its own
			for _, x := range k.emergencySplit(k.Targets()) {
				for i := 0; i < directPark; i++ {
					want[fmt.Sprintf("%v#%d", x, i)] = x
				}
			}
		}
		k.note(want)
		for id, s := range stops {
			if _, ok := want[id]; !ok {
				s()
				delete(stops, id)
			}
		}
		for id, x := range want {
			if stops[id] == nil {
				c, cancel := context.WithCancel(ctx)
				stops[id] = cancel
				go k.slot(c, ctx, x, serve)
			}
		}
		var soon <-chan time.Time
		if len(want) == 0 && time.Since(began) < 5*time.Second {
			soon = time.After(100 * time.Millisecond) // the domain is being resolved: a split path has no link until then
		}
		look := time.NewTicker(100 * time.Millisecond)
		for again := false; !again; {
			select {
			case <-ctx.Done():
				look.Stop()
				return
			case <-t.C:
				again = true
			case <-soon:
				again = true
			case <-look.C:
				again = zduLinksMoved() != moved || k.askN.Load() != asks // lb_hand103.go, lb_l105_fallsplit.go
			}
		}
		look.Stop()
	}
}

// slot keeps one connection parked: ctx ends the parking, run the tunnel.
func (k *DirectKeeper) slot(ctx, run context.Context, t DirectTarget, serve func(*tlscarrier.Carrier, string)) {
	back := directBackMin
	var lastLog time.Time
	for ctx.Err() == nil {
		started, err := k.parkOnce(ctx, run, t, serve)
		if started || err == nil {
			back = directBackMin
			continue
		}
		if ctx.Err() != nil {
			return
		}
		if time.Since(lastLog) > time.Minute {
			lastLog = time.Now()
			k.Log("lb direct: %s > %s (%s): %v", t.Local, t.Host, t.Addr, err)
		}
		select {
		case <-ctx.Done():
		case <-time.After(jitterDur(back)):
		}
		back = min(back*2, directBackMax)
	}
}

// parkOnce dials, says hello and waits for the start byte. nil error with
// started false: it reached its age and is to be replaced.
func (k *DirectKeeper) parkOnce(ctx, run context.Context, t DirectTarget, serve func(*tlscarrier.Carrier, string)) (started bool, err error) {
	car, err := k.Dial(ctx, t)
	if err != nil {
		if t.Split {
			k.noteSplit(t, false, "cannot reach its direct listener (there: hs2 lb direct-listen): "+err.Error())
		}
		return false, err
	}
	c := car.RawConn()
	ver, wish := byte(directVer), byte(0)
	if t.Auto {
		wish = 1
	} else if t.Fall {
		wish = helloFall
	}
	if t.Probe {
		wish |= helloProbe
	}
	if t.AskSplit {
		wish |= helloSplit
	}
	if t.Split { // no directProbe on it: the other half would be missing
		ver, wish = splitHelloVer, splitWish
		if t.Fall {
			wish = splitWishFall
		}
	}
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = c.Write(append([]byte(directMagic), ver, wish))
	c.SetWriteDeadline(time.Time{})
	if err != nil {
		car.Close()
		return false, err
	}
	if t.Split {
		return k.parkSplit(ctx, run, t, car, serve)
	}
	parked := time.Now()
	life := directLife + jitterDur(20*time.Second)/2
	c.SetReadDeadline(parked.Add(life))
	done := make(chan struct{})
	waiter := make(chan struct{})
	go func() { // the target is gone or the tunnel stops
		defer close(waiter)
		tk := time.NewTicker(3 * time.Second)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				c.SetReadDeadline(time.Now())
			case <-tk.C:
				k.accepted(t) // still open: the exit took the hello
				continue
			case <-done:
			}
			return
		}
	}()
	var b [1]byte
	_, err = io.ReadFull(c, b[:])
	close(done)
	<-waiter
	if err != nil {
		car.Close()
		if ne, ok := err.(net.Error); ok && ne.Timeout() {
			return false, nil
		}
		if time.Since(parked) > 5*time.Second {
			return false, nil // the exit closed it (a restart, a handover): replace it
		}
		return false, fmt.Errorf("parked connection ended: %w", err)
	}
	if b[0] == directProbe && t.Probe {
		k.accepted(t)
		go servePathProbe(car)
		return true, nil
	}
	if b[0] == splitAsk && t.AskSplit {
		car.Close()
		k.accepted(t)
		k.asked(t, true)
		return true, nil
	}
	if b[0] != directStart {
		car.Close()
		return false, errors.New("unexpected start byte")
	}
	c.SetReadDeadline(time.Time{})
	k.accepted(t)
	from, _, e := net.SplitHostPort(c.RemoteAddr().String())
	if e != nil {
		from = t.Addr
	}
	go serve(car, from)
	return true, nil
}

// PathCut reports whether the balancer holds the path cut now (l689, auto).
func (b *LB) PathCut(p LBPath) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.judge == nil {
		return false
	}
	q := b.judge.p[p.Name()]
	return q != nil && q.cut
}

// LBDirOf (set once before the tunnel starts) is the configured direction of
// a status row's path ("local>remote", remote "" on Iran's per-address rows).
var LBDirOf func(local, remote string) string

func rowPath(r *LBPathView) string {
	if r.Remote == "" || strings.Contains(r.Remote, ",") {
		return r.Local
	}
	return r.Local + ">" + r.Remote
}

// Wish is what the edge asked for on the path ("" = it dials it no more).
func (h *DirectHub) Wish(local, remote string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if local == "*" {
		local = ""
	}
	if _, p := h.pathLocked(local, remote); p != nil && p.want != dirFall {
		return p.want
	}
	return ""
}

// TurnLinks closes one idle link that runs in the other direction than its
// path wants now; the pool dials its replacement the right way. A link with a
// user connection is left alone and turns once it is free. It returns the
// path it did that on ("" = none).
func (b *LB) TurnLinks(wantDirect func(p LBPath) bool) string {
	return b.TurnLinksOK(func(p LBPath) (bool, bool) { return wantDirect(p), true })
}

// TurnLinksOK is TurnLinks for a wantDirect that may leave a path alone (ok false).
func (b *LB) TurnLinksOK(wantDirect func(p LBPath) (direct, ok bool)) string {
	return b.turnIdle(wantDirect, func(m *linkMeter) (bool, bool) { return m.direct, !m.udp })
}

// turnIdle: of a link, is says which way it runs, and whether that counts.
func (b *LB) turnIdle(wantIt func(p LBPath) (on, ok bool), is func(*linkMeter) (bool, bool)) string {
	type cand struct {
		p LBPath
		h lbHooks
	}
	b.mu.Lock()
	var cs []cand
	for k, h := range b.hooks {
		if i, ok := b.held[k]; ok && h.mtr != nil && h.retire != nil {
			cs = append(cs, cand{b.paths[i], h})
		}
	}
	b.mu.Unlock()
	if len(cs) < 2 {
		return "" // never the only link
	}
	want := map[string][2]bool{}
	for _, c := range cs {
		n := c.p.Name()
		w, ok := want[n]
		if !ok {
			w[0], w[1] = wantIt(c.p)
			want[n] = w
		}
		if on, ok := is(c.h.mtr); ok && w[1] && on != w[0] && c.h.retire() {
			return n
		}
	}
	return ""
}
