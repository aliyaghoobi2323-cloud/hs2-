// Package tou carries the TCP of chosen load-balancer paths inside encrypted
// UDP ("TCP over UDP"), for routes that lose far more TCP than UDP. It is a
// point-to-point carrier between two hosts: a TUN with one inner address on
// each side, and only the TCP of the hs2 port between exactly those two
// addresses goes through. hs2's own TLS (certificate, domain, key proof) runs
// inside it unchanged. It runs in its own process (`hs2 tou run -c FILE`), so
// a restart or zero-downtime upgrade of hs2 does not touch it. Without that
// command nothing here runs.
package tou

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Config is the file `hs2 tou run -c` reads.
type Config struct {
	// The key, one of: the hs2 config whose shared_key to use, a file with the
	// hex key, or the hex key itself. Never logged.
	HS2Config string `json:"hs2_config,omitempty"`
	KeyFile   string `json:"shared_key_file,omitempty"`
	SharedKey string `json:"shared_key,omitempty"`

	StatusDir string       `json:"status_dir,omitempty"` // default /run/hs2-tou: one NAME.json per path
	Paths     []PathConfig `json:"paths"`
}

// PathConfig is one carrier.
type PathConfig struct {
	Name       string   `json:"name"`                // status file name
	Tun        string   `json:"tun"`                 // interface, "tou..." (an old one of that name is replaced)
	Initiate   bool     `json:"initiate"`            // exactly one side: Kharej in a reverse path, Iran in a direct one
	Proto      string   `json:"proto,omitempty"`     // "" is UDP; "gre": IP protocol 47, the ports are ignored (gre_linux.go)
	Local      string   `json:"local"`               // outer ip:port to bind
	Remote     string   `json:"remote"`              // outer ip:port of the other side (its port is learned when it differs)
	InnerLocal string   `json:"inner_local"`         // inner IPv4 of this side
	InnerPeer  string   `json:"inner_peer"`          // inner IPv4 of the other side
	Ports      []uint16 `json:"ports"`               // TCP ports hs2 listens on
	Serve      bool     `json:"serve"`               // hs2 listens on this side (exactly one side)
	OuterMTU   int      `json:"outer_mtu,omitempty"` // largest outer IP packet, default 1500; never fragmented
	RateMbit   int      `json:"rate_mbit,omitempty"` // optional outer send rate cap; 0 (default) = no cap
	QueueMs    int      `json:"queue_ms,omitempty"`  // with a cap: longest send queue at that rate, default 20
	MaxSkewSec int      `json:"max_skew_sec,omitempty"`
	DownMs     int      `json:"down_ms,omitempty"` // no pong for this long: down (default 4000)

	// AltPorts (UDP, ports.go): other ports of the side that does not initiate,
	// on the same address as its first one (local there, remote on the other side).
	AltPorts []uint16 `json:"alt_ports,omitempty"`

	// UpVia (proto gre, split.go): the other addresses of the initiating side.
	// That side may send from them, the other one takes its packets from them.
	UpVia []string `json:"up_via,omitempty"`
	// UpTo: the other side's address of the other kind (IPv6 for an IPv4 pair),
	// for those of up_via that are of that kind.
	UpTo string `json:"up_to,omitempty"`

	upVia          []From
	upTo           netip.Addr
	local, remote  netip.AddrPort
	inLoc, inPeer  netip.Addr
	innerMTU       int
	maxSkew        time.Duration
	downAfter      time.Duration
	outerIPUDPSize int
}

// AutoInner is where the load balancer takes inner addresses from: the
// benchmark range (RFC 2544), used neither on the internet nor in local nets.
var AutoInner = netip.MustParsePrefix("198.18.0.0/15")

// outerKey: paths on one local ip:port share its socket; what tells them
// apart is the remote address, and the inner pair their keys are bound to.
func (p *PathConfig) outerKey() string {
	if p.local.Port() == 0 {
		return "tun " + p.Tun + " socket"
	}
	return "local " + p.local.String() + " with inner pair " + p.inLoc.String() + " " + p.inPeer.String()
}

const (
	defStatusDir = "/run/hs2-tou"
	defQueueMs   = 20
	minInnerMTU  = 576
)

var nameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// LoadConfig reads and checks a config file and returns it with the key.
func LoadConfig(file string) (*Config, []byte, error) {
	b, err := os.ReadFile(file)
	if err != nil {
		return nil, nil, err
	}
	c, err := parseConfig(b)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	key, err := c.key(filepath.Dir(file))
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", file, err)
	}
	return c, key, nil
}

func parseConfig(b []byte) (*Config, error) {
	var c Config
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(&c); err != nil {
		return nil, err
	}
	if c.StatusDir == "" {
		c.StatusDir = defStatusDir
	}
	if len(c.Paths) == 0 {
		return nil, errors.New("no paths")
	}
	seen := map[string]bool{}
	for i := range c.Paths {
		p := &c.Paths[i]
		if err := p.check(); err != nil {
			return nil, fmt.Errorf("path %d (%q): %w", i+1, p.Name, err)
		}
		for _, k := range []string{"name " + p.Name, "tun " + p.Tun, "inner address " + p.inLoc.String(), "inner address " + p.inPeer.String(), p.outerKey()} {
			if seen[k] {
				return nil, fmt.Errorf("path %d (%q): %s is used twice", i+1, p.Name, k)
			}
			seen[k] = true
		}
	}
	return &c, nil
}

func (p *PathConfig) check() (err error) {
	if !nameRE.MatchString(p.Name) {
		return errors.New("name: letters, digits, - and _ only, at most 32")
	}
	// the TUN code removes a leftover interface of this name: never let the
	// config name a real one
	if !strings.HasPrefix(p.Tun, "tou") || len(p.Tun) > 15 || !nameRE.MatchString(p.Tun) {
		return errors.New(`tun: must start with "tou", at most 15 characters`)
	}
	if p.local, err = netip.ParseAddrPort(p.Local); err != nil {
		return fmt.Errorf("local: %w", err)
	}
	if p.remote, err = netip.ParseAddrPort(p.Remote); err != nil {
		return fmt.Errorf("remote: %w", err)
	}
	p.local = netip.AddrPortFrom(p.local.Addr().Unmap(), p.local.Port())
	p.remote = netip.AddrPortFrom(p.remote.Addr().Unmap(), p.remote.Port())
	switch p.Proto {
	case "":
	case protoGRE:
		if p.local.Addr().IsUnspecified() || p.remote.Addr().IsUnspecified() {
			return errors.New("proto gre: local and remote must be addresses of these servers")
		}
		p.local, p.remote = netip.AddrPortFrom(p.local.Addr(), 0), netip.AddrPortFrom(p.remote.Addr(), 0)
	default:
		return fmt.Errorf("proto %q: must be gre or left out", p.Proto)
	}
	// the initiating side may take any port of its own (0), the other side then
	// learns it (its remote port may be 0)
	if p.Proto == "" && (p.local.Port() == 0 && !p.Initiate || p.remote.Port() == 0 && p.Initiate || p.remote.Addr().IsUnspecified()) {
		return errors.New("local and remote need a port, remote an address")
	}
	if p.local.Addr().Is4() != p.remote.Addr().Is4() {
		return errors.New("local and remote must both be IPv4 or both IPv6")
	}
	if err = p.checkPorts(); err != nil {
		return err
	}
	if len(p.UpVia) > 0 && p.Proto != protoGRE || len(p.UpVia) >= maxWays {
		return fmt.Errorf("up_via: with proto gre only, at most %d", maxWays-1)
	}
	own := p.remote.Addr()
	if p.Initiate {
		own = p.local.Addr()
	}
	p.upVia = nil
	for _, s := range p.UpVia {
		a, err := parseFrom(s)
		if err != nil {
			return fmt.Errorf("up_via: %q is no address and no way", s)
		}
		if a.A.IsValid() && a.A.Is4() != own.Is4() && p.UpTo == "" || a.A == own || slices.Contains(p.upVia, a) {
			continue
		}
		p.upVia = append(p.upVia, a)
	}
	p.upTo = netip.Addr{}
	if p.UpTo != "" {
		a, err := parseFrom(p.UpTo)
		if err != nil || !a.A.IsValid() || a.A.Is4() == own.Is4() {
			return errors.New("up_to: an address of the other kind than local and remote")
		}
		p.upTo = a.A
	}
	if p.inLoc, err = netip.ParseAddr(p.InnerLocal); err != nil {
		return fmt.Errorf("inner_local: %w", err)
	}
	if p.inPeer, err = netip.ParseAddr(p.InnerPeer); err != nil {
		return fmt.Errorf("inner_peer: %w", err)
	}
	for _, a := range []netip.Addr{p.inLoc, p.inPeer} {
		if !a.Is4() || !a.IsPrivate() && !AutoInner.Contains(a) {
			return errors.New("inner addresses must be private IPv4 addresses (or in 198.18.0.0/15)")
		}
	}
	if p.inLoc == p.inPeer {
		return errors.New("inner_local and inner_peer are the same")
	}
	if len(p.Ports) == 0 || slices.Contains(p.Ports, 0) {
		return errors.New("ports: the TCP port(s) hs2 listens on")
	}
	if p.OuterMTU == 0 {
		p.OuterMTU = 1500
	}
	p.outerIPUDPSize = 28
	if p.remote.Addr().Is6() {
		p.outerIPUDPSize = 48
	}
	if p.Proto == protoGRE {
		p.outerIPUDPSize += greLen - 8 // no UDP header
	}
	p.innerMTU = p.OuterMTU - p.outerIPUDPSize - overhead
	if p.innerMTU < minInnerMTU || p.OuterMTU > 1500 {
		return fmt.Errorf("outer_mtu: %d to 1500", minInnerMTU+overhead+p.outerIPUDPSize)
	}
	if p.RateMbit < 0 || p.RateMbit > 100000 {
		return errors.New("rate_mbit: 1 to 100000, or 0 for no cap")
	}
	if p.QueueMs == 0 {
		p.QueueMs = defQueueMs
	}
	if p.QueueMs < 1 || p.QueueMs > 1000 {
		return errors.New("queue_ms: 1 to 1000")
	}
	if p.MaxSkewSec == 0 {
		p.MaxSkewSec = 300
	}
	if p.DownMs == 0 {
		p.DownMs = 4000
	}
	if p.MaxSkewSec < 1 || p.DownMs < 1000 || p.DownMs > 60000 {
		return errors.New("max_skew_sec: at least 1; down_ms: 1000 to 60000")
	}
	p.maxSkew = time.Duration(p.MaxSkewSec) * time.Second
	p.downAfter = time.Duration(p.DownMs) * time.Millisecond
	return nil
}

// key reads the shared key. Its errors never quote what was read.
func (c *Config) key(dir string) ([]byte, error) {
	n := 0
	for _, s := range []string{c.HS2Config, c.KeyFile, c.SharedKey} {
		if s != "" {
			n++
		}
	}
	if n != 1 {
		return nil, errors.New("set exactly one of hs2_config, shared_key_file, shared_key")
	}
	h := c.SharedKey
	c.SharedKey = ""
	at := func(f string) string {
		if filepath.IsAbs(f) {
			return f
		}
		return filepath.Join(dir, f)
	}
	switch {
	case c.KeyFile != "":
		b, err := os.ReadFile(at(c.KeyFile))
		if err != nil {
			return nil, fmt.Errorf("shared_key_file: %w", err)
		}
		h = strings.TrimSpace(string(b))
	case c.HS2Config != "":
		b, err := os.ReadFile(at(c.HS2Config))
		if err != nil {
			return nil, fmt.Errorf("hs2_config: %w", err)
		}
		var f struct {
			SharedKey string `json:"shared_key"`
		}
		if json.Unmarshal(b, &f) != nil || f.SharedKey == "" {
			return nil, errors.New("hs2_config: no shared_key in that file")
		}
		h = f.SharedKey
	}
	k, err := hex.DecodeString(h)
	if err != nil || len(k) < 16 {
		return nil, errors.New("the shared key must be hex, at least 32 digits")
	}
	return k, nil
}

// newKey: the hs2 config or key file that c names holds another key than have
// (a new connection code). An unreadable one is no news.
func (c *Config) newKey(file string, have []byte) bool {
	if c == nil || c.HS2Config == "" && c.KeyFile == "" {
		return false
	}
	x := *c
	k, err := x.key(filepath.Dir(file))
	return err == nil && !bytes.Equal(k, have)
}
