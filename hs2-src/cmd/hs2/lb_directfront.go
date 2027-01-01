package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"net"
	"net/netip"
	"os"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
)

// l99: the direct listener (lb_direct.go) with the REALITY front, so that the
// paths Iran dials need no domain and no certificate. Kharej's lb section:
//
//	"direct": {"port": 2083, "front": {"kind": "reality", "target": "www.site.com:443",
//	           "server_names": ["www.site.com"], "private_key": "…", "short_ids": ["…"]}}
//
// It is the front of tlscarrier/reality.go, unchanged, with a key pair of its
// own: made by Kharej, of which the private half never leaves its config. Iran
// needs the public half, the short id, the server name, the port and Kharej's
// addresses. They come with the carrier block of the lb exchange (TouBlock.Direct),
// over a link both sides have authenticated with the shared key, and are kept in
// <config>.direct-front.json, so that a restart of Iran needs no reverse link
// first. Where no reverse link can come up at all, `hs2 lb direct-code` on
// Kharej prints the command that writes the same file on Iran.
//
// direct_host is then a plain address, a domain, or absent: every address
// Kharej said.

const (
	directFrontVer    = 1
	directCodePrefix  = "hs2df1."
	directToldReality = "reality" // TouBlock.Fall's host of such a listener: not a domain, so an older Iran passes over it
	directSayIPs      = 16
	directRealityIPs  = 8 // Kharej addresses dialed from one Iran address
)

func (d *lbDirectListen) reality() bool {
	return d != nil && d.Front.NormKind() == tlscarrier.FrontReality
}

// validateDirectListen checks Kharej's lb.direct.
func validateDirectListen(d *lbDirectListen) error {
	switch k := d.Front.NormKind(); k {
	case tlscarrier.FrontTLS:
		if d.CertFile == "" || d.KeyFile == "" {
			return errors.New(`"lb.direct": "cert_file" and "key_file" are needed (the certificate of the domain Iran dials), or the reality front (hs2 lb direct-listen --front reality --site HOST)`)
		}
	case tlscarrier.FrontReality:
		if d.CertFile != "" || d.KeyFile != "" {
			return errors.New(`"lb.direct": a certificate and the reality front exclude each other`)
		}
		if err := d.Front.Validate(); err != nil {
			return fmt.Errorf(`"lb.direct": %v`, err)
		}
		if d.Front.PrivateKey == "" {
			return errors.New(`"lb.direct": the reality front needs "private_key" here (hs2 lb direct-listen makes it)`)
		}
		if err := validateRealityTarget(d.Front); err != nil {
			return fmt.Errorf(`"lb.direct": %v`, err)
		}
	default:
		return fmt.Errorf(`"lb.direct": front %q: "tls" or "reality"`, k)
	}
	if d.Port < 0 || d.Port > 65535 {
		return fmt.Errorf(`"lb.direct": port %d is not 1..65535`, d.Port)
	}
	return nil
}

// ---- Kharej says ---------------------------------------------------------------

// directSay is what Kharej tells Iran of its direct listener; nil: none. lb
// nil: the addresses of the config only.
func directSay(cfg fileConfig, lb *engine.LB) *engine.DirectSay {
	if !lbOn(cfg) || cfg.LB.Direct == nil {
		return nil
	}
	d := cfg.LB.Direct
	s := &engine.DirectSay{Port: d.Port, Front: &tlscarrier.FrontProfile{Kind: tlscarrier.FrontTLS}}
	if s.Port == 0 {
		s.Port = lbTunnelPort(cfg)
	}
	if !d.reality() {
		return s // Iran forgets a key it remembers
	}
	s.Front = publicFront(d.Front)
	seen := map[string]bool{}
	add := func(ip string) {
		if a, err := netip.ParseAddr(ip); err == nil && !a.IsUnspecified() && len(s.IPs) < directSayIPs && !seen[a.Unmap().String()] {
			seen[a.Unmap().String()] = true
			s.IPs = append(s.IPs, a.Unmap().String())
		}
	}
	if lb != nil {
		for _, p := range lb.Paths() {
			switch {
			case p.Gone:
			case p.Local == "" || p.Local == "*":
				add(sourceTo(p.Addr))
			default:
				add(p.Local)
			}
		}
	}
	if len(s.IPs) == 0 {
		for _, e := range cfg.LB.Kharej {
			add(e.IP)
		}
		add(cfg.BindLocalIP)
		if len(s.IPs) == 0 {
			add(sourceTo(cfg.Addr))
		}
	}
	return s
}

// sourceTo is the address the kernel sends from to addr (nothing is sent).
func sourceTo(addr string) string {
	c, err := net.Dial("udp", addr)
	if err != nil {
		return ""
	}
	defer c.Close()
	if a, ok := c.LocalAddr().(*net.UDPAddr); ok {
		return a.IP.String()
	}
	return ""
}

// directRealityAcceptor is the listener's front.
func directRealityAcceptor(fc fileConfig, d lbDirectListen, key []byte, logf func(string, ...any)) (*tlscarrier.RealityServer, error) {
	syncPeerExempt(lbCur(fc), logf)
	return tlscarrier.NewRealityServer(d.Front, &tlscarrier.Server{SharedKey: key, Logf: logf})
}

// ---- Iran remembers --------------------------------------------------------------

type directFrontFile struct {
	Ver    int    `json:"ver"`
	Peer   string `json:"peer"`
	Source string `json:"source,omitempty"` // announcement | pin
	engine.DirectSay
}

func directFrontPath(cfgPath string) string {
	if cfgPath == "" {
		return ""
	}
	return strings.TrimSuffix(cfgPath, ".json") + ".direct-front.json"
}

// cleanDirectSay checks what the other side (or a code) says; only the public
// parts of the profile remain.
func cleanDirectSay(s *engine.DirectSay) (*engine.DirectSay, error) {
	if s == nil || s.Port < 1 || s.Port > 65535 {
		return nil, errors.New("direct listener: no port")
	}
	out := &engine.DirectSay{Port: s.Port}
	switch s.Front.NormKind() {
	case tlscarrier.FrontTLS:
		out.Front = &tlscarrier.FrontProfile{Kind: tlscarrier.FrontTLS}
		return out, nil
	case tlscarrier.FrontReality:
	default:
		return nil, fmt.Errorf("direct listener: front %q is not known here", s.Front.NormKind())
	}
	out.Front = publicFront(s.Front)
	if out.Front.PublicKey == "" {
		return nil, errors.New("direct listener: no public key")
	}
	if err := out.Front.Validate(); err != nil {
		return nil, fmt.Errorf("direct listener: %v", err)
	}
	for _, ip := range s.IPs {
		if a, err := netip.ParseAddr(ip); err == nil && !a.IsUnspecified() && len(out.IPs) < directSayIPs {
			out.IPs = append(out.IPs, a.Unmap().String())
		}
	}
	return out, nil
}

// saveDirectFront keeps what Kharej said beside the config (0600).
func saveDirectFront(cfgPath, peer, source string, s *engine.DirectSay) error {
	f := directFrontPath(cfgPath)
	c, err := cleanDirectSay(s)
	if f == "" || err != nil {
		return err
	}
	if old := readDirectFront(f, peer); reflect.DeepEqual(old, c) {
		return nil
	}
	b, err := json.MarshalIndent(directFrontFile{directFrontVer, peer, source, *c}, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(f, append(b, '\n'))
}

func readDirectFront(file, peer string) *engine.DirectSay {
	b, err := os.ReadFile(file)
	var x directFrontFile
	if err != nil || json.Unmarshal(b, &x) != nil || x.Ver != directFrontVer || x.Peer != peer {
		return nil
	}
	s, err := cleanDirectSay(&x.DirectSay)
	if err != nil {
		return nil
	}
	return s
}

// directFronts is the file in memory, read again when it changed. The profile's
// pointer stays the same while its content does: it is part of a parked
// connection's identity (engine.DirectTarget).
type directFronts struct {
	mu   sync.Mutex
	file string
	mod  time.Time
	size int64
	cur  *engine.DirectSay
}

var curDirectFront directFronts

func (d *directFronts) get(cfgPath, peer string) *engine.DirectSay {
	f := directFrontPath(cfgPath)
	if f == "" {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	st, err := os.Stat(f)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			d.file, d.cur = "", nil
		}
		return d.cur
	}
	if f == d.file && st.ModTime().Equal(d.mod) && st.Size() == d.size {
		return d.cur
	}
	d.file, d.mod, d.size = f, st.ModTime(), st.Size()
	s := readDirectFront(f, peer)
	if s != nil && d.cur != nil && reflect.DeepEqual(s.Front, d.cur.Front) {
		s.Front = d.cur.Front
	}
	d.cur = s
	return s
}

// knownReality is what this Iran side knows of a Kharej listener with the
// reality front; nil: none, or one with a certificate.
func knownReality(fc fileConfig) *engine.DirectSay {
	return realityOnly(curDirectFront.get(configPath, lbPeerKey(fc)))
}

func realityOnly(s *engine.DirectSay) *engine.DirectSay {
	if s == nil || s.Front.NormKind() != tlscarrier.FrontReality {
		return nil
	}
	return s
}

// gotDirect keeps what came with the lb exchange.
func (m *touMgr) gotDirect(cfg fileConfig, s *engine.DirectSay) {
	if s == nil { // an older Kharej, or its listener is off: nothing else is known
		return
	}
	if err := saveDirectFront(configPath, lbPeerKey(cfg), "announcement", s); err != nil {
		m.logf("lb direct: what the Kharej server said of its direct listener is not kept: %v", err)
	}
}

// askDirect asks Kharej for an exchange after a failed dial: its listener may
// have changed front, key or port.
func (m *touMgr) askDirect(now time.Time) {
	if m == nil || m.adv == nil {
		return
	}
	m.mu.Lock()
	ok := now.Sub(m.directAskAt) >= directAskGap
	if ok {
		m.directAskAt = now
	}
	m.mu.Unlock()
	if ok {
		m.adv.Kick()
	}
}

const directAskGap = 10 * time.Second

// directWhy: this side's addresses whose direction cannot be used, and why.
func directWhy(cfg fileConfig, say *engine.DirectSay) map[string]string {
	out := map[string]string{}
	if !lbOn(cfg) || say != nil {
		return out
	}
	for _, e := range cfg.LB.Iran {
		d, err := engine.NormDir(e.Dir)
		a, perr := netip.ParseAddr(e.IP)
		if err != nil || perr != nil || d == engine.DirReverse {
			continue
		}
		hosts, _ := directHosts(cfg, e.DirectHost)
		named := false
		for _, h := range hosts {
			named = named || !h.ip.IsValid()
		}
		if !named {
			out[a.Unmap().String()+">kharej"] = d + ": not in use, stays reverse: no domain is set here (--host) and the Kharej server has not told of a REALITY direct listener (there: hs2 lb direct-listen --front reality --site HOST; if no link comes up: hs2 lb direct-code)"
		}
	}
	return out
}

// directFrontLine is the listener in one line of `hs2 lb status`, on either
// side ("" = nothing to say). Never a key or a short id.
func directFrontLine(fc fileConfig, say *engine.DirectSay) string {
	if !lbOn(fc) {
		return ""
	}
	if d := fc.LB.Direct; fc.Mode == "listen" && d != nil {
		port := d.Port
		if port == 0 {
			port = lbTunnelPort(fc)
		}
		if d.reality() {
			return fmt.Sprintf("direct listener: port %d, REALITY front, site %s (no domain or certificate needed on the Iran side)", port, d.Front.Target)
		}
		return fmt.Sprintf("direct listener: port %d, certificate", port)
	}
	if fc.Mode != "dial" || realityOnly(say) == nil {
		return ""
	}
	return fmt.Sprintf("Kharej's direct listener: port %d, REALITY front as %s, addresses %s", say.Port, strings.Join(say.Front.ServerNames, ","), strings.Join(say.IPs, ", "))
}

// ---- commands ----------------------------------------------------------------------

func directCode(s *engine.DirectSay) string {
	b, _ := json.Marshal(s)
	return directCodePrefix + base64.RawURLEncoding.EncodeToString(b)
}

func parseDirectCode(c string) (*engine.DirectSay, error) {
	c = strings.TrimSpace(c)
	b, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(c, directCodePrefix))
	var s engine.DirectSay
	if !strings.HasPrefix(c, directCodePrefix) || err != nil || json.Unmarshal(b, &s) != nil {
		return nil, errors.New("not a direct-listener code (hs2 lb direct-code on the Kharej server prints it)")
	}
	return cleanDirectSay(&s)
}

// lbDirectCodeCmd: `hs2 lb direct-code -u U` prints the code on Kharej, and
// `hs2 lb direct-code -u U CODE` takes it on Iran. The code holds no secret of
// the tunnel: it gets a stranger as far as the shared key's proof, no further.
func lbDirectCodeCmd(args []string) int {
	fs := flag.NewFlagSet("lb direct-code", flag.ExitOnError)
	unit := unitFlag(fs, "hs2", "tunnel")
	lang := langFlag(fs)
	pos := parseInterleaved(fs, args)
	setLang(*lang)
	path, fc, _ := loadUnit(*unit)
	if fc.Mode == "listen" && len(pos) == 0 {
		s := directSay(fc, nil)
		if s == nil {
			fmt.Println("ERROR: this server has no direct listener (hs2 lb direct-listen)")
			return 1
		}
		fmt.Printf("hs2 lb direct-code -u %s %s\n", cleanUnit(*unit), directCode(s))
		return 0
	}
	if fc.Mode != "dial" || len(pos) != 1 {
		fmt.Println("usage: hs2 lb direct-code -u U          on the Kharej server: prints the code of its direct listener\n       hs2 lb direct-code -u U CODE     on the Iran server: keeps it (only needed while no link comes up; otherwise it is learned by itself)")
		return 2
	}
	s, err := parseDirectCode(pos[0])
	if err == nil {
		err = saveDirectFront(path, lbPeerKey(fc), "pin", s)
	}
	if err != nil {
		fmt.Println("ERROR: " + err.Error())
		return 1
	}
	fmt.Printf("kept: Kharej's direct listener on port %d; the running tunnel uses it within a few seconds\n", s.Port)
	return 0
}

// directListenChange: `hs2 lb direct-listen` on the config cur.
func directListenChange(cur []byte, fc fileConfig, o directListenOpts) ([]byte, error) {
	m, err := loadConfigMap(cur)
	if err != nil || !lbOn(fc) {
		return nil, errors.New(tr("lb is off — add a local IP first", "lb خاموش است — اول یک IP محلی اضافه کنید"))
	}
	lb, _ := m["lb"].(map[string]any)
	if lb == nil {
		return nil, errors.New("no lb section")
	}
	if o.off {
		delete(lb, "direct")
		return marshalConfig(m)
	}
	d, _ := lb["direct"].(map[string]any)
	if d == nil {
		d = map[string]any{}
	}
	delete(d, "port")
	if o.port != 0 {
		d["port"] = o.port
	}
	delete(d, "cert_file")
	delete(d, "key_file")
	// a key that was made stays in the block: a later change back to reality
	// needs no new one on the Iran side
	if err := applyFrontSpec(d, frontSpec{Kind: o.front, Target: o.site, NewKey: o.newKey, ForceTarget: o.force}); err != nil {
		if o.front == tlscarrier.FrontReality && o.site == "" {
			return nil, errors.New("--front reality needs --site HOST[:443] (pick one: hs2 reality targets --side kharej)")
		}
		return nil, err
	}
	if o.front == tlscarrier.FrontTLS {
		d["cert_file"], d["key_file"] = o.cert, o.key
	}
	lb["direct"] = d
	nb, err := marshalConfig(m)
	if err != nil {
		return nil, err
	}
	var nfc fileConfig
	if err := json.Unmarshal(nb, &nfc); err != nil {
		return nil, err
	}
	return nb, validateLB(nfc)
}

type directListenOpts struct {
	off                    bool
	front, site, cert, key string
	port                   int
	newKey, force          bool
}

// checkDirectSite checks the site as `hs2 reality front` does, for a listener
// on the Kharej server.
func checkDirectSite(nb []byte, force bool) bool {
	var fc fileConfig
	if json.Unmarshal(nb, &fc) != nil || !fc.LB.Direct.reality() {
		return false
	}
	f := fc.LB.Direct.Front
	s := realitySide{Known: true, ThisListens: true, Source: "direct-listen", Carrier: fc.Carrier}
	if say := directSay(fc, nil); say != nil {
		s.ListenerIPs = say.IPs
	}
	fmt.Printf("checking the site %s ...\n", f.Target)
	r := checkSide(f.Target, f.ServerNames[0], s, geoOfIPs(s.ListenerIPs, true), true)
	printTargetCheck(os.Stdout, r)
	if !r.OK && !force {
		fmt.Println("ERROR: the site is rejected: pick another (hs2 reality targets --side kharej) or add --force-target")
		return false
	}
	return true
}

func directPortText(port int) string { return net.JoinHostPort(directToldReality, strconv.Itoa(port)) }

// checkDirectFront (doctor): the site of Kharej's direct listener answers and
// fits a listener there.
func checkDirectFront(fc fileConfig, area string, dial func(addr string) error) []finding {
	if !lbOn(fc) || !fc.LB.Direct.reality() {
		return nil
	}
	t := fc.LB.Direct.Front.Target
	do := "pick another site: hs2 reality targets --side kharej; then hs2 lb direct-listen -u U --front reality --site NEW"
	if err := dial(t); err != nil {
		return []finding{{Sev: "BAD", Area: area, What: fmt.Sprintf("direct listener: the site %s is unreachable: %v", t, err),
			Why: "strangers get a dead end instead of the real site, and links need the site up too", Do: do}}
	}
	out := []finding{{Sev: "OK", Area: area, What: fmt.Sprintf("direct listener: the site %s is reachable", t)}}
	host, _, err := net.SplitHostPort(t)
	if err != nil {
		return out
	}
	return append(out, sideFinding(realitySide{Known: true, Source: "direct-listen"}, host, t, area, do)...)
}
