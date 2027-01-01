package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

func l90Setup(t *testing.T) (fileConfig, string) {
	t.Helper()
	oc, or, ol := configPath, statusRunDir, curLB()
	dir := t.TempDir()
	configPath, statusRunDir = filepath.Join(dir, "kh.json"), filepath.Join(dir, "run")
	os.MkdirAll(statusRunDir, 0o700)
	t.Cleanup(func() {
		configPath, statusRunDir = oc, or
		lbRunMu.Lock()
		lbRun = ol
		lbRunMu.Unlock()
	})
	return fileConfig{Mode: "listen", Reverse: true, Carrier: "mtcp", Addr: "10.1.0.1:443", BindLocalIP: "10.9.0.1",
		LB: &lbConfig{Enabled: true, Iran: []lbIP{{IP: "10.1.0.1", Weight: 100}}}}, peerListPath(configPath)
}

func l90Remotes(ps []engine.LBPath) string {
	var s []string
	for _, p := range ps {
		s = append(s, p.Remote)
	}
	return strings.Join(s, " ")
}

func l90Run(t *testing.T, fc fileConfig) *lbRuntime {
	t.Helper()
	setupLB(fc, newLB(fc, t.Logf), nil, t.Logf)
	return curLB()
}

func l90Source(rt *lbRuntime) (string, string) {
	lbRunMu.Lock()
	lbRun = rt
	lbRunMu.Unlock()
	var s []string
	for _, p := range rt.lb.Stats() {
		_, r, _ := strings.Cut(p.Path, ">")
		s = append(s, r)
	}
	return lbStatusNow().Source, strings.Join(s, " ")
}

func TestL90PeerList(t *testing.T) {
	fc, path := l90Setup(t)
	_, key, err := tlscarrier.RealityKeygen()
	if err != nil {
		t.Fatal(err)
	}
	pub := &tlscarrier.FrontProfile{Kind: "reality", PublicKey: key, ServerNames: []string{"a.test"}, ShortIDs: []string{"a1"}}
	adv := []engine.LBAdvertIP{{IP: "10.1.0.1", Weight: 50}, {IP: "10.1.0.2", Weight: 30, Front: pub}, {IP: "10.1.0.3", Weight: 20}}

	rt := l90Run(t, fc)
	if s, ips := l90Source(rt); s != "local" || ips != "10.1.0.1" {
		t.Fatalf("no file: %s %s", s, ips)
	}
	rt.applyAdvert(adv)
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi, err)
	}

	// the next start dials the whole list; a reality front as "both"
	ps := rememberedPaths(fc, t.Logf)
	if l90Remotes(ps) != "10.1.0.1 10.1.0.2 10.1.0.3" || !ps[0].Primary || ps[1].Weight != 30000 || ps[1].Front.NormKind() != tlscarrier.FrontBoth || ps[1].Source != "remembered" {
		t.Fatalf("remembered: %+v", ps)
	}
	rt = l90Run(t, fc)
	if s, ips := l90Source(rt); s != "remembered" || ips != "10.1.0.1 10.1.0.2 10.1.0.3" {
		t.Fatalf("start: %s %s", s, ips)
	}
	// the live announcement wins, and the removed address is gone, on disk too
	rt.applyAdvert([]engine.LBAdvertIP{{IP: "10.1.0.1", Weight: 50}, {IP: "10.1.0.3", Weight: 50}})
	if s, ips := l90Source(rt); s != "advert" || ips != "10.1.0.1 10.1.0.3" {
		t.Fatalf("announced: %s %s", s, ips)
	}
	if got := l90Remotes(rememberedPaths(fc, t.Logf)); got != "10.1.0.1 10.1.0.3" {
		t.Fatalf("after the removal: %s", got)
	}

	// the other server announces nothing any more: back to the local list
	rt = l90Run(t, fc)
	rt.forgetPeer()
	if s, ips := l90Source(rt); s != "local" || ips != "10.1.0.1" {
		t.Fatalf("forgotten: %s %s", s, ips)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file still there: %v", err)
	}
}

func TestL90BadFile(t *testing.T) {
	fc, path := l90Setup(t)
	now := time.Now().Unix()
	ok := peerList{Ver: 1, Peer: fc.Addr, Saved: now, Addrs: []engine.LBAdvertIP{{IP: "10.1.0.1", Weight: 50}, {IP: "10.1.0.2", Weight: 50}}}
	put := func(l peerList) string { b, _ := json.Marshal(l); return string(b) }
	if os.WriteFile(path, []byte(put(ok)), 0o600); l90Remotes(rememberedPaths(fc, t.Logf)) != "10.1.0.1 10.1.0.2" {
		t.Fatal("good file not used")
	}
	old, other, ver, sum := ok, ok, ok, ok
	old.Saved -= 8 * 86400
	other.Peer = "10.7.0.1:443"
	ver.Ver = 2
	sum.Addrs = ok.Addrs[:1]
	front := ok
	front.Addrs = []engine.LBAdvertIP{ok.Addrs[0], {IP: "10.1.0.2", Weight: 50, Front: &tlscarrier.FrontProfile{Kind: "reality", PublicKey: "pk", ServerNames: []string{"a.test"}}}}
	for n, s := range map[string]string{"empty": "", "cut": put(ok)[:40], "old": put(old), "other peer": put(other), "version": put(ver),
		"weights": put(sum), "front key": put(front), "long": put(ok) + strings.Repeat(" ", peerListMaxLen)} {
		os.WriteFile(path, []byte(s), 0o600)
		if ps := rememberedPaths(fc, t.Logf); ps != nil {
			t.Errorf("%s: used: %v", n, ps)
		}
	}
	os.WriteFile(path, []byte(put(ok)), 0o600)
	defer func(v bool) { peerListOn = v }(peerListOn)
	peerListOn = false
	if rememberedPaths(fc, t.Logf) != nil {
		t.Error("HS2_L90_PEERLIST=0 ignored")
	}
}

// A path only Iran dials is left out until the announcement is here.
func TestL90DirectPath(t *testing.T) {
	fc, _ := l90Setup(t)
	l := &peerList{Ver: 1, Peer: fc.Addr, Saved: time.Now().Unix(), Addrs: []engine.LBAdvertIP{{IP: "10.1.0.1", Weight: 40}, {IP: "10.1.0.2", Weight: 30}, {IP: "10.1.0.3", Weight: 30}},
		Direct: map[string]bool{"10.9.0.1>10.1.0.2": true}}
	ps, err := l.paths(fc, nil)
	if err != nil || l90Remotes(ps) != "10.1.0.1 10.1.0.3" {
		t.Fatalf("%v %v", ps, err)
	}
	fc.BindLocalIP = ""
	if ps, err = l.paths(fc, nil); err != nil || l90Remotes(ps) != "10.1.0.1 10.1.0.3" {
		t.Fatalf("default route: %v %v", ps, err)
	}
}

// The first start of this version finds the list in the old one's status file.
func TestL90StatusFallback(t *testing.T) {
	fc, _ := l90Setup(t)
	s := liveStatus{Endpoint: endpointLabel(fc), Updated: time.Now().Unix(),
		LBPaths:  []engine.LBPathView{{Local: "10.9.0.1", Remote: "10.1.0.3", Dir: engine.DirDirect}},
		lbStatus: lbStatus{Source: "advert", PeerList: []engine.LBAdvertIP{{IP: "10.1.0.1", Weight: 50}, {IP: "10.1.0.2", Weight: 25}, {IP: "10.1.0.3", Weight: 25}}}}
	put := func() { b, _ := json.Marshal(s); os.WriteFile(statusPath(configPath), b, 0o600) }
	put()
	if got := l90Remotes(rememberedPaths(fc, t.Logf)); got != "10.1.0.1 10.1.0.2" {
		t.Fatalf("got %q", got)
	}
	s.Updated -= 3600
	put()
	if rememberedPaths(fc, t.Logf) != nil {
		t.Fatal("old status used")
	}
	s.Updated, s.Endpoint = time.Now().Unix(), "connects to 10.7.0.1:443"
	put()
	if rememberedPaths(fc, t.Logf) != nil {
		t.Fatal("another peer's status used")
	}
}
