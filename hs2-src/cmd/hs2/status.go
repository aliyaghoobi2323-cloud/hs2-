package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/censor"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/encap"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tlscarrier"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tune"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/udpcarrier"
)

// The daemon publishes a small live status file so the installer's tunnel
// manager (and `hs2 status`) can show the connection pattern as it changes —
// how many parallel links are up right now, the count the autopilot wants, what
// it is doing (calibrating / probing / steady / shrinking), and the throughput —
// without parsing the log. It is written atomically every statusInterval to a
// path derived from the config path, so several tunnels never collide.

const statusInterval = 2 * time.Second

// statusRunDir is where live status files live (a tmpfs on a normal system, so
// they never touch the disk and vanish on reboot).
var statusRunDir = "/run/hs2"

// liveStatus is the flat JSON written to the status file. Flat on purpose: the
// installer reads it with the same grep/sed helpers it uses for the config.
type liveStatus struct {
	Role      string  `json:"role"`            // "Iran side" / "Kharej side"
	Dir       string  `json:"dir"`             // direct / reverse
	Carrier   string  `json:"carrier"`         // mtcp / l3mtcp / tls / udp / auto
	Transport string  `json:"transport"`       // human transport label
	Encap     string  `json:"encap,omitempty"` // tun over a datagram pool: its encapsulation (udp, icmp, …)
	Endpoint  string  `json:"endpoint"`        // "listens on ..." / "connects to ..."
	Links     int     `json:"links"`           // live links now
	Target    int     `json:"target"`          // links the autopilot wants
	Min       int     `json:"min"`
	Max       int     `json:"max"`
	Users     int     `json:"users"` // open user connections (see UsersKind)
	Mbit      float64 `json:"mbit"`  // aggregate goodput, Mbit/s
	// Counted: users / flowing / mbit / peak_mbit are this server's own count
	// (every side of this hs2). Absent in a file from an older hs2, whose
	// Kharej side did not count them: displays then say they are counted on
	// the Iran server instead of showing 0.
	Counted  bool   `json:"counted,omitempty"`
	Phase    string `json:"phase"`     // steady/scaling/probing/holding/shrinking; exit: following/listening
	Sat      bool   `json:"sat"`       // some serving link is at its limit
	CertDays int    `json:"cert_days"` // days until the TLS cert expires (-1 if none/unknown)
	PID      int    `json:"pid"`       // the daemon's PID (staleness check)
	Updated  int64  `json:"updated"`   // unix seconds of this write

	// The edge's pool detail (absent on the exit side). "target" counts
	// SERVING links; "links" also includes retiring ones, which take no new
	// connections and close once theirs have ended.
	Serving    *int    `json:"serving,omitempty"`
	Retiring   int     `json:"retiring,omitempty"`
	HeldBy     int     `json:"held_by,omitempty"`     // open connections still on retiring links
	HeldActive int     `json:"held_active,omitempty"` // ... of which moving data
	Flowing    int     `json:"flowing,omitempty"`     // connections actively moving data
	Pressed    int     `json:"pressed,omitempty"`     // serving links at their limit
	CapMbit    float64 `json:"cap_mbit,omitempty"`    // measured per-link limit (absent: none seen)
	PeakMbit   float64 `json:"peak_mbit,omitempty"`   // last minute's peak throughput
	Reason     string  `json:"reason,omitempty"`      // why the pattern is this size
	// Refill: new connections held for a link with room while the pool
	// refills after a start or a total loss, or the last such episode's
	// summary for a few minutes (engine refill hold). Absent: nothing to say.
	Refill     string `json:"refill,omitempty"`
	NextProbeS int    `json:"next_probe_s,omitempty"`
	ExitStats  string `json:"exit_stats,omitempty"` // ok / partial / older exit: ...

	// Link-pool ceiling (pool carriers only; absent otherwise). CfgMax is THIS
	// server's ceiling as it runs (auto: derived from the hardware at start;
	// else max_links). PeerMax is the OTHER server's, as it reported it (0 =
	// not reported). EffMax/LimitBy are the tunnel's effective ceiling and the
	// side that sets it (see effectiveCeiling); 0/"" = not known yet.
	// CeilingText is the rendered line, so the installer menu shows exactly what
	// `hs2 status` shows.
	CfgMax      int    `json:"cfg_max,omitempty"`
	CeilRaw     int    `json:"ceiling_raw,omitempty"`  // the ceiling before a higher min_links lifts it
	CeilMode    string `json:"ceiling_mode,omitempty"` // auto | fixed | default (see linkCeiling)
	Profile     string `json:"profile,omitempty"`      // low | medium | high
	RecMax      int    `json:"rec_max,omitempty"`      // ceiling this hardware suggests (drift check)
	RAMMB       int    `json:"ram_mb,omitempty"`       // detected RAM, MB (for the "why")
	PeerMax     int    `json:"peer_max,omitempty"`
	EffMax      int    `json:"eff_max,omitempty"`
	LimitBy     string `json:"limit_by,omitempty"` // iran | kharej | both
	CeilingText string `json:"ceiling_text,omitempty"`

	// Multipath LB (dialing side): each path's links, target, failures; and
	// the same as one text line.
	LB     []engine.LBPathStat `json:"lb,omitempty"`
	LBText string              `json:"lb_text,omitempty"`
	// The per-path live view, on both sides (engine lbview.go): a row per
	// path (dialing side) or per address this side is reached on
	// (listening side), its totals, which of the two this side is, and the
	// lb mode (fixed | auto). Absent: lb off, or an older hs2.
	LBPaths []engine.LBPathView `json:"lb_paths,omitempty"`
	LBTotal *engine.LBPathView  `json:"lb_total,omitempty"`
	LBSide  string              `json:"lb_side,omitempty"`
	LBMode  string              `json:"lb_mode,omitempty"`
	// HS2_LB_AUTO2 and the listening side: a row per (this IP, the other
	// side's IP) pair where lb_paths merges them, the fast auto's IP
	// verdicts, and the dialing side's path report (its mode and weights,
	// engine lb_report.go); lb_mode_from "peer" when lb_mode is the one the
	// dialing side reported.
	LBPairs    []engine.LBPathView `json:"lb_pairs,omitempty"`
	LBVerdicts []string            `json:"lb_verdicts,omitempty"`
	LBReport   *engine.LBReport    `json:"lb_report,omitempty"`
	LBModeFrom string              `json:"lb_mode_from,omitempty"`
	LBAuto2    bool                `json:"lb_auto2,omitempty"`
	// l494 (lb_drainview.go): the rows summed with a draining old process
	// (ZDU) and the bytes carried from the processes before this one; lb_drain
	// is the old process's share; lb_since the start of the totals (the last
	// cold start). *_all absent: no drain and nothing carried.
	LBPathsAll []lbMergedPath `json:"lb_paths_all,omitempty"`
	LBTotalAll *lbMergedPath  `json:"lb_total_all,omitempty"`
	LBDrain    *lbDrainNote   `json:"lb_drain,omitempty"`
	LBSince    int64          `json:"lb_since,omitempty"`
	// Stage 6 (lbreload.go): where the paths' addresses come from, the last
	// (re)load, and whether the other server reads announcements.
	lbStatus

	// Per-port routing (carriers with user ports; see ports.go): the OTHER
	// server's half of the table as it reported it over a live link.
	// PeerRoutes: "" not reported (yet), "known", "older" (the Kharej server
	// runs an hs2 that does not route by port) or "filtered" (dgtun: its tun
	// does not answer on the tagged port). PortsLines is the rendered
	// table, so the installer shows exactly what `hs2 status` shows.
	PeerRoutes  string   `json:"peer_routes,omitempty"`
	PeerTags    bool     `json:"peer_tags,omitempty"`
	PeerPorts   []int    `json:"peer_ports,omitempty"`
	PeerDefault bool     `json:"peer_default,omitempty"`
	PeerUDP     bool     `json:"peer_udp,omitempty"`
	PeerCut     bool     `json:"peer_cut,omitempty"`
	PortsLines  []string `json:"ports_lines,omitempty"`

	// Datagram tunnels (dgtun): loss of what this side SENDS (the peer
	// reports it), FEC, drops and the policer cap. Absent = 0 / false.
	LossPct         float64 `json:"loss_pct,omitempty"`     // pool-wide, rate-weighted
	MaxLossPct      float64 `json:"max_loss_pct,omitempty"` // worst active carrier
	ParityPct       float64 `json:"parity_pct,omitempty"`   // FEC parity per data byte
	FECAtCeiling    int     `json:"fec_at_ceiling,omitempty"`
	FECRecovered    uint64  `json:"fec_recovered,omitempty"` // received data rebuilt (live carriers)
	FECLost         uint64  `json:"fec_lost,omitempty"`      // received data lost for good
	SendRefused     uint64  `json:"send_refused,omitempty"`  // raw-socket sends the kernel refused (encap.SendRefused)
	RxDropped       uint64  `json:"rx_dropped,omitempty"`
	TunDrops        uint64  `json:"tun_drops,omitempty"`
	TunRead         uint64  `json:"tun_read,omitempty"`
	SentPkts        uint64  `json:"sent_pkts,omitempty"`
	RecvPkts        uint64  `json:"recv_pkts,omitempty"`
	TunWritten      uint64  `json:"tun_written,omitempty"`
	DropNoCarrier   uint64  `json:"drop_no_carrier,omitempty"`
	DropQueueFull   uint64  `json:"drop_queue_full,omitempty"`
	DropAged        uint64  `json:"drop_aged,omitempty"`
	MuteClosed      uint64  `json:"mute_closed,omitempty"`
	TunOffload      bool    `json:"tun_offload,omitempty"`
	TunReads        uint64  `json:"tun_reads,omitempty"`
	TunSegs         uint64  `json:"tun_segs,omitempty"`
	TunWrites       uint64  `json:"tun_writes,omitempty"`
	TunPkts         uint64  `json:"tun_pkts,omitempty"`
	TunMode         string  `json:"tun_mode,omitempty"`
	TunBad          uint64  `json:"tun_bad,omitempty"`
	TunRefused      uint64  `json:"tun_refused,omitempty"`
	Carriers        string  `json:"carriers,omitempty"` // per carrier: see engine dgPool.carrierLine
	ReorderHeld     uint64  `json:"reorder_held,omitempty"`
	ReorderFilled   uint64  `json:"reorder_filled,omitempty"`
	ReorderTimedOut uint64  `json:"reorder_timed_out,omitempty"`
	Policed         bool    `json:"policed,omitempty"`
	PoliceConfirm   bool    `json:"police_confirmed,omitempty"`
	PoliceCapMbit   float64 `json:"police_cap_mbit,omitempty"`
	// The pool's fair share per busy carrier (Mbit/s) and the standing queue
	// its busy carriers see (ms), and the send stage since the last write
	// (engine.PoolStats): what the pacers sent (Mbit/s), the share of the
	// time the writers waited for pacer room, the mean fair-queue wait (ms),
	// the mean socket write (µs) and datagrams per write.
	ShareMbit   float64 `json:"share_mbit,omitempty"`
	BusyQueueMs float64 `json:"busy_queue_ms,omitempty"`
	SendMbit    float64 `json:"send_mbit,omitempty"`
	SendHeldPct float64 `json:"send_held_pct,omitempty"`
	FQWaitMs    float64 `json:"fq_wait_ms,omitempty"`
	WriteUs     float64 `json:"write_us,omitempty"`
	PerWrite    float64 `json:"per_write,omitempty"`

	// Process CPU over the last interval, % of ONE core (a 2-core box can
	// show up to 200), and the core count.
	CPUPct   float64 `json:"cpu_pct"`
	CPUCores int     `json:"cpu_cores"`
	// The whole server over the last interval (hostMeter): CPU busy across
	// all its cores and the softirq / steal shares (% of all cores), its
	// core count, the share of time tasks waited for a core (PSI "some"
	// avg10 / avg60; absent: no PSI in this kernel), whether it is held
	// saturated, and the IP packets the kernel discarded on output since hs2
	// started.
	HostCPUPct      float64  `json:"host_cpu_pct,omitempty"`
	HostSoftirqPct  float64  `json:"host_softirq_pct,omitempty"`
	HostStealPct    float64  `json:"host_steal_pct,omitempty"`
	HostCores       int      `json:"host_cores,omitempty"`
	PSICPU10        *float64 `json:"psi_cpu10,omitempty"`
	PSICPU60        *float64 `json:"psi_cpu60,omitempty"`
	HostSaturated   bool     `json:"host_saturated,omitempty"`
	HostOutDiscards uint64   `json:"host_out_discards,omitempty"`

	// Measurements over the last minute (engine.Observed; see obsWindow).
	// They describe what the tunnel does and change nothing in it. Absent: no
	// such event in the window.
	//   shaper: TLS records per write and the bytes it adds (header and
	//   padding) as % of the data; ctrl RTT: the links' control ping, which
	//   waits behind their traffic; open: a user connection's wait for its
	//   stream; udp queue: bytes waiting on a UDP user flow when a datagram
	//   joins it; exit dials: this server's dials to its targets and, since
	//   start, the failures by cause.
	ObsShapeRecPerWrite float64 `json:"obs_shape_rec_per_write,omitempty"`
	ObsShapeAddPct      float64 `json:"obs_shape_add_pct,omitempty"`
	ObsCtrlRTTP50       float64 `json:"obs_ctrl_rtt_p50_ms,omitempty"`
	ObsCtrlRTTP99       float64 `json:"obs_ctrl_rtt_p99_ms,omitempty"`
	// The same split by link: light — no download-rate user stream and no
	// stripe sub on it (what a light user's link sees); busy — one of those,
	// so the pong waits behind the download (heavy p50 too, for scripts).
	ObsCtrlRTTLightP50 float64 `json:"obs_ctrl_rtt_light_p50_ms,omitempty"`
	ObsCtrlRTTLightP99 float64 `json:"obs_ctrl_rtt_light_p99_ms,omitempty"`
	ObsCtrlRTTHeavyP50 float64 `json:"obs_ctrl_rtt_heavy_p50_ms,omitempty"`
	ObsCtrlRTTHeavyP99 float64 `json:"obs_ctrl_rtt_heavy_p99_ms,omitempty"`
	ObsOpenP50         float64 `json:"obs_open_p50_ms,omitempty"`
	ObsOpenP99         float64 `json:"obs_open_p99_ms,omitempty"`
	ObsOpenErr         uint64  `json:"obs_open_err,omitempty"`
	ObsUDPQueueP99KB   float64 `json:"obs_udp_queue_p99_kb,omitempty"`
	ObsUDPDrops        uint64  `json:"obs_udp_drops,omitempty"`
	ObsExitDials       uint64  `json:"obs_exit_dials,omitempty"`
	ObsExitNoAddr      uint64  `json:"obs_exit_noaddr,omitempty"`
	ObsExitRefused     uint64  `json:"obs_exit_refused,omitempty"`
	ObsExitTimeout     uint64  `json:"obs_exit_timeout,omitempty"`
	ObsExitOther       uint64  `json:"obs_exit_other,omitempty"`
	ObsExitSpread      uint64  `json:"obs_exit_spread,omitempty"`    // since start: dials from the HS2_L552_SRCSPREAD source pool
	ObsExitRotated     uint64  `json:"obs_exit_rotated,omitempty"`   // since start: dials that needed another 127.0.0.x (HS2_EXIT_SRC_ROTATE)
	ObsL3DupSent       uint64  `json:"obs_l3_dup_sent,omitempty"`    // last minute: TUN packets sent over two links (HS2_L3_DUP)
	ObsL3DupDropped    uint64  `json:"obs_l3_dup_dropped,omitempty"` // last minute: second copies dropped
	ObsL3DupSaved      uint64  `json:"obs_l3_dup_saved,omitempty"`   // last minute: packets whose second copy came first
	// HS2_DUP_PATHS, last minute: second copies (TUN packets; mconn light
	// subs) on another path than the first copy, or on the same one.
	ObsL3DupPathOther uint64 `json:"obs_l3_dup_path_other,omitempty"`
	ObsL3DupPathSame  uint64 `json:"obs_l3_dup_path_same,omitempty"`
	ObsMConnPathOther uint64 `json:"obs_mconn_path_other,omitempty"`
	ObsMConnPathSame  uint64 `json:"obs_mconn_path_same,omitempty"`

	// Multi-link connections (HS2_MCONN), now: open connections and their
	// sub-streams by plane (edge; the exit sees only the total).
	MConnOpen      int64 `json:"mconn_open,omitempty"`
	MConnSubsLight int64 `json:"mconn_subs_light,omitempty"`
	MConnSubsBulk  int64 `json:"mconn_subs_bulk,omitempty"`
	MConnSubsExit  int64 `json:"mconn_subs_exit,omitempty"`
	// fx168/fx170: connections reset (RST, not a FIN) because their data was
	// cut: exit targets of an mConn, edge users of an mConn, either end of
	// the one-stream path (ever, since start)
	MConnTargetRst uint64 `json:"mconn_target_rst,omitempty"`
	MConnUserRst   uint64 `json:"mconn_user_rst,omitempty"`
	StreamRst      uint64 `json:"stream_rst,omitempty"`
	// hc183/hc213 half-close (ever, since start; HalfOpen now): see
	// engine.MConnSnap
	HalfCloses      uint64 `json:"half_closes,omitempty"`
	HalfCloseIdles  uint64 `json:"half_close_idles,omitempty"`
	HalfCloseOver   uint64 `json:"half_close_over,omitempty"`
	HalfCloseGone   uint64 `json:"half_close_gone,omitempty"`
	HalfCloseAborts uint64 `json:"half_close_aborts,omitempty"`
	HalfOpen        int64  `json:"half_open,omitempty"`
	// l527: RST ends by cause/size/class (sent; on the exit: the RSTs Iran
	// takes as "reset by peer") and by hint/size/class (recv: the peer's
	// RST; hint wfin = this side had sent its FIN); non-zero only
	RstSent map[string]uint64 `json:"rst_sent,omitempty"`
	RstRecv map[string]uint64 `json:"rst_recv,omitempty"`
	// ... by sending state now (two copies, one sub, heavy), and the moves to
	// heavy in the last minute by rule (standing queue / rate / fast start),
	// and the primary switches of light connections whose primary was stuck.
	MConnDual             int64  `json:"mconn_dual,omitempty"`
	MConnSingle           int64  `json:"mconn_single,omitempty"`
	MConnHeavy            int64  `json:"mconn_heavy,omitempty"`
	ObsMConnHeavyQueue    uint64 `json:"obs_mconn_heavy_queue,omitempty"`
	ObsMConnHeavyRate     uint64 `json:"obs_mconn_heavy_rate,omitempty"`
	ObsMConnHeavyFast     uint64 `json:"obs_mconn_heavy_fast,omitempty"`
	ObsMConnPrimarySwitch uint64 `json:"obs_mconn_primary_switch,omitempty"`
	// HS2_MCONN=lite: lite connections open and on two subs now; upgrades to
	// two subs and upgrades refused by the duplication cap, last minute.
	MConnLiteOpen       int64  `json:"mconn_lite_open,omitempty"`
	MConnLiteDual       int64  `json:"mconn_lite_dual,omitempty"`
	ObsMConnLiteUpgrade uint64 `json:"obs_mconn_lite_upgrade,omitempty"`
	ObsMConnLiteCapped  uint64 `json:"obs_mconn_lite_capped,omitempty"`
	// MConnDupBytes: bytes this side sent as second copies, since start.
	MConnDupBytes uint64 `json:"mconn_dup_bytes,omitempty"`
	// Link health, since start: loss candidates kept by HS2_LOSS_RELATIVE
	// (near the path's median), and second probations refused by
	// HS2_PROBATION_ONCE.
	ObsLossRelKept         uint64 `json:"obs_loss_rel_kept,omitempty"`
	ObsProbationOnceDenied uint64 `json:"obs_probation_once_denied,omitempty"`
	// Since start: the wedge guard's releases of a link's stalled relays, those
	// after which the link received nothing for >= 1 s, and the longest wait.
	ObsWedgeReleases         uint64 `json:"obs_wedge_releases,omitempty"`
	ObsPostReleaseStall      uint64 `json:"obs_post_release_stall,omitempty"`
	ObsPostReleaseStallMaxMs int64  `json:"obs_post_release_stall_max_ms,omitempty"`
	// b449g: totals since start of failed first mconn opens by reason and the one-stream fallback (Iran)
	B449gOpenFail map[string]uint64 `json:"b449g_open_fail,omitempty"`
	// b449j/b449k: totals since start of HS2_B449J_UPGSAFE (a sub dying in the
	// raw upgrade handshake): kept/done per side, the exit's repeated replies,
	// ends at the wait bound, Iran's failed reopens, deaths not kept
	B449jUpgSafe map[string]uint64 `json:"b449j_upgsafe,omitempty"`
	// l523: HS2_L517_CALLDIV totals since start (always while the key is on).
	L517CallDiv map[string]uint64 `json:"l517_calldiv,omitempty"`
	// l523: HS2_L508_V6SHARE per-Iran-address share, configured vs actual (lb only).
	V6Share *v6ShareView `json:"v6share,omitempty"`
	// HS2_SMUX_AUTOWIN: the adaptive smux windows' budget (MiB) — out now, the
	// most ever out, its size — streams holding a grown window now, and since
	// start the doublings, those the budget refused, and the halvings.
	SmuxWinMiB             float64 `json:"smux_win_mib,omitempty"`
	SmuxWinPeakMiB         float64 `json:"smux_win_peak_mib,omitempty"`
	SmuxWinBudgetMiB       float64 `json:"smux_win_budget_mib,omitempty"`
	SmuxWinStreams         int     `json:"smux_win_streams,omitempty"`
	ObsSmuxWinGrows        uint64  `json:"obs_smux_win_grows,omitempty"`
	ObsSmuxWinDenied       uint64  `json:"obs_smux_win_denied,omitempty"`
	ObsSmuxWinShrinks      uint64  `json:"obs_smux_win_shrinks,omitempty"`
	ObsSmuxWinQueueCuts    uint64  `json:"obs_smux_win_queue_cuts,omitempty"`
	ObsSmuxWinNeighborCuts uint64  `json:"obs_smux_win_neighbor_cuts,omitempty"`
	// HS2_SMUX_SMALL_FIRST: small frames written ahead of an earlier queued
	// bulk frame since start (lat58).
	ObsSmuxSmallFirst uint64 `json:"obs_smux_small_first,omitempty"`
	// HS2_SMUX_SENDBATCH (lk179): batched conn writes and the frames in them.
	ObsSmuxSendBatches uint64 `json:"obs_smux_send_batches,omitempty"`
	ObsSmuxSendFrames  uint64 `json:"obs_smux_send_frames,omitempty"`
	// aw163: smux window updates dropped as older than the stream's last
	// (before the fix each stalled its stream for good).
	ObsSmuxStaleUPD uint64 `json:"obs_smux_stale_upd,omitempty"`
	// HS2_MCONN_STRIPE (همیشه، بی‌کلید): اتصال‌های پخش‌شده الان (ایران /
	// گیرندهٔ خارج)، از آغاز: subها، بایت‌های قاعدهٔ stripe و بایت‌های روی
	// subهای غیر primary، تصمیم‌های دروازهٔ فرستنده به تفکیک علت (grow رشد،
	// cut برش برای صف بالای هدف، band صف بین هدف/۲ و هدف، hold نگه‌داشت پس
	// از برش، token سطل سراسری خالی، full باز کامل)، closed تصمیم‌هایی که
	// پهنا ۰ ماند با sub زنده، و در بازهٔ گذشته میانگین/بیشینهٔ پهنا، کمینه/
	// بیشینهٔ صف خام؛ آخرین صف خام، صف پس از کسر پایه، پایه (µs).
	StripeActive   int32  `json:"stripe_active,omitempty"`
	StripeRxActive int32  `json:"stripe_rx_active,omitempty"`
	StripeSubs     uint64 `json:"stripe_subs,omitempty"`
	StripeBytes    uint64 `json:"stripe_bytes,omitempty"`
	StripeSubBytes uint64 `json:"stripe_sub_bytes,omitempty"`
	StripeRefused  uint64 `json:"stripe_refused,omitempty"`
	// b437 F10: connections that reached a stripe of 2,3,..,7,8+ subs (the
	// per-connection log line is kept only from 5)
	StripeReach []uint64 `json:"stripe_reach,omitempty"`
	// b437 F8/F9: call silent-rx episodes (all, with link evidence, without,
	// >= 2 s, >= 5 s, longest ms) and cross-side switch records sent/acted;
	// their per-event lines are kept only for link trouble / long gaps / acts
	DCSilent          uint64  `json:"dc_silent,omitempty"`
	DCSilentLink      uint64  `json:"dc_silent_link,omitempty"`
	DCSilentApp       uint64  `json:"dc_silent_app,omitempty"`
	DCSilent2s        uint64  `json:"dc_silent_2s,omitempty"`
	DCSilent5s        uint64  `json:"dc_silent_5s,omitempty"`
	DCSilentMaxMs     int64   `json:"dc_silent_max_ms,omitempty"`
	XSSent            uint64  `json:"xs_sent,omitempty"`
	XSActed           uint64  `json:"xs_acted,omitempty"`
	DCLogDrop         uint64  `json:"dc_log_drop,omitempty"` // b437 F12: darkcall lines over the 12/min budget
	StripePickNone    uint64  `json:"stripe_pick_none,omitempty"`
	StripeFastChained uint64  `json:"stripe_fast_chained,omitempty"`
	StripeFastEarly   uint64  `json:"stripe_fast_early,omitempty"`
	StripeFastRetry   uint64  `json:"stripe_fast_retry,omitempty"`
	StripeFastRsv     int64   `json:"stripe_fast_reserved,omitempty"`
	StripeFastRefill  uint64  `json:"stripe_fast_refills,omitempty"`
	StripeFastHsKick  uint64  `json:"stripe_fast_hs_kicks,omitempty"`
	StripeFastBump    uint64  `json:"stripe_fast_bumps,omitempty"`
	StripeGrowUnused  uint64  `json:"stripe_grow_unused,omitempty"`
	StripeGrowRate    uint64  `json:"stripe_grow_under_rate,omitempty"`
	StripeGateGrow    uint64  `json:"stripe_gate_grow,omitempty"`
	StripeGateCut     uint64  `json:"stripe_gate_cut,omitempty"`
	StripeGateBand    uint64  `json:"stripe_gate_band,omitempty"`
	StripeGateHold    uint64  `json:"stripe_gate_hold,omitempty"`
	StripeGateToken   uint64  `json:"stripe_gate_token,omitempty"`
	StripeGateFull    uint64  `json:"stripe_gate_full,omitempty"`
	StripeGateClosed  uint64  `json:"stripe_gate_closed,omitempty"`
	StripeGateNoMeas  uint64  `json:"stripe_gate_nomeasure,omitempty"`
	StripeGateDec     uint64  `json:"stripe_gate_decisions,omitempty"`
	StripeWidthAvg    float64 `json:"stripe_width_avg,omitempty"`
	StripeWidthMax    int64   `json:"stripe_width_max,omitempty"`
	StripeLiveAvg     float64 `json:"stripe_live_avg,omitempty"`
	StripeQRawUs      int64   `json:"stripe_q_raw_us,omitempty"`
	StripeQRawMinUs   int64   `json:"stripe_q_raw_min_us,omitempty"`
	StripeQRawMaxUs   int64   `json:"stripe_q_raw_max_us,omitempty"`
	StripeQUs         int64   `json:"stripe_q_us,omitempty"`
	StripeBaseUs      int64   `json:"stripe_base_us,omitempty"`
	StripeBaseLearnUs int64   `json:"stripe_base_learned_us,omitempty"`
	StripeBusyLinks   int64   `json:"stripe_busy_links,omitempty"`
	StripeStepRebase  uint64  `json:"stripe_step_rebase,omitempty"`
	StripeJumpHold    uint64  `json:"stripe_jump_hold,omitempty"`
	// prod73: the queue controllers (kharej HS2_QUEUE_CTL, Iran
	// HS2_QUEUE_CTL_UP): running, caps set / taken off / moved, lanes capped
	// now, their caps together (Mbit/s), lane-time capped (ms).
	QCtlOn        bool    `json:"qctl_on,omitempty"`
	QCtlStarts    uint64  `json:"qctl_caps_started,omitempty"`
	QCtlReleases  uint64  `json:"qctl_caps_released,omitempty"`
	QCtlChanges   uint64  `json:"qctl_cap_changes,omitempty"`
	QCtlCapped    int32   `json:"qctl_capped_now,omitempty"`
	QCtlCapMbit   float64 `json:"qctl_cap_mbit,omitempty"`
	QCtlCappedMs  int64   `json:"qctl_capped_ms,omitempty"`
	QCtlUpOn      bool    `json:"qctl_up_on,omitempty"`
	QCtlUpStarts  uint64  `json:"qctl_up_caps_started,omitempty"`
	QCtlUpRelease uint64  `json:"qctl_up_caps_released,omitempty"`
	QCtlUpChanges uint64  `json:"qctl_up_cap_changes,omitempty"`
	QCtlUpCapped  int32   `json:"qctl_up_capped_now,omitempty"`
	QCtlUpCapMbit float64 `json:"qctl_up_cap_mbit,omitempty"`
	QCtlUpCapMs   int64   `json:"qctl_up_capped_ms,omitempty"`
	// prod73: the cut rescue's light raw checks (all marked / on cut paths),
	// cut copies given to raw conns, refused by the cut bound; stuck-call
	// triggers by gap / busy, weak gaps (no evidence on the path), triggers
	// the old path answered first.
	RescueRawCapped    int64 `json:"rescue_raw_capped,omitempty"`
	RescueRawCappedCut int64 `json:"rescue_raw_capped_cut,omitempty"`
	RescueCutRawCopies int64 `json:"rescue_cut_raw_copies,omitempty"`
	RescueCutRefused   int64 `json:"rescue_cut_refused,omitempty"`
	CallStuckGap       int64 `json:"call_stuck_gap,omitempty"`
	CallStuckBusy      int64 `json:"call_stuck_busy,omitempty"`
	CallStuckGapWeak   int64 `json:"call_stuck_gap_weak,omitempty"`
	CallStuckOldFirst  int64 `json:"call_stuck_old_first,omitempty"`
	// smux autowin (HS2_SMUX_AUTOWIN)
	AWGrows       uint64 `json:"aw_grows,omitempty"`
	AWQueueCuts   uint64 `json:"aw_queue_cuts,omitempty"`
	AWNeighCuts   uint64 `json:"aw_neighbor_cuts,omitempty"`
	AWShareCuts   uint64 `json:"aw_share_cuts,omitempty"`
	AWCeilCuts    uint64 `json:"aw_ceil_cuts,omitempty"`
	AWUsedPeakMiB int64  `json:"aw_used_peak_mib,omitempty"`
	AWStreams     int    `json:"aw_streams,omitempty"`
	AWSubWin      int64  `json:"aw_sub_win,omitempty"`     // HS2_STRIPE_SUB_WIN_MB: stripe subs given the larger window
	AWHeavySubs   int64  `json:"aw_heavy_subs,omitempty"`  // HS2_STRIPE_AW_HEAVY: subs kept adaptive
	AWFloorSubs   int64  `json:"aw_floor_subs,omitempty"`  // HS2_STRIPE_HEAVY_FLOOR_MB: subs whose base was raised
	AWFloorDrops  int64  `json:"aw_floor_drops,omitempty"` // HS2_STRIPE_HEAVY_FLOOR_GATE: floors dropped on a queued probe
	AWStrictCuts  uint64 `json:"aw_strict_cuts,omitempty"` // HS2_STRIPE_AW_HEAVY: light-neighbour cuts of those subs

	// Reality front counters (authed links, fallback splices, reject reasons).
	Reality *tlscarrier.RealityStats `json:"reality,omitempty"`
	// Per-IP fronts (phase 3): the listening side's IPs (kind + reality/tls/cover
	// counters) and the dialing side's paths (kind + "both" fallback state).
	Fronts     []frontIPStatus   `json:"fronts,omitempty"`
	FrontPaths []frontPathStatus `json:"front_paths,omitempty"`

	// UsersKind (ou180): what Users counts — "connections" on the Kharej
	// side (the exit's user connections), "streams" on the Iran side (the
	// pool's streams: with mconn each connection rides 2+ subs; mconn_open
	// has the connections). Absent in an older file.
	UsersKind string `json:"users_kind,omitempty"`
	// Censor is censor351's read-only block (HS2_CENSOR_DETECT; absent when
	// off). Rendered by `hs2 status --censor`; nothing else reads it.
	Censor json.RawMessage `json:"censor,omitempty"`
	// b458: HS2_B457_PICKCAP waits and join delays (mconn_b458_capstat.go).
	B458 *engine.B458Counts `json:"b458_pickcap,omitempty"`
}

// fillAutoWin copies the smux autowin budget counters.
func fillAutoWin(ls *liveStatus) {
	s, ok := engine.SmuxAutoWinStats()
	if !ok {
		return
	}
	ls.AWGrows, ls.AWQueueCuts, ls.AWNeighCuts = s.Grows, s.QueueCuts, s.NeighborCuts
	ls.AWShareCuts, ls.AWCeilCuts, ls.AWUsedPeakMiB, ls.AWStreams = s.ShareCuts, s.CeilCuts, s.Peak>>20, s.Streams
	ls.AWSubWin = engine.StripeSubWinN()
	ls.AWHeavySubs, ls.AWStrictCuts = engine.StripeAWHeavyN(), s.StrictCuts
	ls.AWFloorSubs = engine.StripeHeavyFloorN()
	ls.AWFloorDrops = engine.StripeHeavyFloorDrops()
}

// fillStripe copies the stripe's diagnostics (HS2_MCONN_STRIPE).
// fillDiag73: the prod73 counters (queue controllers, cut rescue, stuck calls).
func fillDiag73(ls *liveStatus) {
	x, u := engine.QueueCtlObserved()
	ls.QCtlOn, ls.QCtlStarts, ls.QCtlReleases, ls.QCtlChanges, ls.QCtlCapped, ls.QCtlCapMbit, ls.QCtlCappedMs = x.On, x.Starts, x.Releases, x.Changes, x.Capped, x.CapMbit, x.CappedMs
	ls.QCtlUpOn, ls.QCtlUpStarts, ls.QCtlUpRelease, ls.QCtlUpChanges, ls.QCtlUpCapped, ls.QCtlUpCapMbit, ls.QCtlUpCapMs = u.On, u.Starts, u.Releases, u.Changes, u.Capped, u.CapMbit, u.CappedMs
	d := engine.Diag73Observed()
	ls.RescueRawCapped, ls.RescueRawCappedCut, ls.RescueCutRawCopies, ls.RescueCutRefused = d.RawCapped, d.RawCappedCut, d.RawCutCopies, d.CutRefused
	ls.CallStuckGap, ls.CallStuckBusy, ls.CallStuckGapWeak, ls.CallStuckOldFirst = d.StuckGap, d.StuckBusy, d.StuckGapWeak, d.StuckOldFirst
}

func fillStripe(ls *liveStatus, s engine.StripeSnap) {
	ls.StripeActive, ls.StripeRxActive, ls.StripeSubs, ls.StripeBytes, ls.StripeSubBytes = s.Active, s.RxActive, s.Subs, s.Bytes, s.SubBytes
	ls.StripeRefused, ls.StripePickNone, ls.StripeGrowUnused, ls.StripeGrowRate = s.Refused, s.PickNone, s.GrowUnused, s.GrowRate
	ls.StripeReach = s.Reach
	ls.DCSilent, ls.DCSilentLink, ls.DCSilentApp, ls.DCSilent2s, ls.DCSilent5s, ls.DCSilentMaxMs = engine.DC254Silent()
	ls.XSSent, ls.XSActed = engine.XS261Counts()
	ls.DCLogDrop = engine.DCLogDrops()
	if c := engine.B458Snapshot(); c != (engine.B458Counts{}) {
		ls.B458 = &c
	}
	ls.StripeFastChained, ls.StripeFastEarly, ls.StripeFastRetry = s.FastChained, s.FastEarly, s.FastRetry
	ls.StripeFastRsv, ls.StripeFastRefill, ls.StripeFastHsKick = s.FastReserved, s.FastRefills, s.FastHsKicks
	ls.StripeFastBump = s.FastBumps
	ls.StripeGateGrow, ls.StripeGateCut, ls.StripeGateBand, ls.StripeGateHold, ls.StripeGateToken, ls.StripeGateFull = s.Grow, s.Cut, s.Band, s.Hold, s.Token, s.Full
	ls.StripeGateClosed, ls.StripeGateNoMeas, ls.StripeGateDec = s.Closed, s.NoMeasure, s.Decisions
	ls.StripeStepRebase = s.StepRebase
	ls.StripeJumpHold = s.JumpHold
	ls.StripeWidthAvg, ls.StripeWidthMax, ls.StripeLiveAvg = s.WAvg, s.WMax, s.LiveAvg
	ls.StripeQRawUs, ls.StripeQRawMinUs, ls.StripeQRawMaxUs, ls.StripeQUs = s.QRawUs, s.QRawMinUs, s.QRawMax, s.QUs
	ls.StripeBaseUs, ls.StripeBaseLearnUs, ls.StripeBusyLinks = s.BaseUs, s.BaseLearnedUs, s.BusyLinks
}

// fillMConn copies the multi-link connection counters (HS2_MCONN).
func fillMConn(ls *liveStatus, m engine.MConnSnap) {
	ls.MConnOpen, ls.MConnSubsLight, ls.MConnSubsBulk, ls.MConnSubsExit = m.Open, m.SubsLight, m.SubsBulk, m.SubsExit
	ls.MConnTargetRst, ls.MConnUserRst, ls.StreamRst = m.TargetRst, m.UserRst, m.StreamRst
	ls.HalfCloses, ls.HalfCloseIdles, ls.HalfCloseOver = m.HalfCloses, m.HalfCloseIdles, m.HalfCloseOver
	ls.HalfCloseGone, ls.HalfCloseAborts, ls.HalfOpen = m.HalfCloseGone, m.HalfCloseAborts, m.HalfOpen
	ls.RstSent, ls.RstRecv = m.RstSent, m.RstRecv // l527
}

// obsWindow turns the engine's ever-growing counters into the last minute's
// figures: it keeps one snapshot per status write and compares the newest
// with the oldest.
type obsWindow struct{ ring []engine.ObsSnap }

const obsWindowLen = int(time.Minute/statusInterval) + 1

func (w *obsWindow) fill(ls *liveStatus, now engine.ObsSnap) {
	w.ring = append(w.ring, now)
	if len(w.ring) > obsWindowLen {
		w.ring = w.ring[len(w.ring)-obsWindowLen:]
	}
	d := now.Sub(w.ring[0])
	ls.ObsShapeRecPerWrite, ls.ObsShapeAddPct, ls.ObsUDPQueueP99KB = 0, 0, 0
	if d.ShapeWrites > 0 && d.ShapeData > 0 {
		ls.ObsShapeRecPerWrite = round1(float64(d.ShapeRecords) / float64(d.ShapeWrites))
		ls.ObsShapeAddPct = round1(float64(d.ShapePad) / float64(d.ShapeData) * 100)
	}
	ms := func(h engine.ObsHistSnap, q float64) float64 {
		v, ok := h.Quantile(q)
		if !ok {
			return 0
		}
		return round1(float64(v) / 1000)
	}
	ls.ObsCtrlRTTP50, ls.ObsCtrlRTTP99 = ms(d.CtrlRTT, 0.5), ms(d.CtrlRTT, 0.99)
	ls.ObsCtrlRTTLightP50, ls.ObsCtrlRTTLightP99 = ms(d.CtrlRTTLight, 0.5), ms(d.CtrlRTTLight, 0.99)
	ls.ObsCtrlRTTHeavyP50, ls.ObsCtrlRTTHeavyP99 = ms(d.CtrlRTTBusy, 0.5), ms(d.CtrlRTTBusy, 0.99)
	ls.ObsOpenP50, ls.ObsOpenP99 = ms(d.OpenLat, 0.5), ms(d.OpenLat, 0.99)
	ls.ObsOpenErr = d.OpenErr
	if v, ok := d.UDPQueued.Quantile(0.99); ok {
		ls.ObsUDPQueueP99KB = round1(float64(v) / 1024)
	}
	ls.ObsUDPDrops = d.UDPDrops
	ls.ObsExitDials = d.ExitDials
	ls.ObsExitNoAddr, ls.ObsExitRefused, ls.ObsExitTimeout, ls.ObsExitOther = now.ExitNoAddr, now.ExitRefused, now.ExitTimeout, now.ExitOther
	ls.ObsExitRotated = now.ExitRotated
	ls.ObsExitSpread = now.ExitSpread
	ls.ObsL3DupSent, ls.ObsL3DupDropped, ls.ObsL3DupSaved = d.L3DupSent, d.L3DupDropped, d.L3DupSaved
	ls.ObsL3DupPathOther, ls.ObsL3DupPathSame = d.L3DupPathOther, d.L3DupPathSame
	ls.ObsMConnPathOther, ls.ObsMConnPathSame = d.MConnPathOther, d.MConnPathSame
	ls.MConnDual, ls.MConnSingle, ls.MConnHeavy = now.MConnDual, now.MConnSingle, now.MConnHeavy
	ls.ObsMConnHeavyQueue, ls.ObsMConnHeavyRate = d.MConnHeavyQueue, d.MConnHeavyRate
	ls.ObsMConnHeavyFast, ls.ObsMConnPrimarySwitch = d.MConnHeavyFast, d.MConnPrimarySwitch
	ls.MConnLiteOpen, ls.MConnLiteDual = now.MConnLiteOpen, now.MConnLiteDual
	ls.ObsMConnLiteUpgrade, ls.ObsMConnLiteCapped = d.MConnLiteUpgrade, d.MConnLiteCapped
	ls.MConnDupBytes = now.MConnDupBytes
	ls.ObsLossRelKept, ls.ObsProbationOnceDenied = now.LossRelKept, now.ProbationOnceDenied
	ls.ObsWedgeReleases, ls.ObsPostReleaseStall, ls.ObsPostReleaseStallMaxMs = now.WedgeReleases, now.PostReleaseStall, now.PostReleaseStallMaxMs
	if o := now.B449gOpen; o != (engine.B449gOpenSnap{}) {
		ls.B449gOpenFail = map[string]uint64{"nopick": o.NoPick, "nomconn": o.NoMConn, "stream": o.Stream, "header": o.Header, "ended": o.Ended,
			"fallback": o.Fallback, "fallback_fail": o.FallbackFail, "late_fail": o.LateFail}
	}
	if u := now.B449jUpg; u != (engine.B449jUpgSnap{}) {
		ls.B449jUpgSafe = b449jUpgMap(u)
	}
	if c := engine.L517CallDivObserved(); c.On { // l523: always, not only in the 60 s call line
		ls.L517CallDiv = map[string]uint64{"marks": c.Marks, "both": c.Both, "iran": c.Iran, "fall": c.Fall, "none": c.None}
	}
}

// fillSmuxWin copies the adaptive smux window budget (HS2_SMUX_AUTOWIN).
func fillSmuxWin(ls *liveStatus) {
	ls.ObsSmuxSmallFirst = engine.SmuxSmallFirstOvertakes()
	ls.ObsSmuxSendBatches, ls.ObsSmuxSendFrames = engine.SmuxSendBatchStats()
	ls.ObsSmuxStaleUPD = engine.SmuxStaleUPDs()
	st, ok := engine.SmuxAutoWinStats()
	if !ok {
		return
	}
	mib := func(b int64) float64 { return round1(float64(b) / (1 << 20)) }
	ls.SmuxWinMiB, ls.SmuxWinPeakMiB, ls.SmuxWinBudgetMiB = mib(st.Used), mib(st.Peak), mib(st.Limit)
	ls.SmuxWinStreams = st.Streams
	ls.ObsSmuxWinGrows, ls.ObsSmuxWinDenied, ls.ObsSmuxWinShrinks = st.Grows, st.Denied, st.Shrinks
	ls.ObsSmuxWinQueueCuts, ls.ObsSmuxWinNeighborCuts = st.QueueCuts, st.NeighborCuts
}

// ctrlRTTLine renders the links' control round trip: light links (what a
// light user's link sees) first, busy links (the pong behind a download)
// apart. A status from before the split has only the whole numbers.
func ctrlRTTLine(ls liveStatus) string {
	light, busy := ls.ObsCtrlRTTLightP50 > 0, ls.ObsCtrlRTTHeavyP50 > 0
	switch {
	case light && busy:
		return fmt.Sprintf("link round trip: light links p50 %.0f · p99 %.0f ms; busy links p99 %.0f ms", ls.ObsCtrlRTTLightP50, ls.ObsCtrlRTTLightP99, ls.ObsCtrlRTTHeavyP99)
	case light:
		return fmt.Sprintf("link round trip: light links p50 %.0f · p99 %.0f ms; no busy link", ls.ObsCtrlRTTLightP50, ls.ObsCtrlRTTLightP99)
	case busy:
		return fmt.Sprintf("link round trip: no light link; busy links p50 %.0f · p99 %.0f ms", ls.ObsCtrlRTTHeavyP50, ls.ObsCtrlRTTHeavyP99)
	case ls.ObsCtrlRTTP50 > 0:
		return fmt.Sprintf("link round trip (control ping, behind the link's traffic) p50 %.0f ms · p99 %.0f ms", ls.ObsCtrlRTTP50, ls.ObsCtrlRTTP99)
	}
	return ""
}

// obsLines renders the measurements for `hs2 status` (nil: nothing measured).
func obsLines(ls liveStatus) []string {
	var out []string
	if ls.ObsShapeRecPerWrite > 0 {
		out = append(out, fmt.Sprintf("shaper %.1f TLS record(s) per write, +%.1f%% bytes (header and padding)", ls.ObsShapeRecPerWrite, ls.ObsShapeAddPct))
	}
	if l := ctrlRTTLine(ls); l != "" {
		out = append(out, l)
	}
	if ls.ObsOpenP50 > 0 || ls.ObsOpenErr > 0 {
		out = append(out, fmt.Sprintf("new connection waits for its stream p50 %.0f ms · p99 %.0f ms · %d not opened", ls.ObsOpenP50, ls.ObsOpenP99, ls.ObsOpenErr))
	}
	if ls.ObsUDPQueueP99KB > 0 || ls.ObsUDPDrops > 0 {
		out = append(out, fmt.Sprintf("udp flows: p99 %.1f KB queued behind their link · %d datagram(s) dropped (queue full)", ls.ObsUDPQueueP99KB, ls.ObsUDPDrops))
	}
	if ls.ObsLossRelKept > 0 || ls.ObsProbationOnceDenied > 0 {
		out = append(out, fmt.Sprintf("link health, since start: %d loss verdict(s) withheld near the path's median (HS2_LOSS_RELATIVE) · %d second probation(s) refused (HS2_PROBATION_ONCE)", ls.ObsLossRelKept, ls.ObsProbationOnceDenied))
	}
	if ls.SmuxWinBudgetMiB > 0 {
		out = append(out, fmt.Sprintf("adaptive smux windows (HS2_SMUX_AUTOWIN): %.1f MiB of %.0f MiB granted now (peak %.1f) to %d stream(s) · since start %d doubling(s), %d refused by the budget, %d shrink(s) (%d for a queue on the links, %d for a light user on the same link)", ls.SmuxWinMiB, ls.SmuxWinBudgetMiB, ls.SmuxWinPeakMiB, ls.SmuxWinStreams, ls.ObsSmuxWinGrows, ls.ObsSmuxWinDenied, ls.ObsSmuxWinShrinks, ls.ObsSmuxWinQueueCuts, ls.ObsSmuxWinNeighborCuts))
	}
	if ls.ObsWedgeReleases > 0 || ls.ObsPostReleaseStall > 0 {
		out = append(out, fmt.Sprintf("wedge guard, since start: %d release(s) of a link's stalled relays · %d followed by >= 1 s with nothing received on the link (longest %d ms)", ls.ObsWedgeReleases, ls.ObsPostReleaseStall, ls.ObsPostReleaseStallMaxMs))
	}
	if ls.ObsL3DupSent > 0 || ls.ObsL3DupDropped > 0 {
		out = append(out, fmt.Sprintf("tun dup (HS2_L3_DUP), last minute: %d packet(s) sent over two links · %d second copies dropped · %d saved by the second link (it came first)", ls.ObsL3DupSent, ls.ObsL3DupDropped, ls.ObsL3DupSaved))
	}
	if ls.ObsL3DupPathOther+ls.ObsL3DupPathSame+ls.ObsMConnPathOther+ls.ObsMConnPathSame > 0 {
		out = append(out, fmt.Sprintf("second copies by path (HS2_DUP_PATHS), last minute: tun %d on another path · %d on the same · mconn subs %d on another path · %d on the same",
			ls.ObsL3DupPathOther, ls.ObsL3DupPathSame, ls.ObsMConnPathOther, ls.ObsMConnPathSame))
	}
	if ls.MConnOpen > 0 || ls.MConnSubsLight+ls.MConnSubsBulk+ls.MConnSubsExit > 0 {
		s := fmt.Sprintf("multi-link connections (HS2_MCONN): %d open", ls.MConnOpen)
		if ls.MConnSubsLight+ls.MConnSubsBulk > 0 {
			s += fmt.Sprintf(" · sub-streams %d on light links, %d on bulk links", ls.MConnSubsLight, ls.MConnSubsBulk)
		}
		if ls.MConnSubsExit > 0 {
			s += fmt.Sprintf(" · %d sub-streams", ls.MConnSubsExit)
		}
		if ls.MConnLiteOpen > 0 || ls.ObsMConnLiteUpgrade > 0 || ls.ObsMConnLiteCapped > 0 {
			s += fmt.Sprintf(" · lite: %d open, %d on two subs, last minute %d upgrade(s), %d refused by the cap", ls.MConnLiteOpen, ls.MConnLiteDual, ls.ObsMConnLiteUpgrade, ls.ObsMConnLiteCapped)
		}
		out = append(out, s)
	}
	if fails := ls.ObsExitNoAddr + ls.ObsExitRefused + ls.ObsExitTimeout + ls.ObsExitOther; ls.ObsExitDials > 0 || fails > 0 {
		s := fmt.Sprintf("exit dials %d in the last minute", ls.ObsExitDials)
		if fails > 0 {
			s += fmt.Sprintf(" · failed since start: %d no free local port (EADDRNOTAVAIL), %d refused, %d timed out, %d other", ls.ObsExitNoAddr, ls.ObsExitRefused, ls.ObsExitTimeout, ls.ObsExitOther)
		}
		if ls.ObsExitRotated > 0 {
			s += fmt.Sprintf(" · %d got through from another 127.0.0.x after the ports ran out", ls.ObsExitRotated)
		} else if ls.ObsExitNoAddr > 0 {
			s += " — the local ports to the target ran out: HS2_EXIT_SRC_ROTATE=1 lets these dial from another 127.0.0.x"
		}
		out = append(out, s)
	}
	return out
}

// statusPath maps a config path to its live status file. It is deterministic
// and collision-free (the absolute config path is sanitised into the name), so
// the daemon writing it and the manager reading it always agree.
func statusPath(cfgPath string) string {
	abs, err := filepath.Abs(cfgPath)
	if err != nil {
		abs = cfgPath
	}
	name := strings.TrimLeft(abs, "/")
	name = strings.NewReplacer("/", "-", " ", "_").Replace(name)
	return filepath.Join(statusRunDir, name+".status.json")
}

// warmPath is where the edge keeps its last link target across restarts (next
// to the status file; unlike it, kept when the daemon stops). The run dir is a
// tmpfs, so a reboot starts cold.
func warmPath(cfgPath string) string {
	return strings.TrimSuffix(statusPath(cfgPath), ".status.json") + ".warm"
}

// warmMaxAge: a warm file up to this old gives its full value; up to
// warmOldAge, half of it (still well above the cold start); older, it is
// ignored — the tunnel was down long enough that the old load says nothing
// about the next one.
//
// ou180: was 15 min. The file is renewed only while the daemon runs, so an
// outage longer than that — production: a deploy whose binary was missing
// kept the unit failing for 22 min — brought the edge back at the cold
// 8 links in the evening (prod needs ~60-130): every user reconnecting at
// once onto a pool ~15x too small.
const (
	warmMaxAge = time.Hour
	warmOldAge = 3 * time.Hour
)

// readWarm returns the link target the edge had before a restart (0: none,
// or too old; halved past warmMaxAge).
func readWarm(cfgPath string) int {
	p := warmPath(cfgPath)
	st, err := os.Stat(p)
	age := time.Duration(0)
	if err == nil {
		age = time.Since(st.ModTime())
	}
	if err != nil || age > warmOldAge {
		return 0
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil || n < 1 {
		return 0
	}
	if age > warmMaxAge {
		n = max(n/2, 1)
	}
	return n
}

// warmWriter keeps the warm file current: on every change of the target, and
// at least once a minute so its age says the tunnel was up.
type warmWriter struct {
	path  string
	last  int
	at    time.Time
	start time.Time     // the process start: nothing is written before after
	after time.Duration // warmAfter, taken when the writer is made
}

// warmAfter: the warm file is written only once this process has run this
// long — until then the target is the one it started with (the file's own
// value), and a crash loop would renew a high value forever instead of
// letting it age out.
var warmAfter = time.Minute

func (w *warmWriter) note(target int) {
	if target < 1 || time.Since(w.start) < w.after || (target == w.last && time.Since(w.at) < time.Minute) {
		return
	}
	if writeFileAtomicMode(w.path, []byte(strconv.Itoa(target)+"\n"), runFileMode()) == nil { // sec370: 0600
		w.last, w.at = target, time.Now()
	}
}

// startStatusWriter publishes the live pattern to the status file every tick
// until ctx ends, then removes the file. stats returns the current snapshot.
func startStatusWriter(ctx context.Context, fc fileConfig, cfgPath string, stats engine.StatsFn) {
	path := statusPath(cfgPath)
	// censor351 (step-3 F2, rel69r-rc6): detect and log only; no reaction.
	// Default on both sides (Kharej since rel69r-rc8); HS2_CENSOR_DETECT=0/1
	// on a host overrides its side's default.
	if fc.Mode == "dial" {
		censor.Init(censor.SideIran, log.Printf)
	} else {
		censor.Init(censor.SideKharej, log.Printf)
	}
	if err := os.MkdirAll(statusRunDir, runDirMode()); err != nil { // sec370: 0700
		return // /run not writable (unusual); the manager falls back to `ss`
	}
	syncRunShared() // b376/b378: tell doctor/installer whether this box runs shared
	// The cores this process can use (the cgroup quota, GOMAXPROCS): the same
	// number the ceiling is computed from, so the status's "why" text and the
	// CPU meter agree with it (runtime.NumCPU() is the host's under a quota).
	_, hwCores := detectHW()
	cpu := &cpuMeter{logf: func(f string, a ...any) { log.Printf(f, a...) }, cores: hwCores}
	host := &hostMeter{proc: "/proc", logf: log.Printf}
	base := liveStatus{
		Role: role(fc), Dir: direction(fc), Carrier: carrierName(fc),
		Transport: transportLabel(fc), Endpoint: endpointLabel(fc), PID: os.Getpid(),
	}
	if carrierName(fc) == "dgtun" {
		base.Encap = strings.ToLower(strings.TrimSpace(encapName(fc)))
	}
	// The ceiling this server runs with is fixed for the life of the process
	// (auto is derived from the hardware once, at start), so it is computed
	// once here; only the other server's number and the effective ceiling move.
	if hasLinkPool(fc) {
		ramMB, cpus := detectHW()
		_, base.CfgMax, _ = linkEnvelope(fc)
		base.CeilRaw, base.CeilMode, base.Profile = linkCeiling(fc)
		base.RecMax, base.RAMMB = tune.RecommendedMaxLinks(ramMB, cpus), ramMB
	}
	warm := &warmWriter{path: warmPath(cfgPath), start: time.Now(), after: warmAfter}
	tcpMem := &tcpMemWatch{proc: "/proc", logf: log.Printf}
	ow := &obsWindow{}
	dv := newLBDrainView(cfgPath)
	dw := &lbDrainWriter{path: lbDrainPath(cfgPath)}
	var dwMu sync.Mutex
	drainWrite := func(final bool) {
		dwMu.Lock()
		defer dwMu.Unlock()
		if dw.since == 0 {
			dv.mu.Lock()
			dw.since = dv.since()
			dv.mu.Unlock()
		}
		dw.write(stats(), final)
	}
	fin := func() {
		if lbStatusElsewhere() {
			drainWrite(true)
		}
	}
	lbDrainFinal.Store(&fin)
	write := func() {
		if lbStatusElsewhere() { // ZDU B6: the new process owns the status and the *.warm file (l494: from GO)
			drainWrite(false) // l494: this old process's own rows, for the new one to add
			return
		}
		tcpMem.check()
		s := stats()
		ls := base
		ls.Links, ls.Target, ls.Min, ls.Max = s.Links, s.Target, s.Min, s.Max
		if len(s.LB) > 0 {
			ls.LB, ls.LBText = s.LB, engine.LBLine(s.LB)
		}
		ls.lbStatus = lbStatusNow()
		if rs := tlscarrier.RealityStatsNow(); fc.Front.NormKind() == tlscarrier.FrontReality || rs.Authed+rs.FallbackConns > 0 || len(rs.Rejected) > 0 {
			ls.Reality = &rs
		}
		ls.Fronts, ls.FrontPaths = frontStatusNow(), frontPathsNow(lbCur(fc))
		if len(s.Paths) > 0 {
			ls.LBPaths, ls.LBTotal, ls.LBSide = s.Paths, s.PathTotal, s.PathSide
			ls.LBMode = lbModeName(lbCur(fc))
			ls.LBPairs, ls.LBVerdicts, ls.LBReport = s.Pairs, s.Verdicts, s.Report
			ls.LBAuto2 = engine.LBAuto2On() && ls.LBMode == "auto"
			dv.apply(&ls, zduHandedOver.Load())                        // l494: + a draining old process, carried totals
			ls.V6Share = v6ShareOf(ls.LBPaths, ls.Role == "Iran side") // l523 (lb_l523_v6log.go)
			v6log.note(ls.V6Share, time.Now())
			if s.Report != nil && s.PathSide == "listen" {
				ls.LBMode, ls.LBModeFrom = "fixed", "peer"
				if s.Report.Auto {
					ls.LBMode = "auto"
				}
				ls.LBAuto2 = s.Report.Auto2
			}
		}
		if ls.CfgMax > 0 {
			ls.PeerMax = s.PeerMax
			ls.EffMax, ls.LimitBy = effectiveCeiling(fc.Mode == "dial", fc.Reverse, ls.CfgMax, ls.PeerMax)
			ls.CPUCores = hwCores // the "why" below names the cores
			ls.CeilingText = ceilingLine(ls)
		}
		if hasUserPorts(fc) {
			fillPeerRoutes(&ls, s.Routes)
			ls.PortsLines = portLines(fc, viewOf(ls, true))
		}
		ls.Users, ls.Mbit, ls.Sat = s.Users, round1(s.MbitPerS), s.Saturated
		ls.UsersKind = "streams"
		if ls.Role == "Kharej side" {
			ls.UsersKind = "connections"
		}
		ls.Counted, ls.Flowing, ls.PeakMbit = s.Counted, s.Flowing, round1(s.PeakMbit)
		if s.Phase != "" {
			ls.Phase = s.Phase
		}
		if s.Max > 0 && s.Phase != "following" && s.Phase != "listening" { // the edge's pool
			warm.note(s.Target)
			serving := s.Serving
			ls.Serving = &serving
			ls.Retiring, ls.HeldBy, ls.HeldActive = s.Retiring, s.HeldBy, s.HeldActive
			ls.Pressed = s.Pressed
			ls.CapMbit = round1(s.CapMbit)
			ls.Reason, ls.NextProbeS, ls.ExitStats = s.Reason, s.NextProbeS, s.ExitStats
			ls.Refill = s.Refill
		}
		if s.Datagram {
			ls.LossPct, ls.MaxLossPct, ls.ParityPct = s.LossPct, s.MaxLossPct, s.ParityPct
			ls.FECAtCeiling, ls.FECRecovered, ls.FECLost = s.FECAtCeiling, s.FECRecovered, s.FECLost
			ls.SendRefused, ls.RxDropped, ls.TunDrops = encap.SendRefused(), s.RxDropped, s.TunDrops
			ls.Policed, ls.PoliceConfirm, ls.PoliceCapMbit = s.Policed, s.PoliceConfirm, s.PoliceCapMbit
			ls.TunRead, ls.SentPkts, ls.RecvPkts, ls.TunWritten = s.TunRead, s.SentPkts, s.RecvPkts, s.TunWritten
			ls.DropNoCarrier, ls.DropQueueFull, ls.DropAged, ls.Carriers = s.DropNoCarrier, s.DropQueueFull, s.DropAged, s.Carriers
			ls.MuteClosed = s.MuteClosed
			ls.TunOffload, ls.TunReads, ls.TunSegs, ls.TunWrites, ls.TunPkts = s.TunOffload, s.TunReads, s.TunSegs, s.TunWrites, s.TunPkts
			ls.TunMode, ls.TunBad, ls.TunRefused = s.TunMode, s.TunBad, s.TunRefused
			ls.ReorderHeld, ls.ReorderFilled, ls.ReorderTimedOut = s.ReorderHeld, s.ReorderFilled, s.ReorderTimedOut
			ls.ShareMbit, ls.BusyQueueMs = s.ShareMbit, s.BusyQueueMs
			ls.SendMbit, ls.SendHeldPct, ls.FQWaitMs, ls.WriteUs, ls.PerWrite = s.SendMbit, s.SendHeldPct, s.FQWaitMs, s.WriteUs, s.PerWrite
		}
		ls.CPUPct, ls.CPUCores = cpu.sample(), hwCores
		hs := host.sample(ls.CPUPct)
		ls.HostCPUPct, ls.HostSoftirqPct, ls.HostStealPct, ls.HostCores = hs.BusyPct, hs.SoftirqPct, hs.StealPct, hs.Cores
		ls.PSICPU10, ls.PSICPU60, ls.HostSaturated, ls.HostOutDiscards = hs.PSI10, hs.PSI60, hs.Saturated, hs.OutDiscards
		// Let the data path know the whole server is CPU-starved: a stage-limited
		// pacer then catches up after the scheduler puts it aside (pacerSatCredit),
		// instead of sending under its rate on an asymmetrically loaded box.
		udpcarrier.SetHostSaturated(hs.Saturated)
		ow.fill(&ls, engine.Observed())
		fillAutoWin(&ls)
		fillMConn(&ls, engine.MConnObserved())
		fillSmuxWin(&ls)
		fillStripe(&ls, engine.StripeObserved())
		fillDiag73(&ls)
		if censor.Active() {
			var opens uint64
			for _, v := range engine.Observed().OpenLat {
				opens += v
			}
			censor.NoteUsers(opens) // M6 domestic witness (read-only copy)
		}
		ls.Censor = censor.StatusJSON()
		if l := censor.PeerLogLine(time.Now()); l != "" {
			log.Print(l) // b429: abort-report path counters, at most every 10 min, only on change
		}
		ls.CertDays = firstCertExpiryDays()
		ls.Updated = time.Now().Unix()
		writeStatusFile(path, ls)
	}
	go func() {
		t := time.NewTicker(statusInterval)
		defer t.Stop()
		write()
		for {
			select {
			case <-ctx.Done():
				if !lbStatusElsewhere() { // a draining old process leaves the new one's file
					os.Remove(path)
				}
				return
			case <-t.C:
				write()
			}
		}
	}()
}

// cpuMeter measures this process's CPU (utime + stime from /proc/self/stat)
// between samples, as % of one core, and logs when the daemon itself becomes
// the bottleneck — it uses nearly all the cores it has for several samples in a
// row — and when it no longer is.
type cpuMeter struct {
	logf     func(string, ...any)
	cores    int // 0 = runtime.NumCPU() (tests set it)
	lastT    time.Time
	lastTick uint64
	hot      int
	logged   bool
}

// clkTck is USER_HZ, 100 on every Linux the binary targets.
const clkTck = 100

func (m *cpuMeter) sample() float64 {
	b, err := os.ReadFile("/proc/self/stat")
	if err != nil {
		return 0
	}
	// fields after the ")" of comm: state is field 3; utime/stime are 14/15
	f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:]))
	if len(f) < 13 {
		return 0
	}
	ut, _ := strconv.ParseUint(f[11], 10, 64)
	st, _ := strconv.ParseUint(f[12], 10, 64)
	now, tick := time.Now(), ut+st
	defer func() { m.lastT, m.lastTick = now, tick }()
	if m.lastT.IsZero() {
		return 0
	}
	pct := float64(tick-m.lastTick) / clkTck / now.Sub(m.lastT).Seconds() * 100
	pct = float64(int(pct*10+0.5)) / 10
	cores := float64(runtime.NumCPU())
	if m.cores > 0 {
		cores = float64(m.cores)
	}
	switch {
	case pct >= 90*cores:
		if m.hot++; m.hot >= 3 && !m.logged {
			m.logged = true
			m.logf("cpu: hs2 is using %.0f%% of its %d core(s) — the CPU is the bottleneck now, not the path (a bigger VPS, or fewer/other carriers, would carry more)", pct, int(cores))
		}
	case pct < 70*cores:
		m.hot = 0
		if m.logged {
			m.logged = false
			m.logf("cpu: back to %.0f%% of %d core(s) — no longer the bottleneck", pct, int(cores))
		}
	}
	return pct
}

// writeStatusFile writes the status atomically (temp file + rename) so a reader
// never sees a half-written file.
func writeStatusFile(path string, ls liveStatus) {
	b, err := json.Marshal(ls)
	if err != nil {
		return
	}
	writeFileAtomicMode(path, b, runFileMode()) // sec370: 0600 (HS2_RUN_SHARED=1: 0644)
}

// statusCmd implements `hs2 status -c config [--watch]`: it reads the live
// status file the running daemon publishes and prints a one-screen dashboard.
func statusCmd(args []string) {
	fs := flag.NewFlagSet("status", flag.ExitOnError)
	cfgPath := fs.String("c", "", "config file (JSON)")
	watch := fs.Bool("watch", false, "refresh continuously")
	cens := fs.Bool("censor", false, "show the censor351 detector block (detect and log only)")
	fs.Parse(args)
	if *cfgPath == "" {
		fmt.Println("usage: hs2 status -c config.json [--watch] [--censor]")
		os.Exit(2)
	}
	path := statusPath(*cfgPath)
	if *cens {
		printCensor(path)
		return
	}
	if !*watch {
		printStatus(path)
		return
	}
	for {
		fmt.Print("\033[H\033[2J") // clear
		printStatus(path)
		time.Sleep(statusInterval)
	}
}

func printStatus(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Println("no live status yet (is the tunnel running? — the status file appears a few seconds after start)")
		return
	}
	var ls liveStatus
	if json.Unmarshal(b, &ls) != nil {
		fmt.Println("status file is unreadable")
		return
	}
	age := time.Now().Unix() - ls.Updated
	stale := ""
	if age > 6 {
		stale = fmt.Sprintf("  (stale: last updated %ds ago — tunnel may be down)", age)
	}
	fmt.Printf("hs2 — %s · %s · %s%s\n", ls.Role, ls.Dir, ls.Transport, stale)
	fmt.Printf("  %s\n", ls.Endpoint)
	fmt.Printf("  links:      %s\n", patternLine(ls))
	if c := ceilingLine(ls); c != "" {
		fmt.Printf("  ceiling:    %s\n", c)
	}
	if d := driftLine(ls); d != "" {
		fmt.Printf("  ceiling:    note — %s\n", d)
	}
	if w := whyLine(ls); w != "" {
		fmt.Printf("  why:        %s\n", w)
	}
	if ls.Refill != "" {
		fmt.Printf("  refill:     %s\n", ls.Refill)
	}
	if pl := lbPathLines(ls); len(pl) > 0 {
		for i, l := range pl {
			if i == 0 {
				fmt.Printf("  paths:      %s\n", l)
			} else {
				fmt.Printf("              %s\n", l)
			}
		}
	} else if ls.LBText != "" {
		fmt.Printf("  paths:      %s\n", ls.LBText)
	}
	if t := lbStatusLine(ls.lbStatus); t != "" {
		fmt.Printf("  lb source:  %s\n", t)
	}
	for _, t := range touLines(ls.lbStatus) {
		fmt.Printf("  carrier:    %s\n", t)
	}
	for i, l := range ls.PortsLines {
		if i == 0 {
			fmt.Printf("  ports:      %s\n", l)
		} else {
			fmt.Printf("              %s\n", l)
		}
	}
	if ls.Users > 0 || ls.Mbit > 0 || ls.Role == "Kharej side" {
		fmt.Printf("  traffic:    %s\n", trafficLine(ls))
	}
	if ls.ExitStats != "" && ls.ExitStats != "ok" {
		fmt.Printf("  exit stats: %s\n", ls.ExitStats)
	}
	if strings.HasPrefix(ls.Carrier, "dgtun") || ls.LossPct > 0 || ls.ParityPct > 0 || ls.Policed {
		fmt.Printf("  loss:       %.1f%% of what this side sends (worst carrier %.1f%%)\n", ls.LossPct, ls.MaxLossPct)
		fec := fmt.Sprintf("parity %.0f%% of data", ls.ParityPct)
		if ls.FECAtCeiling > 0 {
			fec += fmt.Sprintf(" — at its ceiling on %d carrier(s)", ls.FECAtCeiling)
		}
		fmt.Printf("  fec:        %s · received: %d rebuilt, %d lost\n", fec, ls.FECRecovered, ls.FECLost)
		if ls.Policed && ls.PoliceConfirm {
			fmt.Printf("  policer:    confirmed on the path — whole pool held at %.1f Mbit/s (re-probes slowly)\n", ls.PoliceCapMbit)
		} else if ls.Policed {
			fmt.Printf("  policer:    suspected — testing with the whole pool capped at %.1f Mbit/s\n", ls.PoliceCapMbit)
		}
		fmt.Printf("  packets:    tun→carriers %d read, %d sent · carriers→tun %d received, %d written\n", ls.TunRead, ls.SentPkts, ls.RecvPkts, ls.TunWritten)
		if ls.SendRefused+ls.RxDropped+ls.TunDrops > 0 {
			fmt.Printf("  drops:      no carrier %d · carrier queue full %d · waited >50 ms %d · refused by the kernel %d · receive queue %d\n",
				ls.DropNoCarrier, ls.DropQueueFull, ls.DropAged, ls.SendRefused, ls.RxDropped)
		}
		if l := poolLine(ls); l != "" {
			fmt.Printf("  pool:       %s\n", l)
		}
		if l := sendingLine(ls); l != "" {
			fmt.Printf("  sending:    %s\n", l)
		}
		switch {
		case ls.TunOffload:
			fmt.Printf("  tun:        TCP offload on · %s\n", offloadLine(ls))
		case ls.TunMode != "":
			fmt.Printf("  tun:        %s\n", ls.TunMode)
		}
		if ls.MuteClosed > 0 {
			fmt.Printf("  mute:       %d carrier(s) closed and replaced after hearing nothing while the others did (their own way through was cut)\n", ls.MuteClosed)
		}
		if ls.Carriers != "" {
			fmt.Printf("  carriers:   %s\n              (id:state:sent/loss rRATE/bwBTLBW Mbit, flags P=pushing S=startup C=held by its send stage (CPU/socket) M=mute, sSENT Mbit, qQUEUE/SRTT ms)\n", ls.Carriers)
		}
		if ls.ReorderHeld > 0 {
			fmt.Printf("  reorder:    %d segments held behind a gap; %d gaps filled in order, %d released after the hold\n",
				ls.ReorderHeld, ls.ReorderFilled, ls.ReorderTimedOut)
		}
	}
	if ls.CPUCores > 0 {
		fmt.Printf("  cpu:        %s\n", cpuLine(ls))
	}
	for i, l := range obsLines(ls) {
		if i == 0 {
			fmt.Printf("  measured:   %s (last minute)\n", l)
		} else {
			fmt.Printf("              %s\n", l)
		}
	}
	if ls.HostOutDiscards > 0 {
		fmt.Printf("  net:        %d outgoing IP packet(s) discarded on this server since hs2 started (Ip OutDiscards, every program: a full interface queue, a firewall's drop — and on an icmp listener the kernel's own reply to each tunnel packet, which the tunnel suppresses; this tunnel's own queue drops over icmp are in drops: \"refused by the kernel\")\n", ls.HostOutDiscards)
	}
	if ls.CertDays >= 0 {
		fmt.Printf("  certificate: valid for %d more day(s)%s\n", ls.CertDays, certWarn(ls.CertDays))
	}
}

func certWarn(days int) string {
	if days <= 7 {
		// Not "certbot renews automatically": a DNS-01 (--manual) certificate
		// never does. hs2 doctor's "cert renewal" check says which this is.
		return "  (renew it now — see 'hs2 doctor' (cert renewal); a renewed cert hot-reloads, no restart)"
	}
	return ""
}

// patternLine renders the live parallel-link pattern, e.g.
// "7 up = 5 serving + 2 retiring / target 5 (shrinking, range 2–32)".
func patternLine(ls liveStatus) string {
	if ls.Max == 0 { // exit side with no envelope of its own
		return fmt.Sprintf("%d up (%s)", ls.Links, ls.Phase)
	}
	s := fmt.Sprintf("%d up", ls.Links)
	if ls.Serving != nil && ls.Retiring > 0 {
		s += fmt.Sprintf(" = %d serving + %d retiring", *ls.Serving, ls.Retiring)
	}
	serving := ls.Links
	if ls.Serving != nil {
		serving = *ls.Serving
	}
	if ls.Target != serving {
		s += fmt.Sprintf(" / target %d", ls.Target)
		// Reverse: the Kharej exit clamps the target to its own max, so a
		// target above it is not what will run — say so (display only).
		if ls.Dir == "reverse" && ls.Role == "Iran side" && ls.LimitBy == "kharej" && ls.EffMax > 0 && ls.Target > ls.EffMax {
			s += fmt.Sprintf(", capped at %d by the Kharej server", ls.EffMax)
		}
	}
	s += fmt.Sprintf(" (%s, range %d–%d)", ls.Phase, ls.Min, ls.Max)
	return s
}

// effectiveCeiling is the link-pool ceiling the tunnel actually runs under,
// from this server's ceiling (own) and the other server's (peer, 0 = not
// reported), and the side that sets it ("iran", "kharej" or "both"). It follows
// the engine exactly:
//
//   - direct: the Iran server's ceiling alone — it dials, and the Kharej exit
//     accepts every link it dials (the exit's max_links is not applied);
//   - reverse: the lower of the two — the Iran edge clamps its target to its
//     own max, and the Kharej exit clamps that target to ITS own max.
//
// When the answer depends on a number not reported yet it returns 0, "".
func effectiveCeiling(iran, reverse bool, own, peer int) (int, string) {
	me, other := "kharej", "iran"
	if iran {
		me, other = "iran", "kharej"
	}
	switch {
	case !reverse && iran:
		return own, "iran"
	case !reverse:
		if peer > 0 {
			return peer, "iran"
		}
		return 0, ""
	case peer <= 0:
		return 0, ""
	case own < peer:
		return own, me
	case peer < own:
		return peer, other
	default:
		return own, "both"
	}
}

// ceilingWhy describes this server's own ceiling: auto from the hardware,
// fixed by max_links, or the historical default when max_links is not set.
func ceilingWhy(ls liveStatus) string {
	hw := ls.Profile + " profile"
	if ls.RAMMB > 0 && ls.CPUCores > 0 {
		hw = tune.MaxLinksReason(ls.RAMMB, ls.CPUCores)
	}
	var how string
	switch ls.CeilMode {
	case ceilAuto:
		how = "auto — " + hw
	case ceilICMP:
		how = fmt.Sprintf("tun over icmp: one echo id per carrier between the same two IPs — more than %d add no bandwidth", icmpMaxLinks)
	case ceilDefault:
		how = "the default — max_links not set; " + hw
	default:
		how = "fixed by max_links; " + hw
	}
	if raw := ls.CeilRaw; raw > 0 && raw != ls.CfgMax {
		// min_links is above the ceiling: the envelope lifts it to min_links.
		return fmt.Sprintf("%d (raised to min_links; the ceiling itself is %d: %s)", ls.CfgMax, raw, how)
	}
	return fmt.Sprintf("%d (%s)", ls.CfgMax, how)
}

// ceilingLine renders the tunnel's link-pool ceiling exactly, from THIS
// server's point of view: the effective number, the side that sets it, and
// both servers' own ceilings where they matter. "" when the carrier has no
// pool (or the status file predates this field).
func ceilingLine(ls liveStatus) string {
	if ls.CfgMax == 0 {
		return ""
	}
	iran := ls.Role == "Iran side"
	otherName := "the Iran server"
	if iran {
		otherName = "the Kharej server"
	}
	own := ceilingWhy(ls)
	switch {
	case ls.Dir != "reverse" && iran:
		s := fmt.Sprintf("%d links — in direct mode this (Iran) server alone sets it; this server: %s", ls.EffMax, own)
		if ls.PeerMax > 0 {
			s += fmt.Sprintf("; the Kharej server's max_links (%d) does not apply in direct mode", ls.PeerMax)
		}
		return s
	case ls.Dir != "reverse":
		if ls.EffMax > 0 {
			return fmt.Sprintf("%d links — set by the Iran server (direct mode); this server's own ceiling, %s, does not apply here", ls.EffMax, own)
		}
		return fmt.Sprintf("set by the Iran server (direct mode) — %s; this server's own ceiling, %s, does not apply here", unreported(ls, "the Iran server"), own)
	case ls.EffMax == 0:
		return fmt.Sprintf("at most %d links — this server: %s; %s — the lower of the two applies", ls.CfgMax, own, unreported(ls, otherName))
	}
	who := "both servers allow the same"
	switch {
	case ls.LimitBy == "both":
	case (ls.LimitBy == "iran") == iran:
		who = "limited by this server"
	default:
		who = "limited by " + otherName
	}
	return fmt.Sprintf("%d links — %s (reverse: the lower of the two applies); this server: %s, %s: %d",
		ls.EffMax, who, own, otherName, ls.PeerMax)
}

// unreported says why the other server's ceiling is not known: no link is up
// yet, or — with links up, since the two exchange it the moment a link comes
// up — the other server runs an older hs2 that does not report it.
func unreported(ls liveStatus, who string) string {
	if ls.Links == 0 {
		return who + "'s ceiling is not known yet (no link is up)"
	}
	return who + " does not report its ceiling — it runs an older hs2 if this persists with links up (upgrade it to see the exact number)"
}

// driftLine flags a fixed (or default) ceiling that no longer matches what
// this server's hardware suggests (it was set for other hardware, or by hand).
// An auto ceiling follows the hardware by itself, and a direct Kharej's ceiling
// is not applied, so neither gets one.
func driftLine(ls liveStatus) string {
	set := ls.CeilRaw // the configured ceiling, before a min_links lift
	if set == 0 {
		set = ls.CfgMax // an older status file
	}
	if ls.CfgMax == 0 || ls.CeilMode == ceilAuto || ls.CeilMode == ceilICMP {
		return ""
	}
	if ls.Dir != "reverse" && ls.Role != "Iran side" {
		return ""
	}
	if ls.Encap == "icmp" {
		if set > icmpMaxLinks {
			return fmt.Sprintf("max_links %d over icmp: every carrier is one echo id between the same two IPs — more than %d add no bandwidth (one path, one policer), only a ping-unlike pattern; set max_links to 0 for %d (menu → Link pool)", set, icmpMaxLinks, icmpMaxLinks)
		}
		return ""
	}
	if ls.RecMax == 0 || ls.RecMax == set {
		return ""
	}
	if ls.CeilMode == ceilDefault {
		return fmt.Sprintf("max_links is not set, so the historical default %d applies; this server could use up to %d (%s) — set max_links to 0 (auto) to follow the hardware (menu → Link pool)", set, ls.RecMax, hwWhy(ls))
	}
	if set > ls.RecMax {
		return fmt.Sprintf("max_links %d is above what this server suggests (%d: %s) — more links than its RAM comfortably holds under load; set max_links to 0 (auto) or %d (menu → Link pool)", set, ls.RecMax, hwWhy(ls), ls.RecMax)
	}
	return fmt.Sprintf("this server could use up to %d (%s); max_links is fixed at %d — set it to 0 (auto) to follow the hardware (menu → Link pool)", ls.RecMax, hwWhy(ls), set)
}

// hwWhy is the hardware rule behind the recommended ceiling, as recorded in
// the status (the profile name for an older status file).
func hwWhy(ls liveStatus) string {
	if ls.RAMMB > 0 && ls.CPUCores > 0 {
		return tune.MaxLinksReason(ls.RAMMB, ls.CPUCores)
	}
	return ls.Profile + " profile"
}

// whyLine explains the size: the controller's reason, plus what keeps any
// retiring links up.
func whyLine(ls liveStatus) string {
	w := ls.Reason
	if ls.Retiring > 0 {
		held := fmt.Sprintf("%d retiring link(s) close as their connections end", ls.Retiring)
		if ls.HeldBy > 0 {
			held += fmt.Sprintf(" (held by %d open", ls.HeldBy)
			if ls.HeldActive > 0 {
				held += fmt.Sprintf(", %d active", ls.HeldActive)
			}
			held += ")"
		}
		if w != "" {
			w += "; "
		}
		w += held
	}
	return w
}

// trafficLine renders "251 connections (18 active) · 6.1 Mbit/s (peak 9.4 in
// the last minute) · 1 link at its limit". A Kharej status from an older hs2
// that did not count its users says where they are counted instead of 0.
func trafficLine(ls liveStatus) string {
	if !ls.Counted && ls.Role == "Kharej side" {
		return "connections and throughput: counted on the Iran server (this hs2 does not count them here — upgrade it to see this server's own numbers)"
	}
	s := fmt.Sprintf("%d connections", ls.Users)
	if ls.UsersKind == "streams" { // ou180: the Iran side counts streams (mconn subs)
		s = fmt.Sprintf("%d streams", ls.Users)
		if ls.MConnOpen > 0 {
			s += fmt.Sprintf(" of %d user connections", ls.MConnOpen)
		}
	}
	if ls.Flowing > 0 || ls.Counted {
		s += fmt.Sprintf(" (%d active)", ls.Flowing)
	}
	s += fmt.Sprintf(" · %.1f Mbit/s", ls.Mbit)
	if ls.PeakMbit > 0 {
		s += fmt.Sprintf(" (peak %.1f in the last minute)", ls.PeakMbit)
	}
	switch {
	case ls.Pressed == 1:
		s += " · 1 link at its limit"
	case ls.Pressed > 1:
		s += fmt.Sprintf(" · %d links at their limit", ls.Pressed)
	case ls.Serving == nil && ls.Sat: // an older daemon's file
		s += " · links at their limit"
	}
	if ls.CapMbit > 0 {
		s += fmt.Sprintf(" (~%.1f Mbit/s each)", ls.CapMbit)
	}
	return s
}

func round1(f float64) float64 { return float64(int(f*10+0.5)) / 10 }

// --- config-derived labels, shared by the status writer -----------------------

func role(fc fileConfig) string {
	if fc.Mode == "dial" {
		return "Iran side"
	}
	return "Kharej side"
}

func direction(fc fileConfig) string {
	if fc.Reverse {
		return "reverse"
	}
	return "direct"
}

func carrierName(fc fileConfig) string {
	if fc.Carrier == "" {
		return "noise"
	}
	return fc.Carrier
}

func transportLabel(fc fileConfig) string {
	switch carrierName(fc) {
	case "mtcp":
		return "tcp (mtcp)"
	case "tls":
		return "tcp (tls)"
	case "l3mtcp", "l3":
		return "tun (L3 over mtcp)"
	case "udp":
		return "udp"
	case "auto":
		return "auto (udp, tcp fallback)"
	case "reality":
		return "reality"
	case "dgtun":
		return "tun (datagram pool over " + encapName(fc) + ")"
	default:
		return "tcp (noise)"
	}
}

// endpointLabel says whether this side listens on, or connects to, its addr —
// exactly the phrasing the tunnel manager uses.
func endpointLabel(fc fileConfig) string {
	if dialing(fc) {
		return "connects to " + fc.Addr
	}
	return "listens on " + fc.Addr
}

// tcpMemWatch logs once when the kernel's TCP buffer memory passes its
// pressure mark (tcp_mem[1]) — every TCP socket's buffers are then squeezed,
// and a one-shot hs2 doctor rarely catches it — and once when it is back.
type tcpMemWatch struct {
	proc  string
	logf  func(string, ...any)
	above bool
}

func (w *tcpMemWatch) check() {
	mem, press, hard, ok := readTCPMem(w.proc)
	if !ok || press <= 0 {
		return
	}
	mb := func(pages int) int { return pages * os.Getpagesize() >> 20 }
	switch {
	case !w.above && mem >= press:
		w.above = true
		w.logf("kernel TCP memory: %d MB in TCP buffers, above the kernel's pressure mark (%d MB of %d MB, tcp_mem) — every TCP socket's buffers are being squeezed; look for stalled readers (hs2 logs \"whose app had taken nothing\")", mb(mem), mb(press), mb(hard))
	case w.above && mem < press*9/10:
		w.above = false
		w.logf("kernel TCP memory: back below the pressure mark (%d MB of %d MB)", mb(mem), mb(press))
	}
	engine.SetTCPMemPressure(w.above) // the guard and the health rules (engine/mempressure.go)
}

// cpuLine is hs2's own CPU next to the whole server's, e.g. "hs2 140% of
// one core (2 core(s)) · server 97% busy across 2 core(s), tasks waited for a
// core 81% of the last 10 s — SATURATED".
func cpuLine(ls liveStatus) string {
	s := fmt.Sprintf("hs2 %.0f%% of one core (%d core(s))", ls.CPUPct, ls.CPUCores)
	h := hostCPUText(hostSample{BusyPct: ls.HostCPUPct, SoftirqPct: ls.HostSoftirqPct, StealPct: ls.HostStealPct,
		Cores: ls.HostCores, PSI10: ls.PSICPU10, ok: ls.HostCPUPct > 0})
	if h != "" {
		s += " · server " + h
	}
	if ls.HostSaturated {
		s += " — SATURATED: carriers send late however good the path is (see the log)"
	}
	return s
}

// poolLine is the datagram pool's fair share and the queue its busy carriers
// see ("" when the pool has neither).
func poolLine(ls liveStatus) string {
	if ls.ShareMbit <= 0 && ls.BusyQueueMs <= 0 {
		return ""
	}
	return fmt.Sprintf("fair share %.1f Mbit/s per busy carrier · queue the busy carriers see %.0f ms", ls.ShareMbit, ls.BusyQueueMs)
}

// sendingLine is the send stage since the last status write: whether the
// carriers' pacers, the fair queue in front of them or the socket writes hold
// the traffic back ("" before anything was sent).
func sendingLine(ls liveStatus) string {
	if ls.SendMbit <= 0 && ls.WriteUs <= 0 {
		return ""
	}
	return fmt.Sprintf("pacers sent %.1f Mbit/s · writers waited for pacer room %.0f%% of the time · fair-queue wait %.1f ms · socket write %.0f µs (%.1f datagram(s) each)",
		ls.SendMbit, ls.SendHeldPct, ls.FQWaitMs, ls.WriteUs, ls.PerWrite)
}

// offloadLine says what the TUN's TCP offloads saved: packets per kernel read
// and per write (1.0 each without them).
func offloadLine(ls liveStatus) string {
	per := func(pkts, calls uint64) string {
		if calls == 0 {
			return "—"
		}
		return fmt.Sprintf("%.1f", float64(pkts)/float64(calls))
	}
	s := fmt.Sprintf("%d reads gave %d packets (%s each) · %d writes carried %d packets (%s each)",
		ls.TunReads, ls.TunSegs, per(ls.TunSegs, ls.TunReads), ls.TunWrites, ls.TunPkts, per(ls.TunPkts, ls.TunWrites))
	if ls.TunBad > 0 {
		s += fmt.Sprintf(" · %d malformed kernel packets dropped", ls.TunBad)
	}
	if ls.TunRefused > 0 {
		s += fmt.Sprintf(" · %d merged packets refused by the kernel (sent one by one)", ls.TunRefused)
	}
	return s
}

// printCensor renders the status file's censor351 block (`hs2 status --censor`).
func printCensor(path string) {
	b, err := os.ReadFile(path)
	if err != nil {
		fmt.Println("no live status yet (is the tunnel running?)")
		return
	}
	var ls liveStatus
	if json.Unmarshal(b, &ls) != nil {
		fmt.Println("status file is unreadable")
		return
	}
	fmt.Print(censor.Render(ls.Censor))
}

// b449jUpgMap: the status JSON names of the HS2_B449J_UPGSAFE totals (the
// lab's ups.sh columns).
func b449jUpgMap(u engine.B449jUpgSnap) map[string]uint64 {
	m := map[string]uint64{"ir_kept": u.IranKept, "ir_done": u.IranDone, "kh_kept": u.ExitKept, "kh_done": u.ExitDone,
		"kh_reply": u.Reply, "end_bound": u.BoundEnded, "reopen_fail": u.ReopenFail, "refused": u.Refused}
	// l513 (HS2_L513_UPGDIAG): refused reasons, kept handshake time, bursts (only when any is set)
	if l := u.L513; l != (engine.L513UpgSnap{}) {
		m["ref_raw1"], m["ref_lost"], m["ref_tries"], m["ref_closing"] = l.RefRaw, l.RefLost, l.RefTries, l.RefClosing
		m["kept_slow2s"], m["kept_max_ms"], m["burst_secs"], m["burst_max"] = l.Slow, l.MaxMs, l.Bursts, l.BurstMax
	}
	// l523 (HS2_L523_UPGFAST): refusal-type handshake sub deaths seen, conns ended on one (only when any is set)
	if l := u.L523; l != (engine.L523UpgSnap{}) {
		m["l523_seen"], m["l523_noconn"] = l.Seen, l.NoConn
	}
	return m
}
