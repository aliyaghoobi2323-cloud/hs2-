package main

import (
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"

	"github.com/hosseintaghipoursori-alt/hs2-tunnel/engine"
	"github.com/hosseintaghipoursori-alt/hs2-tunnel/tou"
)

// Several UDP ports on Kharej (hs2 lb udp-listen --port N,N,...; tou/ports.go):
//
//	"udp_listen": {"port": 2083, "ports": [8444, 9443]}
//
// "port" is the one an hs2 without this code uses, and the one a new carrier is
// named by (TouPair.UDP). The others go to the carrier's process beside it, on
// both sides, once both say they know them; Iran's process chooses.
//
// The port is not what a carrier is: GRE has none, and a UDP carrier stays what
// it is while its port is still one of them. So changing the list makes no
// carrier anew but those whose own port was taken out, and these go over as for
// another address (lb_swap.go).

// portList is the --port flag: one port or several.
type portList []int

func (l *portList) String() string {
	var s []string
	for _, n := range *l {
		s = append(s, strconv.Itoa(n))
	}
	return strings.Join(s, ",")
}

func (l *portList) Set(s string) error {
	*l = nil
	for _, x := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%q is not a port (1..65535)", x)
		}
		*l = append(*l, n)
	}
	return nil
}

func (l portList) first() int {
	if len(l) == 0 {
		return 0
	}
	return l[0]
}

// all: every UDP port, the first one first.
func (u *lbUDPListen) all() []int { return append([]int{u.Port}, u.Ports...) }

func (u *lbUDPListen) checkPorts() error {
	l := u.all()
	if len(l) > tou.MaxPorts {
		return fmt.Errorf(`"lb.udp_listen": at most %d ports`, tou.MaxPorts)
	}
	for i, n := range l {
		if n < 1 || n > 65535 {
			return fmt.Errorf(`"lb.udp_listen": port %d is not 1..65535`, n)
		}
		if slices.Contains(l[:i], n) {
			return fmt.Errorf(`"lb.udp_listen": port %d is there twice`, n)
		}
	}
	return nil
}

// goodPorts: what the other side said, if it is usable.
func goodPorts(l []int) []int {
	if len(l) < 2 || !tou.PortsOn || (&lbUDPListen{Port: l[0], Ports: l[1:]}).checkPorts() != nil {
		return nil
	}
	return slices.Clone(l)
}

// keepPorts (Kharej, m.mu held) makes the carriers asked for the ones there
// are where only the port differs and does not matter, and says which ports
// the carrier processes get.
func (m *touMgr) keepPorts(want map[string]engine.TouPair, also map[string]string, u *lbUDPListen) {
	said := m.peerPorts || !m.peerKnown && m.st.Ports != nil // just started: what was so before
	m.st.Ports = nil
	if u == nil {
		return
	}
	if said {
		m.st.Ports = goodPorts(u.all())
	}
	mine := u.all()
	stays := func(w, p engine.TouPair, out string) bool {
		a, err1 := netip.ParseAddrPort(out)
		b, err2 := netip.ParseAddrPort(p.UDP)
		return err1 == nil && err2 == nil && w.Proto == p.Proto && pathKey(w) == pathKey(p) && a.Addr() == b.Addr() &&
			(p.Proto == "gre" || slices.Contains(mine, int(b.Port())))
	}
	for k, w := range want {
		for _, p := range allPairs(m.st) { // the carrier in use before a spare one
			if p.Spare != "old" && stays(w, p, w.UDP) {
				w.UDP = p.UDP
				want[k] = w
				break
			}
			if o := also[k]; o != "" && p.Spare == "" && stays(w, p, o) {
				also[k] = p.UDP
				break
			}
		}
	}
}

// altPorts gives a UDP path the ports beside its own.
func altPorts(p *tou.PathConfig, all []int, edge bool) {
	own := p.Local
	if edge {
		own = p.Remote
	}
	a, err := netip.ParseAddrPort(own)
	if err != nil {
		return
	}
	for _, n := range all {
		if n != int(a.Port()) && len(p.AltPorts) < tou.MaxPorts-1 {
			p.AltPorts = append(p.AltPorts, uint16(n))
		}
	}
}
