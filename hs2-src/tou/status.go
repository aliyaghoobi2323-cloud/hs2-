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
	// split.go. CanSplit: this process knows up_via. UpVia: the address this side
	// sends from, when it is not the pair's own.
	CanSplit bool        `json:"can_split,omitempty"`
	UpVia    string      `json:"up_via,omitempty"`
	Ways     []WayStatus `json:"ways,omitempty"`

	Counters map[string]uint64 `json:"counters"`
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
	if w := l.ways.Load(); w != nil {
		s.UpVia, s.Ways, s.Counters["way_moves"] = w.status()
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
