package tou

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Status is a path's status file, STATUS_DIR/NAME.json, rewritten every
// second. A reader must treat a file whose updated_ms is more than a few
// seconds old as down (the process is gone).
type Status struct {
	Name      string `json:"name"`
	State     string `json:"state"`  // connecting | up | down | stopped
	Usable    bool   `json:"usable"` // up, and full-size packets get through both ways
	UpdatedMs int64  `json:"updated_ms"`
	SinceMs   int64  `json:"since_ms"` // the state's start
	PID       int    `json:"pid"`

	Tun        string   `json:"tun"`
	Local      string   `json:"local"`  // outer
	Remote     string   `json:"remote"` // outer, the port in use now
	InnerLocal string   `json:"inner_local"`
	InnerPeer  string   `json:"inner_peer"`
	Ports      []uint16 `json:"ports"`
	InnerMTU   int      `json:"inner_mtu"`
	RateMbit   int      `json:"rate_mbit"`

	RTTMs     float64 `json:"rtt_ms"`
	MinRTTMs  float64 `json:"min_rtt_ms"`
	TxLossPct float64 `json:"tx_loss_pct"`      // of what we sent, as the peer counts it (last ~5 s)
	SentN     uint64  `json:"sent_n,omitempty"` // packets the peer reported on since the start, and lost
	SentBad   uint64  `json:"sent_bad,omitempty"`
	MTUOK     bool    `json:"mtu_ok"`
	LastRxMs  int64   `json:"last_rx_ms"` // ago; -1 never
	LastPong  int64   `json:"last_pong_ms"`
	// the peer's hellos are refused: its clock is this many seconds behind (< 0: ahead)
	ClockOff int64 `json:"clock_off_s,omitempty"`

	RxLossPct float64 `json:"rx_loss_pct"` // of what the peer sent (last ~5 s)
	// fec.go. tx_loss_pct and rx_loss_pct are what is left after repair; these
	// are what the route itself loses.
	TxRawPct float64    `json:"tx_raw_loss_pct,omitempty"`
	RxRawPct float64    `json:"rx_raw_loss_pct,omitempty"`
	Fec      *FecStatus `json:"repair,omitempty"` // nil: the peer does not know it, or HS2_TOU_FEC=0
	// split.go. CanSplit: this process knows up_via. UpVia: the address this side
	// sends from, when it is not the pair's own.
	CanSplit bool        `json:"can_split,omitempty"`
	UpVia    string      `json:"up_via,omitempty"`
	Ways     []WayStatus `json:"ways,omitempty"`

	// ports.go. CanPorts: this process knows alt_ports. UDPPort: Kharej's port in
	// use. UDPPorts: all of them, as the initiating side last tested them.
	CanPorts bool         `json:"can_ports,omitempty"`
	UDPPort  uint16       `json:"udp_port,omitempty"`
	UDPPorts []PortStatus `json:"udp_ports,omitempty"`
	PortWhy  string       `json:"port_why,omitempty"` // of the last change

	Counters map[string]uint64 `json:"counters"`
}

// FecStatus is the loss repair of what this side sends.
type FecStatus struct {
	On       bool    `json:"on"`
	Ready    bool    `json:"ready,omitempty"` // on at its least, for the next burst
	Bursts   uint64  `json:"bursts,omitempty"`
	ForLoss  float64 `json:"for_loss_pct,omitempty"`
	Data     int     `json:"data,omitempty"` // packets of a full group
	Parity   int     `json:"parity,omitempty"`
	ExtraPct float64 `json:"extra_pct"` // of all bytes sent since the start
	Turns    uint64  `json:"turned_on,omitempty"`
	GivenUp  uint64  `json:"given_up,omitempty"`
}

func (l *link) fecStatus(s *Status) {
	c := &l.fec
	if !fecOn || !c.peer.Load() {
		return
	}
	p := c.rate()
	f := &FecStatus{On: p > 0, Ready: p > 0 && p < fecOnAt, ForLoss: 100 * p}
	if p > 0 {
		f.Data, f.Parity = fecK, fecNeed(fecK, p)
	}
	c.mu.Lock()
	s.TxRawPct, f.Turns, f.GivenUp = 100*c.now, c.Turns, c.GivenUp
	f.Bursts = c.burst.N
	c.mu.Unlock()
	if x, all := l.c.FecBytes.Load(), l.c.TxBytes.Load(); all > x {
		f.ExtraPct = 100 * float64(x) / float64(all-x)
	}
	s.Fec = f
}

const (
	fullPingOK = 20 * time.Second
	skewShown  = 90 * time.Second // hellos come every quietMax at the least
)

func agoMs(now, t time.Time) int64 {
	if t.IsZero() {
		return -1
	}
	return now.Sub(t).Milliseconds()
}

// status is the state now, without the fields the runner owns.
func (l *link) status(now time.Time) Status {
	h := &l.h
	_, fast := l.hurry(now)
	h.mu.Lock()
	defer h.mu.Unlock()
	p, c := l.p, &l.c
	s := Status{Name: p.Name, State: "connecting", UpdatedMs: now.UnixMilli(), PID: os.Getpid(), Tun: p.Tun,
		Local: p.local.String(), Remote: p.remote.String(), InnerLocal: p.inLoc.String(), InnerPeer: p.inPeer.String(),
		Ports: p.Ports, InnerMTU: p.innerMTU, RateMbit: p.RateMbit,
		RTTMs: float64(h.rtt.Microseconds()) / 1000, MinRTTMs: float64(h.minRTT.Microseconds()) / 1000, TxLossPct: h.txLoss, SentN: h.sentN, RxLossPct: h.rxLoss, CanSplit: p.Proto == protoGRE && SplitOn, SentBad: h.sentBad,
		LastRxMs: agoMs(now, h.lastRx), LastPong: agoMs(now, h.lastPong)}
	if d := l.dst.Load(); d != nil {
		s.Remote = d.String()
	}
	if l.cur.Load() != nil {
		s.State = "down"
		if !h.lastPong.IsZero() && now.Sub(h.lastPong) < p.downAfter && !fast {
			s.State = "up"
		}
	}
	if k := l.skew.Load(); k != nil && s.State != "up" && now.Sub(k.at) < skewShown {
		s.ClockOff = int64(k.off / time.Second)
	}
	s.MTUOK = !h.lastFull.IsZero() && now.Sub(h.lastFull) < fullPingOK
	s.Usable = s.State == "up" && s.MTUOK
	s.Counters = map[string]uint64{
		"tx": c.TxPkts.Load(), "tx_bytes": c.TxBytes.Load(), "rx": c.RxPkts.Load(), "rx_bytes": c.RxBytes.Load(),
		"bad": c.Bad.Load(), "replay": c.Replay.Load(), "stale": c.Stale.Load(), "source": c.Source.Load(),
		"inner_refused": c.InnerRefuse.Load(), "tx_refused": c.TxRefuse.Load(), "tx_no_peer": c.TxNoPeer.Load(),
		"tx_err": c.TxErr.Load(), "tun_err": c.TunErr.Load(), "sessions": c.Sessions.Load(), "pings": h.pings, "pongs": h.pongs,
		"tx_calls": c.TxCalls.Load(), "tx_merged": c.TxMerged.Load(), "rx_calls": c.RxCalls.Load(),
		"renewed": c.Renewed.Load(), "moved": c.Moved.Load(), "clock_refused": c.Skew.Load(),
		"rekeys": c.Rekeys.Load(),
	}
	s.RxRawPct = h.rxRaw
	l.fecStatus(&s)
	for k, v := range map[string]uint64{"repair_copies": c.FecCopies.Load(), "repair_parity": c.FecParity.Load(), "repair_bytes": c.FecBytes.Load(),
		"repair_rx_parity": c.FecParityRx.Load(), "repair_rebuilt": c.FecRebuilt.Load(), "repair_copy_used": c.FecCopied.Load(), "repair_copy_spare": c.FecRepeat.Load()} {
		if v > 0 {
			s.Counters[k] = v
		}
	}
	if w := l.ways.Load(); w != nil {
		s.UpVia, s.Ways, s.Counters["way_moves"] = w.status()
	}
	s.CanPorts = p.Proto == "" && PortsOn
	if w := l.ports.Load(); w != nil {
		s.UDPPorts, s.Counters["port_moves"], s.PortWhy = w.status(now.Sub(l.start))
	}
	if n := c.Probes.Load(); n > 0 {
		s.Counters["port_tests"] = n
	}
	if n := c.Revived.Load(); n > 0 {
		s.Counters["revived"] = n
	}
	if n := c.Split.Load(); n > 0 {
		s.Counters["rx_split"] = n
	}
	if n := c.Other.Load(); n > 0 {
		s.Counters["rx_other"] = n
	}
	if n := c.RxRaw.Load(); n > 0 {
		s.Counters["rx_raw"] = n
	}
	if n := c.RxTCP.Load(); n > 0 {
		s.Counters["rx_tcp"] = n
	}
	return s
}

func writeStatus(dir string, s Status) error {
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	f := filepath.Join(dir, s.Name+".json")
	if err := os.WriteFile(f+".tmp", append(b, '\n'), 0o640); err != nil {
		return err
	}
	return os.Rename(f+".tmp", f)
}
