package engine

import (
	"bytes"
	"context"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

func TestL80Answer(t *testing.T) {
	a := l80Ans{ok: true, role: 7, hop: 9, at: 1798790051726699, hold: 12340, dial: 31, q: 77, prtt: true}
	b := a.encode()
	if len(b) != len(l559Answer) {
		t.Fatal("the answer's length is the wire's:", len(b))
	}
	if g := l80Decode(b); g != a {
		t.Fatalf("%+v want %+v", g, a)
	}
	big := l80Ans{hold: 1 << 40, dial: 1 << 20, q: 1 << 30}
	if g := l80Decode(big.encode()); g.hold != 655350 || g.q != 255 || g.dial != 255 || g.prtt {
		t.Fatalf("saturation %+v", g)
	}
	if l80Decode(l559Answer).ok || l80Decode(nil).ok || l80Decode(b[:9]).ok {
		t.Fatal("an older exit's answer must not decode")
	}
	// a conn the exit did not register (an own test, a stray dial): the old answer
	if g, _ := l80Answer(&net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}); string(g) != string(l559Answer) {
		t.Fatalf("%q", g)
	}
}

func TestL80Rate(t *testing.T) {
	var r l80Rate
	now := time.Unix(6000, 0)
	n := int64(0)
	for i := 0; i < 50; i++ {
		if r.ok(now.Add(time.Duration(i) * time.Second)) {
			n++
		}
	}
	if n != l80PerMin {
		t.Fatalf("%d lines in a minute, want %d", n, l80PerMin)
	}
	if !r.ok(now.Add(61 * time.Second)) {
		t.Fatal("the next minute starts anew")
	}
}

// l80Relay carries the links and can hold one direction for a while (bytes
// wait, none is lost), as a loss repaired by a retransmit does.
type l80Relay struct {
	hold [2]atomic.Int64 // unix ns until which the direction stands; 0 up, 1 down
	mu   sync.Mutex
	ends []net.Conn // both ends of every connection carried, for l82
}

func (r *l80Relay) listen(t *testing.T, to string) string {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	pipe := func(dst, src net.Conn, d int) {
		defer dst.Close()
		b := make([]byte, 32<<10)
		for {
			n, err := src.Read(b)
			if n > 0 {
				time.Sleep(time.Until(time.Unix(0, r.hold[d].Load())))
				if _, e := dst.Write(b[:n]); e != nil {
					return
				}
			}
			if err != nil {
				return
			}
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			u, err := net.Dial("tcp", to)
			if err != nil {
				c.Close()
				continue
			}
			r.mu.Lock()
			r.ends = append(r.ends, c, u)
			r.mu.Unlock()
			go pipe(u, c, 0)
			go pipe(c, u, 1)
		}
	}()
	return ln.Addr().String()
}

type l80Log struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *l80Log) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *l80Log) lines(sub string) (out []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, s := range strings.Split(l.b.String(), "\n") {
		if strings.Contains(s, sub) {
			out = append(out, s)
		}
	}
	return
}

// l80Child runs the calling test again in a process of its own (true there):
// a tunnel's goroutines outlive the test, so its settings are never put back.
func l80Child(t *testing.T, env ...string) bool {
	if os.Getenv("HS2_L80_CHILD") == t.Name() {
		return true
	}
	c := exec.Command(os.Args[0], "-test.run", "^"+t.Name()+"$", "-test.v", "-test.timeout", "120s")
	c.Env = append(append(os.Environ(), "HS2_L80_CHILD="+t.Name()), env...)
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("%v\n%s", err, out)
	}
	for _, l := range strings.Split(string(out), "\n") {
		if strings.Contains(l, "_test.go:") || strings.Contains(l, "l82 openshare") {
			t.Log(l)
		}
	}
	return false
}

// l80Tunnel (the child) runs a tunnel of two links with fast probes through a
// relay; capped: the duplication budget reads as full.
func l80Tunnel(t *testing.T, capped bool) (*l80Relay, *l80Log) {
	mconnOn.Store(true)
	mconnLite.Store(true)
	liteHedge, liteHedge3, liteHedge4, liteHedge7, liteHedge8 = true, true, true, true, true
	l559Every, l559LogEvery, l80PerMin, l573LabCap = 25*time.Millisecond, time.Second, 1000, capped
	out := &l80Log{}
	log.SetOutput(io.MultiWriter(out, log.Writer()))

	key := bytes.Repeat([]byte{0x5a}, 32)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	raw, _ := net.Listen("tcp", "127.0.0.1:0")
	srv := &tlscarrier.Server{SharedKey: key, Cert: testCert(t), BackendAddr: "127.0.0.1:1"}
	go RunKharej(ctx, KharejConfig{Listener: raw, Server: srv, Panel: echoPanel(t)})
	rel := &l80Relay{}
	go RunIran(ctx, IranConfig{
		Dialer: NewMTCPDialer(rel.listen(t, raw.Addr().String()), "lab.example.com", key, ""),
		Min:    2, Max: 2, PerLink: 50, ListenIP: "127.0.0.1", Ports: []string{freePort(t)},
	})
	return rel, out
}

// TestL80EndToEnd: real links through a relay that holds one direction; the
// line names the direction, and the single copy's reason.
func TestL80EndToEnd(t *testing.T) {
	if !l80Child(t) {
		return
	}
	rel, out := l80Tunnel(t, true)
	ok0 := l559Stat.ok.Load()
	for end := time.Now().Add(20 * time.Second); l559Stat.ok.Load() < ok0+40; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no probes: ok", l559Stat.ok.Load()-ok0)
		}
	}
	for d, name := range []string{"at=up", "at=down"} {
		rel.hold[d].Store(time.Now().Add(250 * time.Millisecond).UnixNano())
		var got []string
		for end := time.Now().Add(5 * time.Second); len(got) == 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			got = out.lines("l80 slow id=")
			got = filterL80(got, name)
		}
		if len(got) == 0 {
			t.Fatalf("no %s line; all: %v", name, out.lines("l80 "))
		}
		if !regexp.MustCompile(`first raw.* link=\d+ 127\.0\.0\.1>127\.0\.0\.1 tcp`).MatchString(got[0]) ||
			!strings.Contains(got[0], "copy no(budget)") || !strings.Contains(got[0], "hop=") {
			t.Fatal(got[0])
		}
		time.Sleep(300 * time.Millisecond)
	}
	time.Sleep(1200 * time.Millisecond)
	if s := out.lines("l80 probes "); len(s) == 0 || !strings.Contains(strings.Join(s, "\n"), "up=") {
		t.Fatal(out.lines("l80 "))
	}
	if n := len(out.lines("l80 slow")); n > 60 {
		t.Fatalf("%d slow lines: fast probes must not be logged", n)
	}
}

// TestL80TwoCopies: with the budget open a probe has a second copy and is
// counted apart.
func TestL80TwoCopies(t *testing.T) {
	if !l80Child(t) {
		return
	}
	two := l80Stat.two.Load()
	_, out := l80Tunnel(t, false)
	for end := time.Now().Add(20 * time.Second); l80Stat.two.Load() == two; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatal("no hedged probe", out.lines("l80 probes"))
		}
	}
}

func filterL80(in []string, sub string) (out []string) {
	for _, s := range in {
		if strings.Contains(s, sub) {
			out = append(out, s)
		}
	}
	return
}
