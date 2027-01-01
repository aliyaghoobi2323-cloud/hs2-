// hs2 is the tunnel binary.
//
//	hs2 keygen                 -> print a fresh static keypair
//	hs2 run -c <config.json>   -> run the engine with the configured carrier
//	hs2 check -c <config.json> -> validate a config without starting anything
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/core"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/encap"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tun"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tune"
)

type fileConfig struct {
	// Role & interface
	Mode      string `json:"mode"` // "dial" or "listen"
	Iface     string `json:"iface"`
	LocalCIDR string `json:"local_cidr"`
	PeerIP    string `json:"peer_ip"`
	MTU       int    `json:"mtu"`

	// Carrier selection
	Carrier string `json:"carrier"` // reality|noise|mtcp|l3mtcp|tls|udp|auto|dgtun
	Addr    string `json:"addr"`    // dial target or listen bind

	// Datagram tun (carrier "dgtun"): the encapsulation the carrier POOL rides
	// on, and (ipx only) its IP protocol number. "" / "udp" is the default.
	Encap string `json:"encap"`
	Proto int    `json:"proto"`

	// Direction. Direct (default): the edge (iran, mode=dial) initiates the
	// connection to the exit (kharej, mode=listen). Reverse: the exit initiates
	// to the edge, so the edge LISTENS and the exit DIALS — the data path and
	// roles (edge=user ports, exit=panel) are unchanged, only who dials flips.
	Reverse bool `json:"reverse"`

	// custom tunnel IP (optional): egress/listen on a specific server IP
	BindLocalIP  string `json:"bind_local_ip"`  // iran: source IP to dial from
	UserListenIP string `json:"user_listen_ip"` // iran: IP the user ports listen on
	UDP          bool   `json:"udp"`            // also forward UDP on forward_ports
	// ACMEWebroot (iran user ports): answer ACME HTTP-01 challenges on the
	// user ports in ACMEPorts (default "80") from this directory, so certbot
	// --webroot works while the tunnel holds port 80 (acme.go). "" = off.
	ACMEWebroot string `json:"acme_webroot,omitempty"`
	ACMEPorts   string `json:"acme_ports,omitempty"`

	// mtcp (multi-link) settings
	MinLinks int `json:"min_links"`
	// MaxLinks: a number fixes the ceiling; 0 = AUTO (from the hardware, see
	// linkCeiling); ABSENT = the historical fixed 32. maxLinksSet tells 0 and
	// absent apart (set by UnmarshalJSON), so a config written before the auto
	// ceiling existed behaves exactly as it always did.
	MaxLinks    int `json:"max_links"`
	maxLinksSet bool
	PerLink     int `json:"per_link"` // concurrently active flows per link the pool sizes for
	// DrainIdleSec: when the pool shrinks, a connection on a retiring link
	// that has moved nothing for this many seconds is closed so the link can
	// finish. Unset = 310 (just above xray's 300 s connIdle); 0 = never.
	DrainIdleSec *int `json:"drain_idle_sec,omitempty"`

	// port forwarding (Backhaul-style reverse path)
	Expose       string `json:"expose"`        // kharej: the default panel addr, e.g. 127.0.0.1:443
	ForwardPorts string `json:"forward_ports"` // iran: comma-sep user ports to open
	PeerPanel    string `json:"peer_panel"`    // iran: panel addr as known to kharej (informational)
	// PortMap (kharej): Iran user ports with their own target, comma-separated
	// "P" (= 127.0.0.1:P) or "P=host:port"; a port not listed goes to expose
	// (engine/routes.go). The Iran server only says the port number; the
	// targets live here, so it can never make this server dial anything else.
	PortMap string `json:"port_map,omitempty"`

	// tls / reality carrier
	SNI         string `json:"sni"`          // domain (dial)
	CoverAddr   string `json:"cover_addr"`   // reality: real site to forward probes to
	BackendAddr string `json:"backend_addr"` // tls: local backend probes are proxied to
	CoverSeed   string `json:"cover_seed"`   // tls builtin cover: per-install page seed (hex; NOT from shared_key)
	SharedKey   string `json:"shared_key"`   // hex, both sides
	CertFile    string `json:"cert_file"`    // listen: real cert PEM (Let's Encrypt)
	KeyFile     string `json:"key_file"`     // listen: real key PEM

	// noise carrier
	LocalPriv    string `json:"local_priv"`
	LocalPub     string `json:"local_pub"`
	RemoteStatic string `json:"remote_static"`
	PSK          string `json:"psk"`

	// link front (reality_front.go): absent = tls (today); "kind":"reality".
	Front *tlscarrier.FrontProfile `json:"front,omitempty"`

	// multipath load balancing (lb.go). Absent = off.
	LB *lbConfig `json:"lb,omitempty"`

	// kernel tuning (RAM/CPU-aware; applied at every start). Omitted = auto.
	Tuning *tune.Config `json:"tuning"`
}

// UnmarshalJSON decodes the config as usual and records whether max_links was
// present at all (null counts as absent), so linkCeiling can tell an explicit
// 0 (auto) from a config that never set it (the historical fixed 32).
func (fc *fileConfig) UnmarshalJSON(b []byte) error {
	type plain fileConfig // same fields, no UnmarshalJSON: no recursion
	if err := json.Unmarshal(b, (*plain)(fc)); err != nil {
		return err
	}
	var probe struct {
		MaxLinks *int `json:"max_links"`
		Front    *struct {
			PrivateKey string `json:"private_key"`
		} `json:"front"`
		LB *struct {
			Iran, Kharej []struct {
				Front *struct {
					PrivateKey string `json:"private_key"`
				} `json:"front"`
			}
			Direct *struct {
				Front *struct {
					PrivateKey string `json:"private_key"`
				} `json:"front"`
			} `json:"direct"`
		} `json:"lb"`
	}
	_ = json.Unmarshal(b, &probe) // the full decode above already validated b
	fc.maxLinksSet = probe.MaxLinks != nil
	// The front's private key is read from THIS side's config only: the
	// profile type never decodes it (an announced profile cannot carry one)
	// and never encodes it.
	if probe.Front != nil && fc.Front != nil {
		fc.Front.PrivateKey = probe.Front.PrivateKey
	}
	// Same for the per-IP fronts of the lb lists (phase 3).
	if probe.LB != nil && fc.LB != nil {
		cp := func(dst []lbIP, src []struct {
			Front *struct {
				PrivateKey string `json:"private_key"`
			} `json:"front"`
		}) {
			for i := range dst {
				if i < len(src) && src[i].Front != nil && dst[i].Front != nil {
					dst[i].Front.PrivateKey = src[i].Front.PrivateKey
				}
			}
		}
		cp(fc.LB.Iran, probe.LB.Iran)
		cp(fc.LB.Kharej, probe.LB.Kharej)
		if a, b := fc.LB.Direct, probe.LB.Direct; a != nil && b != nil && a.Front != nil && b.Front != nil {
			a.Front.PrivateKey = b.Front.PrivateKey // lb_directfront.go
		}
	}
	return nil
}

// baseVersion is the canonical capability line. It MUST keep the literal
// "hs2 v3" prefix followed by a non-digit: the installer's hs2_is_v3 gate and
// the cross-end compatibility checks grep for exactly that to accept a binary.
// Never renumber or reword the "hs2 v3 (" opening without updating install.sh.
const baseVersion = "hs2 v3 (stream core; carriers: mtcp, l3mtcp, tls, udp, auto, dgtun; tun encaps: udp/icmp/gre/ipip/ipx; auth: tls-exporter bound, mutual)"

// buildTag is an OPTIONAL human-readable release label, injected at build time
// with -ldflags "-X main.buildTag=...". It is purely cosmetic; the build is
// identified from the embedded VCS stamp even when this is empty, so no build
// command is required to carry it (see BUILD.md).
var buildTag = ""

// buildStamp returns a compact build identifier — "build <rev12>[+] <date>" —
// derived from the binary's embedded VCS metadata. Go records vcs.revision /
// vcs.time / vcs.modified automatically when the binary is built inside the git
// checkout (the default; -trimpath does NOT strip them). This is metadata only:
// two hs2 binaries with different stamps are fully wire-compatible, so the
// stamp never gates a connection — it only lets an operator confirm that both
// ends of a tunnel, and the server vs. the published build, run the same code.
// Returns "" when neither a tag nor VCS metadata is present (e.g. built from a
// source tarball outside git), so callers fall back to the bare version line.
func buildStamp() string {
	var rev, ts string
	var dirty bool
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "vcs.revision":
				rev = s.Value
			case "vcs.time":
				ts = s.Value
			case "vcs.modified":
				dirty = s.Value == "true"
			}
		}
	}
	// Sanitize the optional, maintainer-supplied tag so it can never break the
	// installer's single-line / single-bracket stamp contract: drop '[' and ']'
	// (they would confuse the installer's `sed … [^]]*` extraction) and any
	// control byte (a newline would split the line; the Go linker already rejects
	// a newline in an -X value, so this is belt-and-suspenders), and trim the
	// edges. An interior space is fine — the installer captures it.
	tag := strings.Map(func(r rune) rune {
		if r < 0x20 || r == '[' || r == ']' {
			return -1
		}
		return r
	}, strings.TrimSpace(buildTag))
	if rev == "" && tag == "" {
		return ""
	}
	if len(rev) > 12 {
		rev = rev[:12]
	}
	date := ts
	if len(date) >= 10 {
		date = date[:10] // YYYY-MM-DD from the RFC3339 vcs.time
	}
	var b strings.Builder
	b.WriteString("build ")
	if tag != "" {
		b.WriteString(tag)
		if rev != "" {
			b.WriteByte(' ')
		}
	}
	if rev != "" {
		b.WriteString(rev)
		if dirty {
			b.WriteByte('+') // '+' marks uncommitted changes at build time
		}
	}
	if date != "" {
		b.WriteByte(' ')
		b.WriteString(date)
	}
	return b.String()
}

// versionLine is the single line printed by `hs2 version`. The build stamp is
// appended to baseVersion on ONE line, in square brackets, so the installer's
// inline captures ($(hs2 version)) stay single-line and hs2_is_v3 still matches
// the unchanged "hs2 v3 (" opening. An older binary with no stamp prints just
// baseVersion, which remains valid.
func versionLine() string {
	if s := buildStamp(); s != "" {
		return baseVersion + "  [" + s + "]"
	}
	return baseVersion
}

func main() {
	log.SetFlags(log.Ltime | log.Lmicroseconds)
	if len(os.Args) < 2 {
		fmt.Println("usage: hs2 keygen | hs2 run -c config.json | hs2 check -c config.json")
		os.Exit(2)
	}
	switch os.Args[1] {
	case "version", "-v", "--version":
		fmt.Println(versionLine())
		if len(os.Args) > 2 && os.Args[2] == "--features" {
			fmt.Println(featuresLine()) // zdu350 S2: read by hs2-safe-deploy.sh
		}
	case "zdu-window": // b430: hs2-zdu-upgrade.sh asks the running binary
		zduWindowCmd(os.Args[2:])
	case "keygen":
		k, err := core.GenerateStatic()
		must(err)
		fmt.Printf("private: %s\npublic:  %s\n", hex.EncodeToString(k.Private), hex.EncodeToString(k.Public))
	case "run":
		startPprof()
		startPprofWatch()
		runCmd(os.Args[2:])
	case "check":
		checkCmd(os.Args[2:])
	case "doctor":
		doctorCmd(os.Args[2:])
	case "reality":
		realityCmd(os.Args[2:])
	case "status":
		statusCmd(os.Args[2:])
	case "tune":
		tuneCmd(os.Args[2:])
	case "recommend-links":
		recommendLinksCmd(os.Args[2:])
	case "config":
		configCmd(os.Args[2:])
	case "apply":
		applyCmd(os.Args[2:])
	case "rollback":
		rollbackCmd(os.Args[2:])
	case "ports":
		portsCmd(os.Args[2:])
	case "alert", "watch": // watch: the b352 name for the same checker
		alertCmd(os.Args[2:])
	case "cleanup":
		cleanupCmd(os.Args[2:])
	case "dashboard":
		dashboardCmd(os.Args[2:])
	case "tunnel":
		tunnelCmd(os.Args[2:])
	case "stats":
		statsCmd(os.Args[2:])
	case "lb":
		lbCmd(os.Args[2:])
	case "perf":
		perfCmd(os.Args[2:])
	case "tou": // TCP over UDP for lb paths: a process of its own
		touCmd(os.Args[2:])
	default:
		fmt.Println("unknown command")
		os.Exit(2)
	}
}

// configPath is the path of the config the running daemon loaded, so the status
// writer can derive its live-status file. Set once in runCmd.
var configPath string

// applyTuning lets the test lab override data-path tuning without a rebuild.
// Production runs use the built-in defaults; these are not config options.
func applyTuning() {
	num := func(name string, dst *int) {
		if v := os.Getenv(name); v != "" {
			if n, err := strconv.Atoi(v); err == nil {
				*dst = n
				log.Printf("tuning: %s=%d", name, n)
			}
		}
	}
	num("HS2_TUNE_NOTSENT", &tlscarrier.NotSentLowat)
	num("HS2_TUNE_SMUX_FRAME", &engine.SmuxFrameSize)
	num("HS2_TUNE_SMUX_STREAMBUF", &engine.SmuxStreamBuffer)
	num("HS2_TUNE_SMUX_SESSBUF", &engine.SmuxSessionBuffer)
	if v, ok := os.LookupEnv("HS2_TUNE_CC"); ok {
		tlscarrier.CongestionControl = v
		log.Printf("tuning: HS2_TUNE_CC=%q", v)
	}
}

// warmLinks is the link target the edge had before a restart (the warm
// file), clamped to this run's envelope, logged when used; 0 when there is
// none or it is too old.
func warmLinks(logf func(string, ...any), min, max int) int {
	n := readWarm(configPath)
	if n <= 0 {
		return 0
	}
	// It only ever raises the start size: a pool that was down to 2 links at
	// night must not come up at 2 when everyone reconnects at once.
	n = clampInt(n, min, max)
	if n <= engine.WarmSize(min, max) {
		return 0
	}
	logf("link pool: coming up at %d links, the size it had before this restart (the autopilot resizes it from there)", n)
	return n
}

func clampInt(n, lo, hi int) int {
	if n < lo {
		return lo
	}
	if n > hi {
		return hi
	}
	return n
}

// setMemoryLimit gives the Go runtime a soft memory limit of half the RAM
// (unless GOMEMLIMIT is set): the heap's garbage then never grows to twice
// a large live backlog (hundreds of links' receive buffers when readers
// stall) — the collector runs more often near the limit instead.
func setMemoryLimit() {
	if _, ok := os.LookupEnv("GOMEMLIMIT"); ok {
		return
	}
	ramMB, _ := detectHW()
	if ramMB <= 0 {
		return
	}
	lim := int64(ramMB) << 20 / 2
	debug.SetMemoryLimit(lim)
	log.Printf("memory: Go soft limit %d MB (half of %d MB RAM; set GOMEMLIMIT to override)", lim>>20, ramMB)
}

// setGCPercentST244 (HS2_ST244_GOGC=N, default off; GOGC set wins): the
// collector's target growth N% instead of Go's 100%. st244 (lab1 runtime
// trace, 4x storm): the 6000 opens' allocations start a GC mark phase ~1.4 s
// into the storm; its dedicated workers and assists on an already busy
// process grow the runnable queue from ~250 to 1500-2200 goroutines for
// ~1 s, and every established light request waits in it (crowd p50 x3 in
// that second). A larger N makes cycles rarer (a storm's garbage fits in
// the headroom); the soft memory limit (setMemoryLimit) still bounds the
// heap, the collector runs more often only near it.
func setGCPercentST244() {
	if _, ok := os.LookupEnv("GOGC"); ok {
		return
	}
	n, err := strconv.Atoi(strings.TrimSpace(os.Getenv("HS2_ST244_GOGC")))
	if err != nil || n <= 100 || n > 1000 {
		return
	}
	debug.SetGCPercent(n)
	log.Printf("memory: GC target %d%% (HS2_ST244_GOGC)", n)
}

func runCmd(args []string) {
	// Whatever path runCmd leaves by, no icmp reply rule outlives the daemon
	// (the listeners release theirs on close; this catches the rest).
	defer encap.ReleaseAllEchoGuards()
	log.Print(startLine())
	applyTuning()
	setMemoryLimit()
	setGCPercentST244()
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	cfgPath := fs.String("c", "", "config file (JSON)")
	fs.Parse(args)
	configPath = *cfgPath
	raw, err := os.ReadFile(*cfgPath)
	must(err)
	var fc fileConfig
	must(json.Unmarshal(raw, &fc))
	// A mistyped bind_local_ip used to be silently ignored, so traffic left from
	// the server's default IP — on a multi-IP host possibly the filtered one — and
	// the tunnel looked mysteriously dead. Refuse to start instead.
	if fc.BindLocalIP != "" && net.ParseIP(fc.BindLocalIP) == nil {
		log.Fatalf("config: bind_local_ip %q is not a valid IP address", fc.BindLocalIP)
	}
	if fc.BindLocalIP != "" && !lbOn(fc) {
		log.Printf("egress: all tunnel connections will leave from %s", fc.BindLocalIP)
	}
	if err := validateLB(fc); err != nil {
		log.Fatalf("config: %v", err)
	}
	fc = lbResolveStart(fc, log.Printf) // b333: "auto6" -> this server's current IPv6 (lbauto6.go)
	if err := validateFront(fc); err != nil {
		log.Fatalf("config: %v", err)
	}
	applyDefaults(fc)
	log.Print(engine.RescueRecBudgetLine()) // rel67b: the records rings' big budget and its source

	// Apply RAM/CPU-aware kernel tuning at every start, so it always matches the
	// current hardware and config (a resized VPS is picked up on restart). The
	// chosen congestion control is also used on the tunnel's own link sockets.
	// HS2_NO_TUNE=1 (used by the lab, where tuning is controlled by HS2_TUNE_*)
	// or lack of root skips the system sysctls but still logs the plan.
	plan := buildTunePlan(fc)
	if os.Geteuid() == 0 && os.Getenv("HS2_NO_TUNE") == "" {
		plan.Apply(func(f string, a ...any) { log.Printf(f, a...) })
	} else {
		log.Printf("tuning: %s (not applied: %s)", plan.Summary(), tuneSkipReason())
	}
	if _, envCC := os.LookupEnv("HS2_TUNE_CC"); !envCC && plan.Congestion != "" {
		tlscarrier.CongestionControl = plan.Congestion
	}
	if hasLinkPool(fc) {
		log.Print(ceilingLogLine(fc))
	}

	// The UDP/auto transports carry datagrams: keep the tunnel MTU small enough
	// that a sealed, FEC-wrapped IP packet still fits a 1500-byte path without
	// fragmenting (MTU + udpcarrier.CarrierOverhead = 52 bytes, plus the encapsulation header).
	if (fc.Carrier == "udp" || fc.Carrier == "auto" || fc.Carrier == "dgtun") && fc.MTU == 0 {
		fc.MTU = 1280
	}

	eng := engine.New(engine.Config{
		Iface: fc.Iface, LocalCIDR: fc.LocalCIDR, PeerIP: fc.PeerIP, MTU: fc.MTU,
	}, func(f string, a ...any) { log.Printf(f, a...) })

	ctx, stop := stopContext(func() string {
		defer removePprofSock()
		return engine.L603Stop()
	})
	defer stop()
	// Hard guarantee of prompt shutdown: when a signal cancels ctx, exit within
	// a short grace period no matter what a goroutine is doing. Without this a
	// single stuck read makes systemctl stop wait for the kill timeout.
	go exitOnCancel(ctx, 3*time.Second, func() {
		encap.ReleaseAllEchoGuards() // os.Exit skips defers
		os.Exit(0)
	})
	// ZDU S6 (key on only): SIGUSR2 takeover + the new-process fd adoption.
	// Review H1: a direct (non-reverse) config refuses every handover.
	zduDirect = !fc.Reverse
	zduStart(ctx, func(f string, a ...any) { log.Printf(f, a...) }, func() {
		if s := engine.ZDUDrainExit(); s != "" { // l618 HS2_L618_DRAINRST
			log.Print(s)
		}
		runLBDrainFinal() // l494: the draining old process's last numbers for the new one
		encap.ReleaseAllEchoGuards()
		removePprofSock()
		os.Exit(0)
	})

	// SIGHUP hot-reloads the TLS certificate (the renewal deploy-hook sends it via
	// `systemctl reload`), so a Let's Encrypt renewal swaps the cert without
	// dropping the tunnel. A background watcher also picks up an on-disk change
	// and warns as expiry nears.
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-hup:
				zduHups.Add(1) // ZDU (review 4 low): forwarded if it came between spawn and GO
				reloadAllCerts("SIGHUP")
				reloadLB("SIGHUP")
			}
		}
	}()
	go watchCerts(ctx)

	switch fc.Carrier {
	case "reality":
		runReality(ctx, eng, fc)
	case "mtcp": // link pool, no TUN
		runStream(ctx, fc, false, 0)
	case "l3mtcp", "l3": // link pool + hs0 side channel
		runStream(ctx, fc, true, 0)
	case "tls": // one link + hs0 side channel
		runStream(ctx, fc, true, 1)
	case "noise", "":
		runNoise(ctx, eng, fc)
	case "udp": // Noise + adaptive FEC over UDP (udp-only transport)
		runUDP(ctx, eng, fc, false)
	case "auto": // probe UDP, else fall back to TCP (default transport)
		runUDP(ctx, eng, fc, true)
	case "dgtun": // routed TUN over a POOL of datagram carriers (any encap) + autopilot
		runDgTun(ctx, fc)
	default:
		log.Fatalf("unknown carrier %q", fc.Carrier)
	}
}

// dialing reports whether this side initiates the connection. mode is the fixed
// role ("dial"=edge/iran, "listen"=exit/kharej); Reverse flips who dials. So the
// edge dials in direct and listens in reverse, and vice versa for the exit.
func dialing(fc fileConfig) bool { return (fc.Mode == "dial") != fc.Reverse }

// legacyRealityWarning (sec41): the old "carrier":"reality" (package reality)
// is not the reality FRONT. Its session-id signal has no time window and no
// replay memory (a captured hello replayed any time gets OUR certificate
// instead of the cover site's: an active probe tells), and its cover splice
// has no limits (a free relay to cover_addr).
const legacyRealityWarning = `"carrier": "reality" is the OLD experimental carrier: replayable by an active prober and an unlimited relay to cover_addr. Use "carrier": "l3mtcp" (or mtcp/tls) with "front": {"kind": "reality", ...} instead (hs2 reality front).`

func runReality(ctx context.Context, eng *engine.Engine, fc fileConfig) {
	log.Printf("WARNING: %s", legacyRealityWarning)
	key := unhex(fc.SharedKey)
	if dialing(fc) {
		d := engine.NewRealityDialer(fc.Addr, fc.SNI, key)
		notifyReady("dialer started")
		must(eng.RunDial(ctx, d))
		return
	}
	cert, err := tls.LoadX509KeyPair(fc.CertFile, fc.KeyFile)
	must(err)
	ln, err := engine.NewRealityListener(fc.Addr, fc.CoverAddr, key, cert)
	must(err)
	notifyReady("listener bound")
	must(eng.RunListen(ctx, ln))
}

// runStream runs any TLS carrier in stream mode (see engine/stream.go). User
// TCP (and optionally UDP) always rides smux streams; withTUN adds hs0 as a
// side channel for other traffic; links > 0 pins the pool size.
//
// The role is the config mode: "dial" = edge (iran, user ports), "listen" =
// exit (kharej, panel). fc.Reverse flips WHO dials the TLS carrier without
// changing those roles: in reverse the edge LISTENS and the exit DIALS.
func runStream(ctx context.Context, fc fileConfig, withTUN bool, links int) {
	key := unhex(fc.SharedKey)
	logf := func(f string, a ...any) { log.Printf(f, a...) }
	var dev *tun.Device
	if withTUN {
		mtu := fc.MTU
		if mtu == 0 {
			mtu = 1380
		}
		d, err := tun.Open(fc.Iface, fc.LocalCIDR, fc.PeerIP, mtu)
		must(err)
		defer d.Close()
		zduNoteTun(d)
		dev = d
		logf("tun %s up: %s peer %s (side channel)", d.Name(), fc.LocalCIDR, fc.PeerIP)
	}
	edge := fc.Mode == "dial"

	if edge {
		min, max, per := linkEnvelope(fc)
		if links > 0 { // tls carrier: pin to a single link
			min, max = links, links
		}
		cfg := engine.IranConfig{
			Min: min, Max: max, PerLink: per, DrainIdle: drainIdle(fc),
			ListenIP: fc.UserListenIP,
			Ports:    splitComma(fc.ForwardPorts),
			UDP:      fc.UDP,
			ACME:     acmeResponder(fc, logf),
			Log:      logf,
			OnStart:  func(s engine.StatsFn) { startStatusWriter(ctx, fc, configPath, s) },
		}
		if links == 0 {
			cfg.WarmLinks = warmLinks(logf, min, max)
		}
		if dev != nil {
			cfg.TUN = dev
		}
		if fc.Reverse {
			// Reverse edge: the iran side LISTENS for links the kharej dials in.
			// It needs a cert (it is the TLS server now) and a probe backend.
			cs, err := newCertSelector(fc, logf)
			must(err)
			ln, err := listenLB(fc, logf)
			must(err)
			cfg.LB = lbOn(fc)
			cfg.Advert = setupLB(fc, nil, ln, logf)
			srv := &tlscarrier.Server{SharedKey: key, GetCertificate: cs.getCertificate, BackendAddr: streamBackend(fc), Logf: logf}
			srv.BackendFor = coverBackends(fc, logf)
			cfg.RevServer = realityAcceptor(fc, srv, logf) // the front's listen side (tlscarrier/front.go)
			cfg.RevListener = ln
			if lbOn(fc) { // l689 (lb_direct.go)
				cfg.RevDirect = newDirectKeeper(fc, key, logf)
				engine.LBDirOf = lbDirSet(fc, nil)
				startTou(ctx, fc, key, nil, cfg.Advert, logf) // lb_tou.go
			}
			logf("stream edge (reverse): listening for kharej links on %s", fc.Addr)
		} else {
			cfg.Dialer = tunnelDialer(fc, key)
			if lbOn(fc) {
				lb := newLB(fc, logf)
				cfg.Dialer = engine.NewLBLinkDialer(lb, func(p engine.LBPath) engine.LinkDialer {
					p.Front = pathFront(fc, p.Front)
					return lbPathDialer(p, lbSNIFor(lbCur(fc), p.Remote), key)
				})
				cfg.LB = true
				cfg.Advert = setupLB(fc, lb, nil, logf)
			}
		}
		zduSetDrainSink(engine.ZDUForeignDrainAll) // ZDU S6: DRAINSTAT -> the S4 foreign-drain term
		cfg.Ready = func() { notifyReady("stream edge, user ports bound") }
		must(engine.RunIran(ctx, cfg))
		return
	}

	// exit (kharej): has the panel. MaxLinks is this server's resolved ceiling,
	// told to the edge so both servers can show the effective ceiling exactly
	// (in direct mode the exit reports it but does not apply it).
	_, exitMax, _ := linkEnvelope(fc)
	if links > 0 {
		exitMax = links
	}
	routes, err := engine.ParsePortMap(fc.PortMap)
	must(err)
	cfg := engine.KharejConfig{Panel: fc.Expose, Routes: routes, Log: logf, MaxLinks: exitMax,
		OnStart: func(s engine.StatsFn) { startStatusWriter(ctx, fc, configPath, s) }}
	if dev != nil {
		cfg.TUN = dev
	}
	if fc.Reverse {
		// Reverse exit: the kharej DIALS the iran edge (a TLS server) and runs a
		// DYNAMIC pool of links. No cert here; it is the TLS client now. The edge
		// drives the count over the pool-control channel between RevMin and RevMax;
		// RevLinks is only the size held until the edge first speaks.
		min, max, _ := linkEnvelope(fc)
		if links > 0 { // tls carrier: single link
			min, max = links, links
		}
		cfg.RevMin, cfg.RevMax = min, max
		cfg.RevLinks = engine.WarmSize(min, max)
		// The dial side of the link front (tlscarrier/front.go): "tls" today.
		cfg.RevDial = func() (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: fc.Addr, SNI: fc.SNI, BindIP: fc.BindLocalIP, Key: key, Profile: tunnelFront(fc)})
		}
		cfg.RevDialScout = func() (*tlscarrier.Carrier, error) {
			return tlscarrier.DialPathFront(ctx, tlscarrier.DialPath{Addr: fc.Addr, SNI: fc.SNI, BindIP: fc.BindLocalIP, Key: key, Connect: 2 * time.Second, Profile: tunnelFront(fc)})
		}
		if lbOn(fc) {
			cfg.LB = true
			cfg.RevLB = newLB(fc, logf)
			cfg.Advert = setupLB(fc, cfg.RevLB, nil, logf)
			dialRev := func(p engine.LBPath, scout bool, splitID []byte) (*tlscarrier.Carrier, error) {
				dp := tlscarrier.DialPath{Addr: p.Addr, SNI: lbSNIFor(lbCur(fc), p.Remote), BindIP: p.Local, Key: key, Profile: pathFront(fc, p.Front), PeerTargetNames: lbPeerTargetNames}
				if scout {
					dp.Connect = 2 * time.Second
				}
				if splitID != nil { // engine/lb_split.go
					dp.Key, dp.Nonce, dp.Tight = tlscarrier.SplitKey(key), splitID, true
					if !scout {
						dp.Connect = 4 * time.Second
					}
				}
				c, err := tlscarrier.DialPathFront(ctx, dp)
				lbDialFailed(err) // b333: a gone source address re-resolves auto6 at once
				return c, err
			}
			cfg.RevDialPath = func(p engine.LBPath, scout bool) (*tlscarrier.Carrier, error) { return dialRev(p, scout, nil) }
			dx := &directExit{}                                       // l689 (lb_direct.go)
			tm := startTou(ctx, fc, key, cfg.RevLB, cfg.Advert, logf) // lb_tou.go
			cfg.RevDialPath = tm.dialPath(ctx, dx.dialPath(ctx, cfg.RevLB, cfg.RevDialPath, dialRev))
			engine.LBDirOf = lbDirSet(fc, dx)
			go dx.run(ctx, fc, cfg.RevLB, key, logf)
			go dx.fastLoop(ctx, fc, cfg.RevLB, key, logf) // lb_dirfast.go
			go dx.fillLoop(ctx, cfg.RevLB, logf)          // lb_l105_fill.go
		}
		logf("stream exit (reverse): dynamic link pool %d–%d to edge %s (edge drives the count)", min, max, fc.Addr)
		cfg.Ready = func() { notifyReady("stream exit (reverse), link pool started") }
		must(engine.RunKharej(ctx, cfg))
		return
	}
	cs, err := newCertSelector(fc, logf)
	must(err)
	ln, err := listenLB(fc, logf)
	must(err)
	cfg.Listener = ln
	cfg.LB = lbOn(fc)
	cfg.Advert = setupLB(fc, nil, ln, logf)
	srv := &tlscarrier.Server{SharedKey: key, GetCertificate: cs.getCertificate, BackendAddr: streamBackend(fc), Logf: logf}
	srv.BackendFor = coverBackends(fc, logf)
	cfg.Server = realityAcceptor(fc, srv, logf) // the front's listen side (tlscarrier/front.go)
	cfg.Ready = func() { notifyReady("stream exit, link listener bound") }
	must(engine.RunKharej(ctx, cfg))
}

// buildTunePlan turns the config's tuning section (or the auto default) plus the
// detected hardware into a tuning Plan.
func buildTunePlan(fc fileConfig) *tune.Plan {
	var cfg tune.Config
	if fc.Tuning != nil {
		cfg = *fc.Tuning
	}
	ramMB, cpus := tune.Detect()
	return tune.Build(cfg, ramMB, cpus, tune.AvailableCC, tune.AvailableQdisc)
}

func tuneSkipReason() string {
	if os.Geteuid() != 0 {
		return "not root"
	}
	return "HS2_NO_TUNE set"
}

// tuneCmd implements `hs2 tune -c config [--apply]`: print the tuning plan for
// this server and config, and optionally apply it. It lets the operator see
// exactly what auto-tuning chose, and try manual overrides, without starting the
// tunnel.
func tuneCmd(args []string) {
	fs := flag.NewFlagSet("tune", flag.ExitOnError)
	cfgPath := fs.String("c", "", "config file (JSON); optional — without it, shows the auto plan for this server")
	apply := fs.Bool("apply", false, "apply the plan now (needs root)")
	fs.Parse(args)
	var fc fileConfig
	if *cfgPath != "" {
		if raw, err := os.ReadFile(*cfgPath); err == nil {
			json.Unmarshal(raw, &fc)
		}
	}
	plan := buildTunePlan(fc)
	fmt.Print(plan.Report())
	if *apply {
		if os.Geteuid() != 0 {
			fmt.Println("(need root to apply)")
			os.Exit(1)
		}
		plan.Apply(func(f string, a ...any) { fmt.Printf(f+"\n", a...) })
	}
}

// recommendLinksCmd implements `hs2 recommend-links [--why]`: print the adaptive
// link-pool ceiling this server's RAM and cores justify. The installer calls the
// bare form and writes the number straight into the config, so the ceiling is
// chosen once, from the hardware, and is then visible and fixed in the file (not
// a hidden default). --why adds the detected hardware and the rule that gave
// the number, for the human-facing menu (the number stays the first field). It is read-only and needs no config or root.
//
// -c cfg names the tunnel the menu asks about: its auto ceiling is the
// hardware's for every carrier but the tun over icmp, whose is icmpMaxLinks
// (see linkCeiling). An unreadable config gives the hardware's.
func recommendLinksCmd(args []string) {
	fs := flag.NewFlagSet("recommend-links", flag.ExitOnError)
	why := fs.Bool("why", false, "also print the detected hardware and the rule")
	cfgPath := fs.String("c", "", "config: its carrier's auto ceiling (the tun over icmp has its own)")
	fs.Parse(args)
	ramMB, cpus := detectHW()
	maxLinks := tune.RecommendedMaxLinks(ramMB, cpus)
	reason := tune.MaxLinksReason(ramMB, cpus)
	if *cfgPath != "" {
		var fc fileConfig
		if raw, err := os.ReadFile(*cfgPath); err == nil && json.Unmarshal(raw, &fc) == nil && isICMPTun(fc) {
			reason = fmt.Sprintf("tun over icmp: one echo id per carrier between the same two IPs, so more add no bandwidth; the hardware alone would allow %d: %s", maxLinks, reason)
			maxLinks = icmpMaxLinks
		}
	}
	if !*why {
		fmt.Println(maxLinks)
		return
	}
	fmt.Printf("%d  (%s)\n", maxLinks, reason)
}

// ramStr prints a RAM size in MB the way the tune report does (GB past 1024).
func ramStr(mb int) string {
	if mb <= 0 {
		return "unknown"
	}
	if mb >= 1024 {
		return fmt.Sprintf("%.1f GB", float64(mb)/1024)
	}
	return fmt.Sprintf("%d MB", mb)
}

// linkEnvelope resolves the adaptive link-pool bounds from the config, applying
// the defaults: the pattern lives anywhere between min_links (default 2) and the
// ceiling (max_links, or the hardware-derived auto ceiling — see linkCeiling),
// with at least one link for every per_link (default 8) connections that are
// actively moving data. The pool is never fixed at these numbers — the autopilot
// moves it continuously inside the envelope from the measured traffic, up and
// back down (see engine/autopilot.go).
func linkEnvelope(fc fileConfig) (min, max, per int) {
	min, per = fc.MinLinks, fc.PerLink
	if min <= 0 {
		min = 2
	}
	max, _, _ = linkCeiling(fc)
	if max < min {
		max = min
	}
	if per <= 0 {
		per = 8
	}
	return min, max, per
}

// detectHW is tune.Detect (RAM MB, cores); a variable so tests can pin the
// hardware and get deterministic ceilings.
var detectHW = tune.Detect

// The three ways a config sets the link-pool ceiling (see linkCeiling).
const (
	ceilAuto    = "auto"    // max_links 0: follows this server's hardware
	ceilFixed   = "fixed"   // max_links > 0: the operator's number
	ceilDefault = "default" // max_links absent: the historical fixed 32
	ceilICMP    = "icmp"    // tun over icmp, max_links 0 or absent: icmpMaxLinks
)

// icmpMaxLinks is the ceiling of a tun over icmp unless max_links fixes one.
// Every carrier there is one echo identifier between the same two IPs: they
// share one path and one policer (an ICMP rate limit sees their sum — the
// pool's governor caps them together), so carriers past a handful add no
// bandwidth — only a ping-unlike pattern (hundreds of echo ids to one host)
// and feedback traffic (each carrier reports 10 times a second each way).
// Eight still spread the work over the cores and the flows over carriers.
const icmpMaxLinks = 8

// isICMPTun reports whether the config runs the datagram tun over icmp.
func isICMPTun(fc fileConfig) bool {
	return carrierName(fc) == "dgtun" && strings.EqualFold(strings.TrimSpace(fc.Encap), "icmp")
}

// legacyMaxLinks is the ceiling a config without max_links has always had.
const legacyMaxLinks = 32

// linkCeiling resolves the adaptive pool's ceiling (max_links) and says how:
//
//   - max_links 0 is AUTO: the ceiling follows THIS server's hardware
//     (tune.RecommendedMaxLinks — the same RAM/core profile that sizes the
//     kernel buffers: low 32, medium 48, high 64), resolved at every start. A
//     server resized up or down therefore gets the matching ceiling on its next
//     start (a VPS resize needs a reboot anyway) without anyone editing the
//     config — the same "0 = leave it to the profile" rule the tuning section
//     already follows. New installs write 0.
//
//   - a POSITIVE max_links is the operator's fixed choice, used as is and
//     never changed automatically;
//
//   - ABSENT keeps the historical fixed 32, so every config written before
//     the auto ceiling existed (installer-made or by hand) behaves exactly as
//     it always did after the binary is upgraded.
//
//   - a tun over icmp with max_links 0 or absent gets icmpMaxLinks (mode
//     "icmp"): past a handful, carriers there add no bandwidth (see
//     icmpMaxLinks). A positive max_links still fixes the number.
//
// An older binary reads 0 as its fixed default 32, so rolling the binary back
// still runs the tunnel. The returned profile is for display.
func linkCeiling(fc fileConfig) (max int, mode, profile string) {
	ram, cpus := detectHW()
	profile = tune.ProfileFor(ram, cpus)
	switch {
	case fc.MaxLinks > 0:
		return fc.MaxLinks, ceilFixed, profile
	case isICMPTun(fc):
		return icmpMaxLinks, ceilICMP, profile
	case fc.maxLinksSet:
		return tune.RecommendedMaxLinks(ram, cpus), ceilAuto, profile
	default:
		return legacyMaxLinks, ceilDefault, profile
	}
}

// ceilingLogLine is the one startup line saying which link-pool ceiling this
// run uses and why — auto (from the hardware, re-derived at every start), the
// operator's fixed max_links, or the historical default when it is not set.
func ceilingLogLine(fc fileConfig) string {
	_, max, _ := linkEnvelope(fc)
	ceil, mode, _ := linkCeiling(fc)
	ram, cpus := detectHW()
	why := tune.MaxLinksReason(ram, cpus)
	var how string
	switch mode {
	case ceilAuto:
		how = fmt.Sprintf("auto from this server's hardware (%s); re-derived at every start", why)
	case ceilFixed:
		how = fmt.Sprintf("fixed by max_links in the config (auto would give %d here: %s)", tune.RecommendedMaxLinks(ram, cpus), why)
		if isICMPTun(fc) && ceil > icmpMaxLinks {
			how += fmt.Sprintf("; over icmp more than %d add no bandwidth — every carrier is one echo id between the same two IPs (one path, one policer) — only a ping-unlike pattern", icmpMaxLinks)
		}
	case ceilICMP:
		how = fmt.Sprintf("tun over icmp: every carrier is one echo id between the same two IPs, so more than %d add no bandwidth (one path, one policer), only a ping-unlike pattern and feedback traffic; a positive max_links overrides it (this hardware alone would allow %d)", icmpMaxLinks, tune.RecommendedMaxLinks(ram, cpus))
	default:
		how = fmt.Sprintf("the default (max_links is not set in the config; 0 = auto would give %d here: %s)", tune.RecommendedMaxLinks(ram, cpus), why)
	}
	s := fmt.Sprintf("link pool: ceiling %d links — %s", max, how)
	if max != ceil { // min_links above the ceiling lifts it
		s += fmt.Sprintf(" (raised from %d to min_links)", ceil)
	}
	return s
}

// hasLinkPool reports whether the config's carrier runs an adaptive link pool
// (the only carriers max_links applies to). tls is pinned to one link; the
// single-session carriers have no pool.
func hasLinkPool(fc fileConfig) bool {
	switch carrierName(fc) {
	case "mtcp", "l3mtcp", "l3", "dgtun":
		return true
	}
	return false
}

// drainIdle maps drain_idle_sec to the engine's setting: unset → 0 (the
// engine default), 0 → never (negative), n → n seconds.
func drainIdle(fc fileConfig) time.Duration {
	switch {
	case fc.DrainIdleSec == nil:
		return 0
	case *fc.DrainIdleSec <= 0:
		return -1
	default:
		return time.Duration(*fc.DrainIdleSec) * time.Second
	}
}

// streamBackend returns the probe-forwarding backend for a TLS-server side,
// starting the built-in boring website when none is configured.
func streamBackend(fc fileConfig) string {
	backend := fc.BackendAddr
	if backend == "" || backend == "builtin" {
		addr, err := startBuiltinBackend(fc.CoverSeed)
		must(err)
		backend = addr
	}
	return backend
}

// runUDP runs the UDP transport (Noise + adaptive FEC). With auto=true the
// dialer probes UDP and silently falls back to the TCP noise carrier when UDP
// is unreachable or too lossy; the listener serves both. Keys are derived from
// shared_key, so no static keypair config is needed.
func runUDP(ctx context.Context, eng *engine.Engine, fc fileConfig, auto bool) {
	shared := unhex(fc.SharedKey)
	mtu := fc.MTU
	if mtu == 0 {
		mtu = 1280
	}
	logf := func(f string, a ...any) { log.Printf(f, a...) }
	if dialing(fc) {
		var d engine.CarrierDialer
		if auto {
			d = engine.NewAutoDialer(fc.Addr, fc.BindLocalIP, shared, mtu, logf)
		} else {
			d = engine.NewUDPDialer(fc.Addr, fc.BindLocalIP, shared, mtu)
		}
		notifyReady("dialer started")
		must(eng.RunDial(ctx, d))
		return
	}
	var ln engine.CarrierListener
	var err error
	if auto {
		ln, err = engine.NewAutoListener(fc.Addr, shared, mtu)
	} else {
		ln, err = engine.NewUDPListener(fc.Addr, shared, mtu)
	}
	must(err)
	notifyReady("listener bound")
	must(eng.RunListen(ctx, ln))
}

// runDgTun runs the gen-2 datagram TUN: a routed interface carried over a POOL
// of datagram carriers (udpcarrier over the configured encapsulation), sized by
// the same autopilot as the stream pool, with an optional userspace port
// forwarder so user ports on the edge reach the panel over the tun. There is no
// TCP inside the carrier — user connections ride as ordinary IP packets, so no
// TCP-in-TCP.
func runDgTun(ctx context.Context, fc fileConfig) {
	shared := unhex(fc.SharedKey)
	mtu := fc.MTU
	if mtu == 0 {
		mtu = 1280
	}
	logf := func(f string, a ...any) { log.Printf(f, a...) }
	// TCP offloads both ways (tun/offload.go): the kernel hands over and takes
	// 64 KB TCP packets, so a download costs a few reads and writes instead of
	// one per segment. HS2_TUN_OFFLOAD=0 turns them off; a kernel that refuses
	// them gets plain packets.
	wantOffload := os.Getenv("HS2_TUN_OFFLOAD") != "0"
	dev, err := tun.OpenWith(fc.Iface, fc.LocalCIDR, fc.PeerIP, mtu, tun.Options{Offload: wantOffload})
	must(err)
	zduNoteTun(dev)
	defer dev.Close()
	off := "TCP offload on"
	switch {
	case !wantOffload:
		off = "TCP offload off (HS2_TUN_OFFLOAD=0)"
	case !dev.Offloaded():
		off = "TCP offload off — the kernel refused it; plain packets"
	}
	logf("tun %s up: %s peer %s mtu %d (datagram pool, encap %s, %s)", dev.Name(), fc.LocalCIDR, fc.PeerIP, mtu, encapName(fc), off)

	ec := engine.EncapConfig{Kind: fc.Encap, BindIP: fc.BindLocalIP, Proto: fc.Proto}
	min, max, per := linkEnvelope(fc)
	edge := fc.Mode == "dial" // iran = edge (users), kharej = exit (panel)

	// User-port forwarder (Backhaul-style [ports]): the edge opens forward_ports
	// and carries each one over the tun to the exit, saying which port it is
	// when the exit routes by port; the exit hands each to its target (port_map,
	// else expose). Started before the pool so the status writer has its
	// report of the other server's routing table from the first tick.
	pc := engine.DgPortsConfig{Edge: edge, UDP: fc.UDP, Log: logf}
	if edge {
		pc.Ports, pc.UserListenIP, pc.PeerTunIP = splitComma(fc.ForwardPorts), fc.UserListenIP, fc.PeerIP
		pc.ACME = acmeResponder(fc, logf)
	} else {
		routes, err := engine.ParsePortMap(fc.PortMap)
		must(err)
		pc.LocalTunIP, pc.Default, pc.Routes = ipOfCIDR(fc.LocalCIDR), fc.Expose, routes
	}
	peerRoutes, err := engine.StartDgPorts(ctx, pc)
	must(err)

	cfg := engine.DgConfig{Dev: dev, Min: min, Max: max, PerLink: per, Reverse: fc.Reverse, Log: logf,
		OnStart: func(s engine.StatsFn) {
			startStatusWriter(ctx, fc, configPath, func() engine.PoolStats {
				st := s()
				st.Routes = peerRoutes()
				st.TunOffload, st.TunMode = dev.Offloaded(), off
				c := dev.OffloadStats()
				st.TunReads, st.TunSegs, st.TunWrites, st.TunPkts = c.Reads, c.Segs, c.Writes, c.Pkts
				st.TunBad, st.TunRefused = c.Dropped, c.RefusedMerges
				return st
			})
		}}
	if fc.Mode == "dial" { // the edge sizes the pool
		cfg.WarmLinks = warmLinks(logf, min, max)
	}

	// Who dials the carriers: direct = edge dials; reverse = exit dials.
	if engineDialsTransport(fc) {
		cfg.Dialer = engine.NewDgDialer(fc.Addr, ec, shared, mtu)
	} else {
		ln, err := engine.NewDgListener(fc.Addr, ec, shared, mtu)
		must(err)
		cfg.Listener = ln
	}

	if edge {
		notifyReady("dgtun edge started")
		must(engine.RunDgEdge(ctx, cfg))
	} else {
		notifyReady("dgtun exit started")
		must(engine.RunDgExit(ctx, cfg))
	}
}

// engineDialsTransport reports whether THIS side dials the datagram carriers.
// Direct: the edge (mode=dial) dials. Reverse: the exit (mode=listen) dials.
func engineDialsTransport(fc fileConfig) bool { return (fc.Mode == "dial") != fc.Reverse }

// encapName is the encapsulation label for logs ("udp" when unset).
func encapName(fc fileConfig) string {
	if fc.Encap == "" {
		return "udp"
	}
	return fc.Encap
}

// ipOfCIDR returns the IP part of a CIDR ("10.77.0.2/30" -> "10.77.0.2").
func ipOfCIDR(cidr string) string {
	if i := strings.IndexByte(cidr, '/'); i >= 0 {
		return cidr[:i]
	}
	return cidr
}

func runNoise(ctx context.Context, eng *engine.Engine, fc fileConfig) {
	local := core.StaticKey{Public: unhex(fc.LocalPub), Private: unhex(fc.LocalPriv)}
	if dialing(fc) {
		d := engine.NewNoiseDialer(fc.Addr, fc.BindLocalIP, local, unhex(fc.RemoteStatic), unhex(fc.PSK))
		notifyReady("dialer started")
		must(eng.RunDial(ctx, d))
		return
	}
	ln, err := engine.NewNoiseListener(fc.Addr, local, unhex(fc.PSK))
	must(err)
	notifyReady("listener bound")
	must(eng.RunListen(ctx, ln))
}

// startBuiltinBackend serves an ordinary-looking static site on loopback. Probes
// that fail tunnel auth are proxied here (already TLS-decrypted), so they get a
// plain, boring web page from a real HTTP server instead of a tunnel error.
//
// The page is per-install: buildCover turns the config's cover_seed into a page
// whose brand, copy, colours, layout and size vary, so a bulk scanner cannot
// find every hs2 server by one known sha256 (see cover.go). An empty seed (an
// old or hand-written config) yields the fixed legacy page, unchanged.
func startBuiltinBackend(seed string) (string, error) {
	return startBuiltinBackendLabel(seed, "")
}

// startBuiltinBackendLabel serves the cover for one address/subdomain: label
// "" is the install's own page (unchanged, see the stability contract in
// cover.go); a non-empty label gets a distinct page seeded from seed+label.
func startBuiltinBackendLabel(seed, label string) (string, error) {
	seed = coverSeedFor(seed, label)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", err
	}
	// The page is fully self-contained: no external fonts, scripts or images —
	// each of those would be its own request, fingerprint or dependency — with
	// an inline data-URI favicon, system fonts, light/dark and no JavaScript.
	// Last-Modified is a seed-derived span in the past, computed at startup from
	// THIS host's clock and truncated to the hour: relative (not a frozen
	// absolute date) so it is always earlier than the auto Date header — no
	// "modified in the future" even on a lagging clock — and the per-install
	// offset means the "last modified N days ago" distance is not a constant.
	page, offDays := buildCover(seed, time.Now())
	modtime := time.Now().Add(-time.Duration(offDays) * 24 * time.Hour).Truncate(time.Hour)
	// ETag, when set, is SALTED with the seed — NOT a plain hash of the body. A
	// bare sha256(body) ETag is a single-probe fingerprint: anyone can fetch the
	// page, hash it, and confirm the server uses hs2's exact rule. Salting keeps
	// the cache semantics (stable per seed+content, changes when content does)
	// while making it unpredictable from the body alone, like a real server's
	// mtime/inode ETag. The seedless legacy page sets NO ETag at all, exactly as
	// the pre-per-install binary did (un-migrated installs stay byte-for-byte).
	if coverNginx { // HS2_COVER_NGINX: answer like nginx (cover_nginx.go)
		go serveNginxCover(ln, page, modtime)
		return ln.Addr().String(), nil
	}
	var etag string
	if seed != "" {
		h := sha256.Sum256(append([]byte("hs2-cover-etag\x00"+seed+"\x00"), page...))
		etag = fmt.Sprintf("%q", hex.EncodeToString(h[:16]))
	}
	handler := func(w http.ResponseWriter, r *http.Request) {
		// Everything but "/" is a plain Go 404, like any static file server. No
		// Server header is sent: our TLS terminator is Go's, so a stray "nginx"
		// claim only contradicted that at the TLS layer (Caddy omits it too).
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "max-age=3600")
		if etag != "" {
			w.Header().Set("ETag", etag)
		}
		// ServeContent gives genuine static-server behaviour for free:
		// Last-Modified, If-Modified-Since / If-None-Match (304), Content-Length
		// and range requests.
		http.ServeContent(w, r, "", modtime, bytes.NewReader(page))
	}
	srv := &http.Server{Handler: http.HandlerFunc(handler), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	return ln.Addr().String(), nil
}

func splitComma(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func unhex(s string) []byte { b, _ := hex.DecodeString(s); return b }
func must(err error) {
	if err != nil {
		encap.ReleaseAllEchoGuards() // log.Fatal exits without running defers
		log.Fatal(err)
	}
}

// newLB builds the dialing side's balancer from the lb config (validated).
func newLB(fc fileConfig, logf func(string, ...any)) *engine.LB {
	tlscarrier.DefaultBothPolicy.Logf = logf // "both" paths: reality -> tls fallback lines
	paths, err := lbPathsAdvert(fc, nil)     // Source: local
	if err != nil {
		log.Fatalf("config: %v", err)
	}
	if ps := rememberedPaths(fc, logf); ps != nil { // HS2_L90_PEERLIST: here already, so a hand-off's judge state fits them
		paths = ps
	}
	lb, err := engine.NewLB(paths, logf)
	must(err)
	if fc.Reverse { // the fast auto's IP verdicts name the sides (lb_auto2.go)
		lb.SetSides("Kharej", "Iran")
	} else {
		lb.SetSides("Iran", "Kharej")
	}
	defer engine.ZDULBRegister(lb) // b438: its judge state rides a ZDU hand-off (and is seeded from one)
	if fc.LB.Mode == "auto" {
		lb.SetAuto(true)
		logf("lb: %d paths, auto weights (configured × quality factor 0.5–1.5): %s", len(paths), lbSummary(paths))
		return lb
	}
	logf("lb: %d paths, fixed weights: %s", len(paths), lbSummary(paths))
	return lb
}

// listenLB listens on addr and, with lb on, on every extra IP of this side's
// list (same port), as one listener.
func listenLB(fc fileConfig, logf func(string, ...any)) (net.Listener, error) {
	ln, err := engine.ListenLink(fc.Addr)
	if err != nil {
		return nil, err
	}
	extra := lbListenIPs(fc)
	if !lbOn(fc) {
		return ln, nil
	}
	_, port, _ := net.SplitHostPort(fc.Addr)
	lns := []net.Listener{ln}
	for _, ip := range extra {
		x, err := engine.ListenLink(net.JoinHostPort(ip, port))
		if err != nil {
			for _, l := range lns {
				l.Close()
			}
			return nil, fmt.Errorf("lb: listen on %s: %v", ip, err)
		}
		lns = append(lns, x)
	}
	for _, ip := range touInnerListen(fc) { // lb_tou.go; tried again when it fails
		if x, err := engine.ListenLink(net.JoinHostPort(ip, port)); err == nil {
			lns = append(lns, x)
		}
	}
	if len(extra) > 0 {
		logf("lb: also listening on %s (port %s)", strings.Join(extra, ", "), port)
	}
	return engine.MergeListeners(lns...), nil
}

// startLine (b437 F7): the process's first line names what really runs. The
// syslog tag is the first cold start's (a ZDU child inherits the journald
// stream), so after a handover the tag shows an older version than this.
func startLine() string {
	exe, err := os.Executable()
	if err != nil {
		exe = "? (" + err.Error() + ")"
	}
	st := buildStamp()
	if st == "" {
		st = "no build stamp"
	}
	return fmt.Sprintf("start: pid %d binary %s · %s · %s · %s", os.Getpid(), exe, st, runtime.Version(), baseVersion)
}
