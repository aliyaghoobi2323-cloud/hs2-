package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

func l99Kharej() fileConfig {
	return fileConfig{Mode: "listen", Reverse: true, Carrier: "l3mtcp", Addr: "192.0.2.1:2082", BindLocalIP: "198.51.100.7", LB: &lbConfig{Enabled: true,
		Iran: []lbIP{{IP: "192.0.2.1", Weight: 100}}, Kharej: []lbIP{{IP: "198.51.100.7", Weight: 50}, {IP: "198.51.100.8", Weight: 50}}}}
}

func l99Change(t *testing.T, cur []byte, o directListenOpts) ([]byte, fileConfig) {
	t.Helper()
	var fc fileConfig
	if err := json.Unmarshal(cur, &fc); err != nil {
		t.Fatal(err)
	}
	nb, err := directListenChange(cur, fc, o)
	if err != nil {
		t.Fatal(err)
	}
	var n fileConfig
	if err := json.Unmarshal(nb, &n); err != nil {
		t.Fatal(err)
	}
	return nb, n
}

// The commands: the key is made once, stays in this side's config through every
// rewrite of it, and is in nothing that is shown or sent.
func TestL99Listen(t *testing.T) {
	cur, _ := json.Marshal(l99Kharej())
	b, fc := l99Change(t, cur, directListenOpts{front: "reality", site: "www.example.com", port: 2083})
	d := fc.LB.Direct
	if !d.reality() || d.Port != 2083 || d.Front.Target != "www.example.com:443" || d.Front.PrivateKey == "" || len(d.Front.ShortIDs) != 1 || d.CertFile != "" {
		t.Fatalf("%+v", d)
	}
	priv, sid := d.Front.PrivateKey, d.Front.ShortIDs[0]

	say := directSay(fc, nil)
	js, _ := json.Marshal(say)
	if say.Port != 2083 || strings.Join(say.IPs, ",") != "198.51.100.7,198.51.100.8" || say.Front.PublicKey == "" {
		t.Fatalf("%s", js)
	}
	diff, err := semanticDiff(cur, b, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	var shown strings.Builder
	for _, x := range diff {
		shown.WriteString(x.String())
	}
	for what, s := range map[string]string{"the announcement": string(js), "the code": directCode(say), "the diff": shown.String(), "the status line": directFrontLine(fc, nil)} {
		if strings.Contains(s, priv) {
			t.Errorf("the private key is in %s", what)
		}
	}
	if strings.Contains(directFrontLine(fc, nil)+shown.String(), sid) {
		t.Error("the short id is in the status line or the diff")
	}
	if strings.Contains(string(js), "target") {
		t.Errorf("the site's address is announced: %s", js)
	}

	// another command rewrites the lb section through its types
	nb, err := withOwnList(b, fc, func(l []lbIP) ([]lbIP, error) { return splitEqual(l), nil })
	if err != nil {
		t.Fatal(err)
	}
	var n fileConfig
	if json.Unmarshal(nb, &n); n.LB.Direct == nil || n.LB.Direct.Front.PrivateKey != priv {
		t.Fatal("the key is lost when another lb command writes the config")
	}

	// to a certificate and back: the same key; --new-key: another
	cb, cf := l99Change(t, nb, directListenOpts{front: "tls", cert: "c.pem", key: "k.pem"})
	if d := cf.LB.Direct; d.reality() || d.CertFile != "c.pem" || d.Port != 0 {
		t.Fatalf("%+v", d)
	}
	if s := directSay(cf, nil); s.Front.NormKind() != "tls" || s.Front.PublicKey != "" || s.Port != 2082 || s.IPs != nil {
		t.Fatalf("%+v", s)
	}
	rb, rf := l99Change(t, cb, directListenOpts{front: "reality"})
	if rf.LB.Direct.Front.PrivateKey != priv || rf.LB.Direct.Front.Target != "www.example.com:443" || rf.LB.Direct.CertFile != "" {
		t.Fatal("the change back made another key or forgot the site")
	}
	if _, kf := l99Change(t, rb, directListenOpts{front: "reality", newKey: true}); kf.LB.Direct.Front.PrivateKey == priv || kf.LB.Direct.Front.ShortIDs[0] == sid {
		t.Fatal("--new-key kept the key")
	}
	if _, of := l99Change(t, rb, directListenOpts{off: true}); of.LB.Direct != nil {
		t.Fatal("off left it")
	}
	// a plain certificate listener is written as before
	pb, _ := l99Change(t, cur, directListenOpts{front: "tls", cert: "c", key: "k"})
	if strings.Contains(string(pb), "front") {
		t.Fatalf("%s", pb)
	}
	for _, bad := range []directListenOpts{{front: "reality"}, {front: "reality", site: "cdn.cloudflare.com"}, {front: "both", site: "www.example.com"}} {
		if _, err := directListenChange(cur, l99Kharej(), bad); err == nil && bad.site != "cdn.cloudflare.com" {
			t.Errorf("%+v passed", bad)
		}
	}
	both := fc
	lb := *fc.LB
	dd := *fc.LB.Direct
	dd.CertFile, dd.KeyFile = "c", "k"
	lb.Direct, both.LB = &dd, &lb
	if validateLB(both) == nil {
		t.Error("a certificate beside the reality front passed")
	}
}

func l99Known(t *testing.T, fc fileConfig, s *engine.DirectSay) {
	t.Helper()
	old := configPath
	configPath = filepath.Join(t.TempDir(), "t.json")
	t.Cleanup(func() { configPath = old })
	if s != nil {
		if err := saveDirectFront(configPath, lbPeerKey(fc), "announcement", s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestL99Targets(t *testing.T) {
	fc := dirTestIran()
	fc.LB.Iran[0].Dir, fc.LB.Iran[1].Dir = "split", "auto"
	if err := validateLB(fc); err != nil {
		t.Fatal("no domain: ", err)
	}
	r := &directResolver{m: map[string]*directAnswer{}, logf: t.Logf, look: func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("198.51.100.9")}, nil
	}}
	l99Known(t, fc, nil)
	if g := directTargets(fc, r); len(g) != 0 {
		t.Fatalf("dialed without knowing the key: %+v", g)
	}
	if w := directWhy(fc, knownReality(fc)); len(w) != 2 || !strings.Contains(w["192.0.2.1>kharej"], "direct-code") {
		t.Fatalf("%v", w)
	}
	priv, pub, _ := tlscarrier.RealityKeygen()
	say := &engine.DirectSay{Port: 2083, IPs: []string{"198.51.100.7", "2001:db8::7", "198.51.100.8", "junk"},
		Front: &tlscarrier.FrontProfile{Kind: "reality", ServerNames: []string{"www.example.com"}, PublicKey: pub, PrivateKey: priv, ShortIDs: []string{"a1b2"}}}
	m := &touMgr{logf: t.Logf, fc: fc}
	m.gotDirect(fc, say)
	b, _ := os.ReadFile(directFrontPath(configPath))
	if len(b) == 0 || bytes.Contains(b, []byte(priv)) {
		t.Fatalf("%s", b)
	}
	g := directTargets(fc, r)
	if len(g) != 3 || g[0].Addr != "198.51.100.7:2083" || !g[0].Split || g[1].Addr != "198.51.100.8:2083" || g[2].Addr != "[2001:db8::7]:2083" || !g[2].Auto || g[0].Front == nil || g[0].Host != "www.example.com" {
		t.Fatalf("%+v", g)
	}
	// said again, with one address less: what stays keeps its parked connections
	say.IPs = say.IPs[:2]
	m.gotDirect(fc, say)
	h := directTargets(fc, r)
	if len(h) != 2 || h[0] != g[0] {
		t.Fatalf("%+v, was %+v", h, g[0])
	}
	m.gotDirect(fc, nil) // an older Kharej, or a restart: nothing is forgotten
	fc.LB.Iran[0].DirectHost = "198.51.100.50:443, 198.51.100.51"
	if g = directTargets(fc, r); len(g) != 3 || g[0].Addr != "198.51.100.50:443" || g[1].Addr != "198.51.100.51:2083" {
		t.Fatalf("%+v", g)
	}
	fc.LB.Iran[0].DirectHost = "k.example.com"
	for end := time.Now().Add(3 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if g = directTargets(fc, r); len(g) == 2 {
			break
		}
	}
	if len(g) != 2 || g[0].Addr != "198.51.100.9:2083" || g[0].Front == nil {
		t.Fatalf("%+v", g)
	}
	// back to a certificate: the domain is dialed with it, the key is forgotten
	m.gotDirect(fc, &engine.DirectSay{Port: 2083, Front: &tlscarrier.FrontProfile{Kind: "tls"}})
	if g = directTargets(fc, r); len(g) != 1 || g[0].Front != nil || g[0].Host != "k.example.com" || g[0].Addr != "198.51.100.9:2082" {
		t.Fatalf("%+v", g)
	}
	if s := readDirectFront(directFrontPath(configPath), "other:1"); s != nil {
		t.Fatal("the file of another tunnel is believed")
	}
}

func TestL99CodeAndDir(t *testing.T) {
	_, pub, _ := tlscarrier.RealityKeygen()
	say := &engine.DirectSay{Port: 443, IPs: []string{"198.51.100.7"}, Front: &tlscarrier.FrontProfile{Kind: "reality", ServerNames: []string{"www.example.com"}, PublicKey: pub, ShortIDs: []string{"a1b2"}}}
	s, err := parseDirectCode(directCode(say))
	if err != nil || s.Front.PublicKey != pub || s.Port != 443 {
		t.Fatal(s, err)
	}
	say.Port = 0
	for _, c := range []string{"", "x", directCodePrefix + "!", directCode(say), directCodePrefix + "e30"} {
		if _, err := parseDirectCode(c); err == nil {
			t.Errorf("%q passed", c)
		}
	}
	fc := dirTestIran()
	for _, host := range []string{"", "198.51.100.7"} {
		if _, err := setDirIP(fc, fc.LB.Iran, "192.0.2.1", "split", host); err == nil {
			t.Errorf("%q passed with no reality listener known", host)
		}
		if l, err := setDirIP(fc, fc.LB.Iran, "192.0.2.1", "split", host, true); err != nil || l[0].Dir != "split" {
			t.Errorf("%q: %v", host, err)
		}
		fc.LB.Iran[0].Dir, fc.LB.Iran[0].DirectHost = "", ""
	}
}

// The listener itself: Iran's dial gets in, a stranger sees the site, and so do
// a wrong key and a replayed hello.
func TestL99Listener(t *testing.T) {
	dir := t.TempDir()
	crt, key := filepath.Join(dir, "s.crt"), filepath.Join(dir, "s.key")
	if err := selfSignedCert(crt, key, "www.example.com", "127.0.0.1"); err != nil {
		t.Fatal(err)
	}
	pair, err := tls.LoadX509KeyPair(crt, key)
	if err != nil {
		t.Fatal(err)
	}
	site, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{pair}, NextProtos: []string{"h2", "http/1.1"}})
	if err != nil {
		t.Fatal(err)
	}
	defer site.Close()
	go func() {
		for {
			c, err := site.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 4096)
				if n, _ := c.Read(b); n > 0 {
					io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 4\r\nConnection: close\r\n\r\nsite")
				}
			}()
		}
	}()
	pl, _ := net.Listen("tcp", "127.0.0.1:0")
	port := pl.Addr().(*net.TCPAddr).Port
	pl.Close()
	cur, _ := json.Marshal(l99Kharej())
	_, fc := l99Change(t, cur, directListenOpts{front: "reality", site: "www.example.com", port: port})
	d := *fc.LB.Direct
	d.Front.Target = site.Addr().String()
	secret := bytes.Repeat([]byte{7}, 32)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hub, told, stop, err := startDirect(ctx, fc, d, secret, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if told != directPortText(port) {
		t.Fatal(told)
	}
	addr := net.JoinHostPort("127.0.0.1", told[len(directToldReality)+1:])
	prof := directSay(fc, nil).Front
	dial := func(p *tlscarrier.FrontProfile, k []byte, a string) (*tlscarrier.Carrier, error) {
		return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: a, BindIP: "127.0.0.1", Key: k, Profile: p, Tight: true})
	}
	// through a tap, so that the very bytes can be sent again
	tap, _ := net.Listen("tcp", "127.0.0.1:0")
	defer tap.Close()
	sent := make(chan []byte, 1)
	go func() {
		c, err := tap.Accept()
		if err != nil {
			return
		}
		u, err := net.Dial("tcp", addr)
		if err != nil {
			return
		}
		go func() { io.Copy(c, u); c.Close() }()
		var b bytes.Buffer
		buf := make([]byte, 64<<10)
		for {
			n, err := c.Read(buf)
			b.Write(buf[:n])
			if bytes.Count(b.Bytes(), nil) > 0 && len(sent) == 0 && b.Len() > 500 {
				sent <- bytes.Clone(b.Bytes())
			}
			if err != nil {
				u.Close()
				return
			}
			u.Write(buf[:n])
		}
	}()
	car, err := dial(prof, secret, tap.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer car.Close()
	car.RawConn().Write([]byte("HS2D\x01\x00"))
	got, err := hub.Take(ctx, "127.0.0.1", "127.0.0.1", 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer got.Close()

	// a stranger
	c, err := tls.Dial("tcp", addr, &tls.Config{ServerName: "www.example.com", InsecureSkipVerify: true})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(c.ConnectionState().PeerCertificates[0].Raw, pair.Certificate[0]) {
		t.Error("a stranger does not see the site's certificate")
	}
	io.WriteString(c, "GET / HTTP/1.1\r\nHost: www.example.com\r\n\r\n")
	if b, _ := io.ReadAll(c); !bytes.HasSuffix(b, []byte("site")) {
		t.Errorf("a stranger got %q", b)
	}
	c.Close()
	// a wrong reality key, and the right one with a wrong shared key
	_, pub, _ := tlscarrier.RealityKeygen()
	w := *prof
	w.PublicKey = pub
	if _, err := dial(&w, secret, addr); !errors.Is(err, tlscarrier.ErrRealityCert) {
		t.Errorf("wrong key: %v", err)
	}
	if x, err := dial(prof, bytes.Repeat([]byte{8}, 32), addr); err == nil {
		x.Close()
		t.Error("a wrong shared key got in")
	}
	// the recorded first bytes again: nobody is parked by them
	r, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	r.Write(<-sent)
	r.SetReadDeadline(time.Now().Add(time.Second))
	io.Copy(io.Discard, r)
	r.Close()
	if x, err := hub.Take(ctx, "127.0.0.1", "127.0.0.1", 300*time.Millisecond); err == nil {
		x.Close()
		t.Error("a stranger's connection is parked")
	}
}

// A listener that has just started knows no path: that is no reason to close
// the links Iran dialed to the one before it.
func TestL99Unheard(t *testing.T) {
	x := &directExit{born: time.Now()}
	hub := engine.NewDirectHub(t.Logf)
	p := engine.LBPath{Local: "198.51.100.7", Remote: "192.0.2.1"}
	if !x.unheard(hub, p) || x.unheard(nil, p) {
		t.Fatal("a fresh listener judges, or one that is off does not")
	}
	if x.born = time.Now().Add(-directRelearn); x.unheard(hub, p) {
		t.Fatal("a path Iran left is never judged")
	}
}
