package engine

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

func directTestServer(t *testing.T, key []byte) *tlscarrier.Server {
	t.Helper()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tpl := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{"k.example.com"}, NotAfter: time.Now().Add(time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, tpl, tpl, &k.PublicKey, k)
	if err != nil {
		t.Fatal(err)
	}
	return &tlscarrier.Server{SharedKey: key, Cert: tls.Certificate{Certificate: [][]byte{der}, PrivateKey: k}, BackendAddr: "127.0.0.1:1"}
}

type directRig struct {
	hub    *DirectHub
	served chan *tlscarrier.Carrier
	mu     sync.Mutex
	tg     []DirectTarget
	addr   string
}

func newDirectRig(t *testing.T, network, bind string, auto bool) *directRig {
	return newDirectRigFrom(t, network, bind, auto, nil)
}

func newDirectRigKept(t *testing.T, kept map[string]bool) *directRig {
	return newDirectRigFrom(t, "tcp4", "127.0.0.1", true, kept)
}

func newDirectRigFrom(t *testing.T, network, bind string, auto bool, kept map[string]bool) *directRig {
	t.Helper()
	key := make([]byte, 32)
	ln, err := net.Listen(network, net.JoinHostPort(bind, "0"))
	if err != nil {
		t.Skipf("no %s loopback: %v", network, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	r := &directRig{hub: NewDirectHub(t.Logf), served: make(chan *tlscarrier.Carrier, 64), addr: ln.Addr().String()}
	r.hub.Restore(kept)
	go r.hub.Serve(ctx, ln, directTestServer(t, key))
	r.tg = []DirectTarget{{Local: bind, Addr: r.addr, Host: "k.example.com", Auto: auto}}
	k := &DirectKeeper{Log: func(string, ...any) {},
		Targets: func() []DirectTarget { r.mu.Lock(); defer r.mu.Unlock(); return r.tg },
		Dial: func(ctx context.Context, x DirectTarget) (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: x.Addr, SNI: x.Host, BindIP: x.Local, Key: key})
		}}
	go k.run(ctx, func(c *tlscarrier.Carrier, _ string) { r.served <- c })
	return r
}

func dirWait(t *testing.T, what string, d time.Duration, f func() bool) {
	t.Helper()
	for end := time.Now().Add(d); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if f() {
			return
		}
	}
	t.Fatalf("timed out: %s", what)
}

func (h *DirectHub) parkedN() int { h.mu.Lock(); defer h.mu.Unlock(); return h.n }

// The exit takes a parked connection, both ends carry data over it, and the
// edge parks a new one in its place; IPv4 and IPv6.
func TestL689TakeServesAndRefills(t *testing.T) {
	for _, c := range [][2]string{{"tcp4", "127.0.0.1"}, {"tcp6", "::1"}} {
		t.Run(c[0], func(t *testing.T) {
			r := newDirectRig(t, c[0], c[1], false)
			dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
			if !r.hub.Use(c[1], c[1], false) || !r.hub.Use("", c[1], false) || r.hub.Wish(c[1], c[1]) != DirDirect {
				t.Fatal("the path should be direct")
			}
			for i := 0; i < 6; i++ {
				x, err := r.hub.Take(context.Background(), c[1], c[1], 5*time.Second)
				if err != nil {
					t.Fatalf("take %d: %v", i, err)
				}
				defer x.Close()
				var e *tlscarrier.Carrier
				select {
				case e = <-r.served:
				case <-time.After(5 * time.Second):
					t.Fatal("the edge did not serve it")
				}
				defer e.Close()
			}
			dirWait(t, "refilled", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
		})
	}
}

// Data flows both ways after the start byte, with nothing extra in front.
func TestL689CleanStream(t *testing.T) {
	r := newDirectRig(t, "tcp4", "127.0.0.1", false)
	x, err := r.hub.Take(context.Background(), "127.0.0.1", "127.0.0.1", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	e := <-r.served
	defer x.Close()
	defer e.Close()
	for _, p := range [][2]net.Conn{{x.RawConn(), e.RawConn()}, {e.RawConn(), x.RawConn()}} {
		go p[0].Write([]byte("hello"))
		b := make([]byte, 5)
		p[1].SetReadDeadline(time.Now().Add(3 * time.Second))
		if n, err := p[1].Read(b); err != nil || string(b[:n]) != "hello" {
			t.Fatalf("read %q %v", b[:n], err)
		}
	}
}

// Removing the target closes the parked connections and the path goes back to
// reverse; the hub forgets it.
func TestL689TargetRemoved(t *testing.T) {
	g := directGrace
	directGrace = 300 * time.Millisecond
	defer func() { directGrace = g }()
	r := newDirectRig(t, "tcp4", "127.0.0.1", false)
	dirWait(t, "parked", 5*time.Second, func() bool { return r.hub.parkedN() == directPark })
	r.mu.Lock()
	r.tg = nil
	r.mu.Unlock()
	dirWait(t, "reverse again", 8*time.Second, func() bool { return !r.hub.Use("127.0.0.1", "127.0.0.1", false) })
}

func TestL689AutoSwitch(t *testing.T) { // the rule by cuts alone (HS2_DIR_SCORE=0)
	dirScore = false
	defer func() { dirScore = true }()
	now := time.Unix(1000, 0)
	h := NewDirectHub(t.Logf)
	h.now = func() time.Time { return now }
	h.m["k>i"] = &directPath{want: DirAuto, last: now, q: []parkedConn{{nil, now}}}
	use := func(cut bool) bool { h.m["k>i"].last = now; return h.Use("k", "i", cut) }
	if use(false) {
		t.Fatal("auto starts in reverse")
	}
	if !use(true) {
		t.Fatal("a cut path changes direction")
	}
	if !use(true) {
		t.Fatal("no second change within directHold")
	}
	now = now.Add(directHold)
	if use(true) {
		t.Fatal("still cut after directHold: back to reverse")
	}
	now = now.Add(time.Minute)
	h.Failed("k", "i", false)
	if !use(false) {
		t.Fatal("a failed reverse dial changes to direct")
	}
	h.Failed("k", "i", false) // not the direction in use
	if !use(false) {
		t.Fatal("a stale failure must not change it")
	}
	h.Failed("k", "i", true)
	if !use(false) {
		t.Fatal("no parked one for a moment is no reason to leave direct")
	}
	now = now.Add(directSettle)
	h.Failed("k", "i", true)
	if use(false) {
		t.Fatal("a failed direct take goes back to reverse")
	}
}

// A silent or wrong hello never becomes a parked connection.
func TestL689BadHello(t *testing.T) {
	key := make([]byte, 32)
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h := NewDirectHub(t.Logf)
	go h.Serve(ctx, ln, directTestServer(t, key))
	c, err := tlscarrier.DialFrom(ln.Addr().String(), "k.example.com", key, "")
	if err != nil {
		t.Fatal(err)
	}
	c.RawConn().Write([]byte("GET / "))
	b := make([]byte, 1)
	c.RawConn().SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, err := c.RawConn().Read(b); err == nil || h.parkedN() != 0 {
		t.Fatalf("err %v, parked %d", err, h.parkedN())
	}
}
