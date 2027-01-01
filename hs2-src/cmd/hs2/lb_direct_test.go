package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
)

func dirTestIran() fileConfig {
	return fileConfig{Mode: "dial", Reverse: true, Carrier: "l3mtcp", Addr: "192.0.2.1:2082", LB: &lbConfig{Enabled: true, Mode: "auto",
		Iran: []lbIP{{IP: "192.0.2.1", Weight: 50}, {IP: "2001:db8::1", Weight: 50}}, Kharej: []lbIP{}}}
}

func TestL689Validate(t *testing.T) {
	fc := dirTestIran()
	if err := validateLB(fc); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ dir, host, want string }{
		{"direct", "k.example.com", ""}, {"auto", "k.example.com:443", ""}, {"reverse", "", ""}, {"direct", "k1.example.com,k2.example.com:443", ""}, {"direct", "k1.example.com,,", "a domain is needed"},
		{"direct", "", ""}, {"auto", "198.51.100.7", ""}, {"split", "[2001:db8::7]:443, 198.51.100.7", ""}, {"auto", "0.0.0.0", "is not a usable address"}, // l99: for a listener with the reality front
		{"direct", "k_x.example.com", "is not a domain"}, {"direct", "k.example.com:0", "port"}, {"sideways", "", "must be"},
	} {
		fc.LB.Iran[1].Dir, fc.LB.Iran[1].DirectHost = c.dir, c.host
		err := validateLB(fc)
		if (c.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s %q: %v, want %q", c.dir, c.host, err, c.want)
		}
	}
	kh := fileConfig{Mode: "listen", Reverse: true, Carrier: "l3mtcp", Addr: "192.0.2.1:2082", LB: &lbConfig{Enabled: true,
		Iran: []lbIP{{IP: "192.0.2.1", Weight: 100}}, Direct: &lbDirectListen{CertFile: "c", KeyFile: "k"}}}
	if err := validateLB(kh); err != nil {
		t.Error(err)
	}
	kh.LB.Direct.KeyFile = ""
	if validateLB(kh) == nil {
		t.Error("a listener without a key passed")
	}
}

func TestL689Targets(t *testing.T) {
	fc := dirTestIran()
	fc.LB.Iran[0].Dir, fc.LB.Iran[0].DirectHost = "direct", "k.example.com"
	fc.LB.Iran[1].Dir, fc.LB.Iran[1].DirectHost = "auto", "K.example.com.:2083"
	fail := make(chan bool, 1)
	fail <- false
	r := &directResolver{m: map[string]*directAnswer{}, logf: t.Logf, look: func(context.Context, string) ([]netip.Addr, error) {
		f := <-fail
		fail <- f
		if f {
			return nil, errors.New("no DNS")
		}
		return []netip.Addr{netip.MustParseAddr("198.51.100.7"), netip.MustParseAddr("198.51.100.8"), netip.MustParseAddr("2001:db8::7")}, nil
	}}
	var got []engine.DirectTarget
	for end := time.Now().Add(3 * time.Second); len(got) < 3 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		got = directTargets(fc, r)
	}
	if len(got) != 3 || got[0].Addr != "198.51.100.7:2082" || got[0].Auto || got[2].Addr != "[2001:db8::7]:2083" || !got[2].Auto || got[2].Local != "2001:db8::1" || got[2].Host != "k.example.com" {
		t.Fatalf("%+v", got)
	}
	<-fail
	fail <- true
	r.mu.Lock()
	r.m["k.example.com"].at = time.Time{}
	r.mu.Unlock()
	directTargets(fc, r)
	time.Sleep(50 * time.Millisecond)
	if g := directTargets(fc, r); len(g) != 3 {
		t.Fatalf("a failed lookup dropped the known addresses: %+v", g)
	}
}

func TestL689SetDir(t *testing.T) {
	fc := dirTestIran()
	l, err := setDirIP(fc, fc.LB.Iran, "2001:db8::1", "direct", "")
	if err == nil {
		t.Fatal("direct without a domain passed")
	}
	if l, err = setDirIP(fc, fc.LB.Iran, "192.0.2.1", "direct", "k.example.com"); err != nil {
		t.Fatal(err)
	}
	if l, err = setDirIP(fc, l, "2001:db8:0::1", "auto", ""); err != nil || l[1].DirectHost != "k.example.com" || l[1].Dir != "auto" {
		t.Fatalf("%+v %v", l, err)
	}
	if l, err = setDirIP(fc, l, "192.0.2.1", "reverse", ""); err != nil || l[0].Dir != "" || l[0].DirectHost == "" {
		t.Fatalf("%+v %v", l, err)
	}
	b, _ := json.Marshal(dirTestIran().LB)
	if strings.Contains(string(b), "dir") {
		t.Fatalf("an unused direction is written: %s", b)
	}
}

func TestL689DirText(t *testing.T) {
	for _, c := range []struct {
		p    engine.LBPathView
		want string
	}{
		{engine.LBPathView{Dir: "reverse", Links: 3}, "reverse"},
		{engine.LBPathView{Dir: "direct", Links: 3, Direct: 3}, "direct"},
		{engine.LBPathView{Dir: "direct", Links: 3}, "direct (reverse)"},
		{engine.LBPathView{Dir: "auto", Links: 3, Direct: 3}, "auto (direct)"},
		{engine.LBPathView{Dir: "direct", Links: 4, Direct: 1}, "direct (direct 1/4)"},
		{engine.LBPathView{Links: 4}, "-"},
	} {
		if g := lbDirText(c.p); g != c.want {
			t.Errorf("%+v: %q, want %q", c.p, g, c.want)
		}
	}
}

// Each Kharej address with a domain of its own: every path gets its own name.
func TestL689TwoHosts(t *testing.T) {
	fc := dirTestIran()
	fc.LB.Iran[0].Dir, fc.LB.Iran[0].DirectHost = "direct", "k1.example.com, k2.example.com:443"
	r := &directResolver{m: map[string]*directAnswer{}, logf: t.Logf, look: func(_ context.Context, h string) ([]netip.Addr, error) {
		if h == "k1.example.com" {
			return []netip.Addr{netip.MustParseAddr("198.51.100.7")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("198.51.100.8"), netip.MustParseAddr("198.51.100.7")}, nil
	}}
	var got []engine.DirectTarget
	for end := time.Now().Add(3 * time.Second); len(got) < 2 && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		got = directTargets(fc, r)
	}
	time.Sleep(20 * time.Millisecond)
	got = directTargets(fc, r)
	if len(got) != 2 || got[0].Host != "k1.example.com" || got[0].Addr != "198.51.100.7:2082" || got[1].Host != "k2.example.com" || got[1].Addr != "198.51.100.8:443" {
		t.Fatalf("%+v", got)
	}
}

func TestDirsFile(t *testing.T) {
	old := configPath
	defer func() { configPath = old }()
	configPath = t.TempDir() + "/k.json"
	f := dirsPath()
	os.MkdirAll(filepath.Dir(f), 0o755)
	defer os.Remove(f)
	now := time.Now()
	x := &directExit{}
	x.saveDirs(map[string]bool{"k>i": true}, map[string]string{"k>j": "split"}, now)
	if d, w := loadDirs(now.Add(time.Minute)); !d["k>i"] || w["k>j"] != "split" {
		t.Fatal("not read back")
	}
	if d, w := loadDirs(now.Add(3 * time.Minute)); d != nil || w != nil {
		t.Fatal("an old file is believed")
	}
	x.saveDirs(map[string]bool{"k>i": false}, nil, now) // a change is written at once
	if d, w := loadDirs(now); d["k>i"] || len(w) != 0 {
		t.Fatal("stale")
	}
}
