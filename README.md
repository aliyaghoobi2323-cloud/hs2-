# hs2-tunnel

A DPI-resistant tunnel between an Iran server and a foreign (kharej) server.
Runs **alongside Backhaul** without touching it — its own ports, its own subnet.

**v3 — stream core over multi-link TLS.** Every mode now works the way `mtcp`
did: a user's TCP connection ends on the Iran server and its bytes ride an
smux stream over a pool of real TLS 1.3 links (Chrome fingerprint, real
certificate, active-probe resistance). The kharej server opens its own
connection to the panel. There is never TCP inside TCP.

**Operations.** Two read-only helpers for day-to-day running: the **server doctor**
(`hs2 doctor --deep [--lang fa]`, menu **9) Server doctor**) says what is wrong on
this server and what to do, and **alerts** (`hs2 alert`, tunnel manager
**a) Alerts (Telegram)**) watch each tunnel and send short alerts plus a daily
summary. See [Managing](#managing).

## What it does

- Opens user ports on the Iran server and forwards them to a panel inbound on
  the kharej server — the role Backhaul plays. Optionally UDP as well.
- Carries everything inside ordinary TLS 1.3 to a real domain. An active probe
  gets a real certificate and a plain web page.
- Survives link drops: user ports stay up, dead links are detected in about
  two seconds and rebuilt.

## The adaptive connection pattern (v3.2)

The number of parallel TLS links is not fixed. A dedicated controller (the
*autopilot*) sizes the pool continuously between **2 links and a ceiling sized
to the server** (32 on a small box, up to 500 on a big one — see *The
ceiling* below) — up when traffic needs more, and **back down when it does
not**:

- **active flows** — at least one link per `per_link` (default 8) connections
  that are actually moving data. Idle connections (an xray panel keeps
  hundreds open) do not count.
- **links at their limit** — a link whose sender is blocked by the network
  (measured on this side for uploads and reported by the other server for
  downloads) is "at its limit". When the links at their limit leave no free
  link for new connections, the autopilot tries ~25% more links and keeps them
  only if the traffic they carry *adds* to the total. If the path itself is
  full, more links do not add anything: the try is undone and retried later
  with an increasing pause (up to 8 minutes).
- **shrinking** — once demand has stayed below the current size for a minute,
  the pool steps down toward what the recent peak needs. A link that is no
  longer needed is marked *retiring*: it takes no new connections and closes
  by itself once its connections have ended. **Shrinking never cuts a
  connection that is still in use.** A connection on a retiring link that has
  been completely idle for `drain_idle_sec` (default 310 s, just above xray's
  300 s idle timeout; `0` = never) is closed so the link can finish.
- **a bad link** (resending more than 12% of the segments it sends while
  busy, and moving less than half of what the busy links get) is
  *degraded*: it takes no new connections and its replacement is brought up
  at once (on the reverse edge the exit is asked for it). After 45 s its
  connections that moved no data for 15 s are closed — idle ones, and on a
  link that got stuck every one — and the app reconnects onto a healthy link;
  a connection whose data still passes gets 45 s more to finish (a page, a
  video segment, a short download), then the link closes with what is left
  — users kept on a lossy link wait seconds per reply, so they are better off
  reconnecting.
  When the pool is at its ceiling and needs the slot, the bad link closes at
  45 s with what is left, as before. While the path is slow and right
  after (see a stuck link, below), no link is judged for loss until the
  links have had time to recover: TCP resends what the slowdown held back,
  and that says nothing about one link. A link that resends a lot but still
  moves what the other busy links get is running into a per-connection
  throttle that drops what goes over its rate, and is left alone: its users
  would get no more elsewhere. When most busy links resend that much below
  that rate, the path is lossy: none is drained. At most an eighth of the
  pool drains at a time. Log: `link N degraded (up-loss —, down-loss 25% of
  840 segments, moving 0.4 Mbit/s where the busy links get 2.8, rtt 120ms)
  — draining`; a lossy path: `N of M busy links resend more than 12% — the
  path is lossy, not those links: none is drained`.
- **a stuck link** — throttled to a few packets a second, the way DPI slows a
  flow without cutting it — moves too little for the loss rule and still
  gets a keepalive through, so it used to keep serving while its users got
  no answer. Each link's control ping travels behind its own traffic, so
  how long it waits is how long the users wait. A link is *stuck* when its
  ping has waited 6 s while it moves almost nothing (under 6 KB/s, or under
  half of what the links that answer promptly move), and other busy links
  answer at once. It is degraded like a bad link, and its connections that
  moved no data for 15 s close right away. When two or more links wait like
  that and they outnumber the links answering promptly — or the links that
  answer promptly take 4× their usual time (and over 0.5 s): a congested
  path — the path or the other server is slow: no link is drained, nor
  judged for loss, nor for as long again after (30 s to 2 min) while the
  links catch up on their own.
  A link that waits while it moves its share is waiting on its own users'
  load, not on a throttle, so it is left alone. At most an eighth of the
  pool drains as stuck at a time. Log: `link N stuck: its traffic has
  waited 8s for an answer …`, then `link N stuck — its connections that
  moved no data for 15s are closed now …`; a slow path: `N of M busy links
  have waited 6s+ for an answer and only K answer promptly — … none is
  drained`, or `… and the K that answer promptly take ~1300ms, 15× their
  usual ~88ms — the path is congested, not those links: none is drained`.

It comes up "warm" (8 links) so a burst of connections at start spreads
immediately — or, after a restart within 15 minutes, at the size it had
before (see *Restarts and outages* below). In **reverse** mode the edge
(which alone sees the users) drives the exit's link count over a control
channel, so the dial pool on the foreign side follows it in both directions.

Watch it live: `hs2 status -c /etc/hs2/config.json` (or the **Live pattern
monitor** in `hs2-menu` → tunnel manager) shows the links up (serving +
retiring), the target, the phase (steady / scaling / probing / holding /
shrinking), *why* the pool is that size, and the traffic, e.g.:

```
links:   7 up = 5 serving + 2 retiring / target 5 (shrinking, range 2–32)
why:     18 active of 251 open connections, 1 of 5 serving links at their limit, peak 6.8 Mbit/s; 2 retiring link(s) close as their connections end (held by 38 open, 1 active)
traffic: 251 connections (18 active) · 6.1 Mbit/s · 1 link at its limit (~2.4 Mbit/s each)
```

### The ceiling — how many links at most (auto, per server)

`max_links` caps the pool. It is a **soft cap** for live links: the pool
never *dials* past it, but with `HS2_RETIRE_KEEP_IDLE` (on by default on
the reverse `l3mtcp` edge) a link that is retiring stays up while it still
carries live idle user connections (reclaimed after 60 m idle), so for a
while after a shrink `links:` can show more links up than `max_links`. The
retiring links above `max_links` with the fewest connections still follow the
old 5-minute rule, and the reverse listener accepts up to about twice
`max_links` plus a margin, so the overshoot is bounded and short-lived. It
has three forms:

| `max_links` | meaning |
|-------------|---------|
| `0` — **auto** (new installs) | follows **this server's hardware**, re-derived at every start: one link per 32 MB of RAM (worst-case link buffers <= 3/8 of RAM), at most **500** (l531; was 48 MB / 300), never below the old profile value (**32** under ~1.5 GB RAM, **48** medium, **64** high). A single-core server keeps its profile value; 2–3 cores allow at most 128. A 16 GB / 4-core server gets 500, a 2 GB / 2-core one 64. A server resized up or down gets the matching ceiling on its next start, with nobody editing the config. |
| a number | fixed by you; never changed automatically |
| absent | the historical fixed **32** — a config written before auto existed behaves exactly as before after upgrading |

(An explicit `0` used to mean "the default, 32" and now means auto — only a
hand-edited config can contain it; set a number to keep it fixed.)

**dgtun** uses the same auto ceiling. Its interim cap (64 carriers over a raw
encapsulation, 128 over udp) was lifted after the 300-carrier load test: over
gre, 300 carriers sharing one raw socket per peer carried 176 Mbit/s where one
socket per carrier (older builds) carried 28; over udp, 300 carriers ran with
echo p50 90 ms / p99 121 ms and no dropped connection, at ~5% more CPU than
128. An explicit `max_links` is used as written.

**Why the ceiling depends on RAM.** Under a stalled reader each link's session
may hold up to 8 MiB it could not deliver yet — about **12 MiB** with smux's
frame rounding. The rule keeps that worst case at **≤ 25 % of RAM** (≤ ~33 %
if every frame rounds badly): 300 links ≈ 3.5 GB worst case on a 17 GB server.
Each relayed user connection costs another ~80 KB (≈ 0.45 GB per side at
6,000 open connections), a UDP user flow 64 KB on the Iran side and 128 KB
on the Kharej side. hs2 sets Go's soft memory limit to half the RAM
(`GOMEMLIMIT` overrides it). A stalled reader no longer grows memory without
bound: see the stalled-reader guard below.

The ceiling is only headroom: the autopilot uses about one link per 8
*active* connections, so 400 active connections want ~50 links. Both the
ceiling and the memory limit are **per tunnel** and computed from the whole
server; with several pooled tunnels on one server `hs2 doctor` adds them up
and warns above 40 % of RAM (give each a fixed `max_links` of about its auto
value divided by the number of tunnels). In a container, or a unit with
`MemoryMax`/`CPUQuota`, the cgroup's limits are used instead of the host's.

**Which server's ceiling counts.** In **direct** mode the Iran server's ceiling
alone applies (the Kharej server accepts every link it dials). In **reverse**
the lower of the two applies (the Kharej server dials, clamped to its own max)
— so for more than 64 links in reverse, **upgrade both servers and set
`max_links` to `0` (auto) on both**. The two servers tell each other their
ceilings over the tunnel itself, so `hs2 status` on **either** server shows the
exact effective number and which side sets it, e.g.:

```
ceiling: 64 links — limited by the Kharej server (reverse: the lower of the two applies); this server: 500 (auto — 16.6 GB RAM, 20 cores: one link per 32 MB of RAM, at most 500), the Kharej server: 64
```

If the other server still runs an older hs2, the line says its ceiling is not
reported (the tunnel works as before). `hs2 doctor` warns when a fixed
`max_links` is above what the RAM comfortably holds, notes when the box could
use more, and — for auto — when the hardware changed under a running tunnel
and a restart would apply it; `hs2 check` warns about a `min_links` above 64
(that many links stay open at all times, idle or not). Change it in
`hs2-menu` → tunnel → **Tuning** → **Link pool** (type `auto` or a number) or
with `hs2 config set max_links auto`; `hs2 recommend-links --why` shows what
this server's hardware gives (`-c <config>` adds what the carrier changes).

**What hundreds of links look like from outside — the owner's decision.**
Hundreds of simultaneous TLS connections between one fixed pair of IPs are
more unusual to an observer than a handful. The pool opens them only under
load, at most ~10 new handshakes a second (a 300-link ramp takes ~30 s), and
closes them again in quiet hours — but at peak they are all visible at once,
each with its own small periodic traffic: an smux keepalive every 4–8 s, a
control ping every 3 s on active links (less on idle ones), and a target change
from the Iran server spread over 1.5 s across the links. For dgtun the same
holds for its carriers: UDP flows, ping sessions (one echo identifier each —
at 300 carriers ~3,000 echo requests a second even when idle) or GRE/IPIP flows
on one IP pair. Lowering `max_links` trades peak capacity for a smaller
pattern; `hs2 doctor` and the Link pool screen say this whenever the
ceiling is above 64.

### Restarts and outages

- **Warm start.** The Iran side keeps its last target in
  `/run/hs2/<config>.warm`. A restart within an hour comes back at that
  size (`link pool: coming up at N links, the size it had before this
  restart`), within 3 hours at half of it; it only ever raises the start size, and it is written only after
  a minute of uptime, so a crash loop does not keep a high value alive.
- **Paced handshakes.** Every new link takes a turn from one gate per
  process: at most 8 handshakes in flight, starts spaced 40–160 ms — a
  restart under load is ~10 new links a second, never a storm. A few failed
  handshakes do not stop a ramp; only 3 in a row, or a failure with no link up,
  drop the queued dials until the next tick.
- **Outages.** While no link is up, the Kharej side (reverse) lets one slot
  retry (2 s connect, every ≤2 s) while the others wait; the first link is
  back ~3 s after the path returns (measured 2.8–3.2 s after a 40 s
  black-hole) and the rest follow at the gate's pace. Kharej log:
  `mtcp: no link up to the edge — dials fail (…)` when it begins, and
  `mtcp: a link to the edge is back after Xs with none up (K dial(s) failed
  meanwhile)` when it ends.
- **Refill hold.** After a start or a total loss, users reconnect within
  seconds while links come back at ~10 a second, and a connection stays on the
  link it was opened on. So for up to 10 s a new TCP connection waits for a
  link with room — fewer **open** connections than the fair share (open
  connections ÷ the links the pool wants, never below `per_link`). This cap
  counts every open connection and exists only during the hold; `per_link`
  stays the number of **active** users a link is sized for. When the pool has
  its links (on the reverse edge: as many as the Kharej server's max_links
  lets it dial), when no new link has come for 3 s, or after 10 s, everyone
  still waiting goes onto the existing links — **no connection is refused** — and the log says so plainly if that
  is more per link than the cap. With a pool of hundreds the hold normally
  ends at its limit (300 links take ~30 s at the gate's pace) and the line
  says so (`links open at the dial pace … — expected, not a fault`); only a
  pool well behind that pace is blamed on the path. Lines: `refill: …`; `hs2 status` /
  the live monitor / `hs2 doctor` show a `refill` line during the hold and
  for 5 minutes after. UDP flows are not held.
- **Stalled readers.** When users' apps stop reading and fill a link's whole
  receive buffer, every other connection on that link would stop too (and the
  other server's TCP would kill the link). hs2 resets only the connections
  whose app took nothing for 6 s while the buffer was full: `mtcp: reset N
  connection(s) on K link(s) whose app had taken nothing for 6s …`. Slow
  readers that still read are left alone. This is per server — **upgrade both
  servers** for both directions. A few stalled downloads spread over many
  links fill no link's buffer, but each holds megabytes of kernel socket
  buffers: twenty of them took a 2 GB server past the kernel's TCP memory
  pressure mark, where every socket is squeezed. So while either server is
  past that mark (each tells the other in its link stats) the stalled
  connections are reset without waiting for a full link (`reset N
  connection(s) whose app had taken nothing for 6s while kernel TCP memory
  was above its pressure mark …`), and no link is judged lossy or stuck
  (`kernel TCP memory on … is above its pressure mark — … none is judged`):
  every link resends and waits then, none of it theirs.
- **l3mtcp** side channel: a link whose session hears nothing for 12 s hands
  its TUN flows to the other links (it used to take 24–30 s).
- **dgtun** carriers closed on purpose are closed on the other side at once;
  a restarted peer's dead carriers are dropped as soon as a fresh one comes
  up; when every carrier is silent the dialing side sends one scout dial
  every 5 s; a retiring carrier's flows move off it after 30 s at the latest,
  so a shrink finishes even under a download that never pauses.

**What the guard cannot see** (documented, not changed): up to four streams
waiting on slow panel dials can hold a link for up to 5 s; an older hs2 on
the other server keeps its own unguarded buffers. (A UDP user flow whose
link is slow no longer stalls the other UDP flows on the same Iran port:
each flow has its own queue — 256 datagrams, 512 KB — and writer, and a
full queue drops, as a full UDP socket would.)

## Automatic kernel tuning

hs2 sizes kernel network tuning from the server's **RAM and CPU cores** and
re-applies it every time the service starts (so a resized VPS is picked up on
restart). It picks BBR + fq_codel by default, scales socket buffers and
backlogs to a low/medium/high profile, and sets the multi-IP-friendly knobs
and `tcp_tw_reuse=1` (outgoing connections — the dgtun forwarders, a panel not
on 127.x — may reuse TIME_WAIT ports instead of running out at a few hundred
new connections a second).
See exactly what it chose with `hs2 tune -c /etc/hs2/config.json`. It is fully
adjustable from `hs2-menu` → tunnel → **Tuning** (auto / manual with size
presets / off, and the congestion control and queue discipline), or in the
config's `"tuning"` section — nothing is hidden in a stray sysctl file.

**Required: `net.ipv4.tcp_mtu_probing=1`.** A path that drops large packets
without sending ICMP back (an MTU blackhole) stalls
every download on it with `0`; with `1` the kernel probes a smaller MSS only
after such a stall (one stall of 4–13 s per link, then it recovers; mt153).
`hs2 run` sets it as root together with the rest of the tuning, unless tuning
is `off` or `HS2_NO_TUNE` is set — then set it yourself
(`sysctl -w net.ipv4.tcp_mtu_probing=1` and a line in `/etc/sysctl.d/`).
`hs2 doctor` warns when it is `0` (and when it is `2`: probing on every
connection costs throughput).

## Certificate renewal without downtime

Let's Encrypt certificates renew 30 days before expiry (certbot's default,
so a few days with port 80 or Let's Encrypt unreachable never matter) and are
**hot-reloaded** (SIGHUP / `systemctl reload`) — new connections pick up the
fresh certificate while existing ones keep running, so a renewal never drops
the tunnel. certbot's hook is `/usr/local/sbin/hs2-reload-certs` (written by the
installer, rel69r-rc14): it reloads every running hs2 tunnel unit by name, so it
also works when the binary has a versioned name (the old `pkill -HUP -x hs2`
hook did not) and covers tunnels added later.

**Whether it renews by itself depends on how the certificate was issued:**

| issued with | renews | what it needs |
|---|---|---|
| Let's Encrypt **HTTP-01** (standalone) | automatically | port 80 free and reachable from the internet at renewal time (or a certbot `pre_hook` that frees it) |
| Let's Encrypt **DNS-01** (TXT record) | **by hand** — certbot cannot publish a new TXT record by itself | renew before it expires: tunnel manager → the tunnel → **c) Certificate → Renew now** |
| your own certificate | by you | replace the two files; hs2 switches to them within a minute, no restart |

Why this matters: the tunnel keeps working on an **expired** certificate (the
client authenticates with the shared key, not the certificate), so users never
notice — but every probe and browser then sees an expired certificate. To keep
that from happening silently, the tunnel screen shows each certificate's expiry
**and** how it renews (DNS-01, a busy port 80 or an overdue renewal are flagged
in yellow), **c) Certificate** can test the automatic renewal (a dry run that
changes nothing) or renew now, and `hs2 doctor` checks it too.

## Several tunnels on one server (service names)

Every tunnel is its own systemd service, so one server can run several side by
side — to different servers, or over different transports — and each one is
started, stopped, edited and deleted on its own.

- **Naming.** The server that *makes* the setup link asks for a service name.
  Enter keeps the default `hs2` (config `/etc/hs2/config.json`, as always); a
  name like `de1` runs as `hs2-de1` (config `/etc/hs2/hs2-de1.json`). The
  prefix means a tunnel can never overwrite an unrelated system service.
- **The other side needs nothing.** The name travels in the link, so the
  server that pastes it creates `hs2-de1` too — direct or reverse. If a tunnel
  with that name already exists there, it asks: *replace it* (the default when
  it talks to the same server — the same tunnel set up again) or *keep it and
  run this one under another name* (the default otherwise).
- **No clashes.** Each tunnel gets its own tun interface (`hs0`, `hs1`, …) and
  its own /30 in `10.77.0.0/16`, which also travels in the link so both sides
  agree. A link whose subnet is already used on the pasting server is refused
  with a clear message and nothing is changed there. A tcp/mtcp tunnel has no
  tun device and never reserves or deletes an interface name.
- **Setting a tunnel up again** (same name) asks before replacing it, keeps
  its subnet and interface, and stops only that tunnel; if the setup is
  cancelled halfway, it is started again on its old config.
- **Tunnel manager** (`hs2-menu` → 3) lists every tunnel by service name, with
  start / stop / restart / edit / logs / live pattern / tuning / diagnose /
  **certificate** / **delete**. Edit opens your own editor when `SUDO_EDITOR`,
  `VISUAL` or `EDITOR` names a terminal editor (vim, nano, …), else nano; the
  copy being edited — it holds the tunnel key — lives in a private directory
  that is removed afterwards together with any swap/backup files the editor
  made. The link-pool screen (Tuning → 6) says which server's values actually
  count: the Iran server decides the link count; in reverse the Kharej server
  also caps it at its own max; on a direct Kharej server the values do nothing.
  Delete asks you to type the name, saves a backup first, and removes only
  that tunnel's service, config and interface — the others keep running.
- **Upgrade** restarts every tunnel on the new binary and checks each one
  reconnects. **Backup / restore** cover all tunnels. **Uninstall** removes all
  of them (delete one in the manager) and what they left in `/run/hs2`, then
  asks whether to remove the `hs2` program and `hs2-menu` too — by default
  they stay, so setting up again needs no download. The certificate-renewal hook reloads
  every hs2 tunnel, so no renewal ever points at a deleted service.
- **Queue control with two reverse `l3mtcp` tunnels on one server.** The queue
  controller's tc shaper (`HS2_QUEUE_CTL` / `HS2_QUEUE_CTL_UP`, on by default for
  reverse `l3mtcp` since rel69a) is per network device, not per tunnel: a second
  tunnel on the same device joins the first one's tree (its own class `1fe1:N`
  + cake under the same htb), runs tc on that device every 10 s, and leaves its
  class behind when it stops (no filter points at it, so it is harmless, but it
  changes the other tunnel's tree). Keep the shaper on one tunnel per server and
  turn it off on the others with a drop-in, e.g.
  `/etc/systemd/system/hs2-out.service.d/60-noshaper.conf`:
  `[Service]` / `Environment=HS2_QUEUE_CTL=0` / `Environment=HS2_QUEUE_CTL_UP=0`
  (both servers; this is how the reference deployment runs its second tunnel).
  The installer does not add this drop-in by itself.

## Several user ports, each to its own panel inbound (per-port targets)

The Iran server can open several user ports (`8443,2053,2083`). Each one can
reach its **own** panel inbound on the Kharej server — or all of them the one
default panel, exactly as before.

- **Who decides what.** The **Iran** server *opens* the user ports
  (`forward_ports`, and UDP on them). The **Kharej** server *decides where each
  one goes*: a port with its own target (`port_map`) goes there, every other
  port goes to the default panel (`expose`); with no default, a port without
  its own target is refused (and the Kharej server says which, in its log and
  in `hs2 status`).
- **The default is the same port.** A `port_map` entry `2053` means
  `127.0.0.1:2053` — the same port on the Kharej server; `2053=10.0.0.5:443`
  sends it anywhere else. Example Kharej config:
  `"expose": "127.0.0.1:8443", "port_map": "2053,2083=127.0.0.1:2096"`.
- **Why the table lives on the Kharej server.** On every user connection the
  Iran server says only *which of its user ports* the user came in on — a
  number. It never names an address, so a compromised Iran server can reach
  only what the Kharej operator listed, never `127.0.0.1:22` or a database.
- **Setup** asks it on the Kharej server: the default panel, then *"Iran user
  ports with their OWN inbound here"* (Enter = none, all to the default).
- **Tunnel manager → `p) Ports`**, on either server, shows the whole table as
  that server knows it — its own half from its config, the other half as the
  other server reported it over the live link — and edits this server's half:
  on the Iran server add / remove user ports and turn UDP on or off; on the
  Kharej server give ports their own target (Enter = the same port on
  127.0.0.1), remove one, or change the default panel. After every change it
  says what — if anything — has to change on the other server, and applies it
  with the usual restart and automatic rollback. `hs2 status` shows the same
  table, `hs2 doctor` warns about a user port the Kharej server has no target
  for and about a target nothing listens on, and `hs2 ports -c <config>
  [add|remove|default|udp …]` is the command-line form.
- **Every transport with user ports, both directions, TCP and UDP:** mtcp,
  l3mtcp, tls and the datagram tun (udp/icmp/gre/ipip/ipx), direct and
  reverse; UDP (when forwarding UDP is on) reaches the same target as TCP.
  The port number costs 2–3 bytes once per connection (inside TLS on the TCP
  transports); on a datagram tun it rides on each UDP datagram only when the
  Kharej server has a `port_map` (or no default), so a tunnel without one sends
  its datagrams exactly as before. On a datagram tun the per-port traffic uses
  the tunnel-internal port 28444 on the Kharej server's tun address (28443 for
  the rest) — if a firewall there filters it, both servers say so and every
  port keeps reaching the default panel.
- **Mixed versions keep working exactly as before.** A newer Iran server in
  front of an older Kharej server: every port reaches its one panel (the
  Kharej side needs the new build for per-port targets — `hs2 status` on the
  Iran server says so). An older Iran server in front of a newer Kharej server:
  it does not say the port, so every connection reaches the default panel. An
  existing config without `port_map` behaves exactly as it always did.

## Datagram tunnels on throttled paths (tun over udp / icmp)

All carriers of a datagram tunnel go to the same server IP, and a policer on
the way (an ICMP rate limit, a per-IP throttle) sees their **sum**. hs2 watches
the pool as a whole: loss episodes far above the pool's usual loss that hit
most carriers at once with no queue building are a policer's signature (steady
random loss is the usual loss itself; congestion shows a queue first).

- Two such episodes within 30 s start a **test**: the whole pool is capped at
  90% of what got through on average, and stepped down on further episodes.
- If the episodes stop under the cap (a clean spell twice the old gap), the
  policer is **confirmed**: the pool is held there, re-probed 5% every 10 s,
  FEC parity is sized for the path's own loss (not the policer's drops, which
  more parity would only feed), parity counts inside the cap, and the
  autopilot adds no links for it.
- If the episodes keep their old rhythm even with the cap well down, the loss
  does not depend on our rate (a flapping path): the cap is lifted and the
  next test waits 5 min, then 10, 20 … up to an hour.

The log says what happens (`dg: policer suspected … testing`, `policer
confirmed`, `lowered to …`, `cap lifted`, `FEC at its ceiling …`, `cpu: … the
CPU is the bottleneck`).

`hs2 status -c <config>` and the tunnel manager show, per tunnel: loss of what
this side sends (pool-wide and the worst carrier), FEC parity and what it
rebuilt / lost, the policer cap when one is active, drops (no carrier, carrier
queue full, waited >50 ms, refused by the kernel, receive queue), and the
daemon's CPU use next to the whole server's. The same fields are in the live
status file under `/run/hs2/` (`loss_pct`, `max_loss_pct`, `parity_pct`,
`fec_at_ceiling`, `fec_recovered`, `fec_lost`, `send_refused`, `rx_dropped`,
`tun_drops`, `policed`, `police_confirmed`, `police_cap_mbit`, `cpu_pct`,
`cpu_cores`), plus packet counts by stage — `tun_read`, `sent_pkts`,
`recv_pkts`, `tun_written` — drops by reason (`drop_no_carrier`,
`drop_queue_full`, `drop_aged`) and one `carriers` line with an entry per
carrier: `id:state:sent/loss% rRATE/bwBTLBW FLAGS sSENT qQUEUE/SRTT` —
packets this side handed the carrier, the loss of what it sends as the other
server reports it, its pacing allowance `r`, the most it was seen to deliver
`bw` and what it really sent `s` (Mbit/s), the flags `P` (it sent at least
80% of its allowance at the last report), `S` (still in its fast start), `C`
(its send stage — the CPU or socket — not the path held it back lately), `M` (mute:
it, or the other server, hears nothing on it) or `-`, and the queue
its rate control sees on the path and its smoothed round trip (ms). Above 32
carriers the line gives the counts and the 10 with the most loss. In the fast
start `r` is an allowance, not a measurement: a carrier flagged `S` without
`P` keeps the last value it reached, so `r` far above `s` there means the
sender sent less than it was allowed (short of data), not that the path
takes it; a carrier short of CPU shows `C` instead, its `r` within about
twice its `s`. So a field test can see exactly where packets are lost.

**Where the send stage waits.** `hs2 status`'s `sending:` line (status
file: `send_mbit`, `send_held_pct`, `fq_wait_ms`, `write_us`, `per_write`)
covers the last couple of seconds: what the carriers' pacers sent, the share
of the time a carrier's writer waited for room in its pacer, the mean wait in
the fair queue in front of it, and the mean socket write (the system call —
and the shared socket's lock on gre, ipip and ipx, or with `HS2_RAW_TX=0`)
with the datagrams each carried. `pool:`
(`share_mbit`, `busy_queue_ms`) is the fair share per busy carrier and the
queue those carriers see. Writers wait for pacer room whenever the carriers
are the limit — on a full path as much as on a sender short of CPU (lab:
55-74% of the time either way); what tells the two apart is the carriers:
a path-bound pool shows `P` (`s` close to `r`) and a `q` of 5-20 ms, a sender
short of CPU `C` without `P` (`s` well under `r`), `q` near 0 and the server
saturated on the `cpu:` line. On a saturated server a carrier flagged `C` is
paced less tightly: the scheduler puts its send goroutine aside for tens of ms
at a time when another program (a busy panel, another tunnel) holds a core, and
the ordinary pacing then let it drain only a couple of ms of backlog in the
slice it got, so it sent well under its rate (a 12-27% throughput loss against
the pool rules off). It now keeps a larger catch-up while saturated, so it fills
that slice; interactive packets still take the fast lane, so their latency is
not the cost. A residual gap to the rules-off path remains — the price of not
over-committing the rate, which would flood a shared path when the CPU frees.

**The server's CPU.** hs2's own CPU (`cpu_pct`, % of one core) does not say
whether the server has any left: a 2-core server shared with another tunnel
can be saturated while hs2 shows 60%, and then every carrier sends late
however good the path is. So the `cpu:` line also shows the whole server —
busy across all cores, softirq and steal (`host_cpu_pct`,
`host_softirq_pct`, `host_steal_pct`, `host_cores`) and the share of the
time tasks waited for a core (`psi_cpu10`, `psi_cpu60`: the kernel's CPU
pressure, absent on kernels without it) — and says `SATURATED` when the
server stays at 90% busy or 40% waiting (`host_saturated`; the log says when
it starts and ends). `net:` (`host_out_discards`) counts the IP packets the
kernel discarded on output since hs2 started, for the whole server and every
program on it: a full interface queue, a firewall's drop — and, on an icmp
listener, the kernel's own echo reply to every tunnel packet received, which
the tunnel suppresses on purpose. So it is shown, never alarmed on. A raw
socket's queue drops are silent (the kernel tells the sender they were
sent); over icmp the carriers' send-only socket asks the kernel to report
them, and `drops:`'s "refused by the kernel" (`send_refused`) counts this
tunnel's own exactly. `hs2 doctor`
measures the server for a second (`server cpu`) and warns when it is short
of CPU.

Each inner flow is pinned to one carrier for as long as it lives (a pool resize never moves a live flow), so inner TCP never sees reordering from the pool.

**Ping under load.** Each carrier's send queue is fair across its flows and
serves interactive ones first: a flow with nothing queued and under 256
kbit/s lately (a game, a call's audio, DNS, ping, a remote shell) goes ahead
of the downloads, and through a fast lane in the carrier's pacer; downloads
share the carrier by bytes, and a full queue drops from the flow with the
most queued. On a 20 Mbit/s bottleneck with 8 downloads, ping through the tun
went from 66 ms (p50) to 12 ms at the same throughput. `HS2_DG_FQ=0` turns it
off (one FIFO per carrier, as before).

A high ping *on the client* while it downloads (a speedtest's "loaded" or
"download" ping) is usually the user's own access link — the LTE/Wi-Fi
router or modem queueing its own download (bufferbloat) — not the tunnel.
To tell them apart, ping the kharej server from the **Iran server** at the
same time: if that stays flat while the client's ping climbs, the queue is on
the client's side of Iran.

**Carriers share the bottleneck.** All carriers of a pool go between the same
two servers, so they meet at the same bottleneck and each one's delay signal
is the queue they all build. Three rules keep them from fighting over it: a
carrier leaves its fast start once a queue has stood for ~300 ms while it
carries a real part of the traffic (before, a carrier whose users' TCP
filled the path first could stay unpaced, and the queue then sat in the
bottleneck instead of in the fair queue above); while a queue stands every
busy carrier grows toward the pool's fair share, so a carrier that came late
is not left with a sliver; and the carriers' base-delay probes fall on one
shared clock, so the queue really empties when they measure. Behind a 30
Mbit/s bottleneck with 8 downloads over 4 carriers, ping through the tun
under load was 17-19 ms (p50) and at most 34 ms (p99) in every run, where it
had ranged from 11 to 114 ms with some runs losing up to a quarter of the
pings.

A fourth rule is for a sending server short of CPU, where the path is not
the limit at all. Its carriers' pacers cannot keep up with their own rate, so
no carrier ever used its allowance: all stayed in their fast start, with an
allowance up to 18 times what they sent. Now a carrier that does not use its
allowance while its send queue drops packets, or its writer waits for room
in its pacer for a quarter of the time or more, is held back by its send
stage (flag `C` in the `carriers` line): it leaves its fast start, its
allowance stays within twice what it really sends, its pacer keeps the
credit of a late wake-up (up to 10 ms) instead of losing everything past
2 ms, and once the CPU lets go it regrows 25% per report until a queue
appears. In the lab, with the sender held to 0.6 of a core, that carried 27%
more (212 → 270 Mbit/s) with about 23% less CPU per Mbit/s; a path-bound pool is
unchanged. `HS2_FAIR_SHARE=0` turns all four rules off.

**Less CPU per gigabyte.** On a small server the datagram tun's limit is
usually the CPU, and most of it went on system calls: one per datagram on the
socket and one per packet on the tun. Now:
- datagrams go and come several per system call (`sendmmsg`/`recvmmsg`) on
  the raw and udp sockets;
- the tun is opened with TCP offload: the kernel hands hs2 one TCP packet of
  up to 64 KB, which hs2 cuts into the usual MTU-sized packets itself, and on
  the other server consecutive packets of one connection are written to the
  tun as one. Nothing changes on the wire, and an older hs2 on the other
  server works with it.

`hs2 status` shows it: `tun: TCP offload on · N reads gave M packets (41.3
each) · … writes carried … packets (21.6 each)` (or why it is off), plus any
malformed packets the kernel handed over and merged packets it refused (those
go in one by one). In the lab (icmp, reverse,
2 cores a side) a download went from ~450 to ~650 Mbit/s with 27-39% less CPU
per GB on each server. `HS2_TUN_OFFLOAD=0` and `HS2_RAW_BATCH=0` turn each
part off; a kernel that refuses the offload gets plain packets (the start
line says so). `HS2_PPROF=127.0.0.1:6060` serves CPU profiles on the loopback
address for measuring a busy server (off unless set; any non-loopback
address is refused). On a production box prefer `HS2_PPROF=unix` (sec370): a
unix socket `/run/hs2/pprof-<pid>.sock`, mode 0600, that only root can
connect to (`unix:/path` picks the path; `curl --unix-socket PATH http://x/debug/pprof/`).
A loopback port is open to every local user. On the same listener `/debug/hs2sched` prints a few
runtime/metrics counters (goroutines created/live/runnable, allocations, CPU,
the scheduler-latency histogram), cheap enough to poll at 10 Hz.

Over icmp, the carriers to one server send through a send-only raw socket of
their own beside the shared receive socket, without the shared socket's lock:
on it every carrier waited for the others (Go's lock, then the kernel's), and
on a busy server one carrier's writer, put aside by the scheduler while
holding them, held all the others back. The packets on the wire are the same
bytes as before (the outer IP header is built from the receive socket's own
settings). A datagram too big for the device without DF still goes out
fragmented through the shared socket; if the send-only socket ever fails, its
carriers go back to the shared one (logged once). Over a udp listener, the
batch sends drop Go's lock the same way. `HS2_RAW_TX=0` turns both off.

**A carrier cut on its own heals in about a second.** The other server sends
feedback on every carrier ten times a second, so a carrier that has heard
nothing for 1 s while another carrier still hears the other server has lost
its own way through (its icmp echo id or its port dropped on the path, its
state lost on the other server). New flows avoid it, its flows move at their
next packet, and the other server is told so its flows leave it too (a cut in
one direction only heals on both sides); at 3 s it is closed and replaced.
The log says `dg: carrier N has heard nothing from the other server for 1.2s
while 5 other carrier(s) still do — …` and `dg: carrier N heard nothing for
3.2s — closed; a new carrier replaces it`; the `carriers` line flags it `M`
and `hs2 status` counts the closed ones (`mute_closed`). When no carrier hears
the other server it is the path or the other server, not one carrier: then
the pool dials a scout every 5 s instead.

## How the icmp tunnel looks on the wire (and what it cannot hide)

The icmp encapsulation is shaped so a passive or stateful classifier cannot pick
it out of ordinary ping by its *form*:

- **No fixed constant in the carrier header.** There is no framing magic. The
  carrier's own structured header — its tag, wire sequence and FEC fields — sits
  after an 8-byte per-packet nonce and is XOR-masked with a ChaCha20 keystream, so
  on the wire it is never a stable value or a readable counter. Above it, the ICMP
  **id** and **echo sequence** stay in the clear *on purpose*, shaped to look
  exactly like an ordinary ping: a per-link id (like a ping's pid), and a sequence
  whose high byte is a keyed per-direction tag and whose low byte is a small
  ascending counter. Direction is told apart by that keyed sequence byte — not the
  id, which NAT may rewrite.
- **Ping-like exchange.** Requests carry DF=1 and replies DF=0, exactly as the
  kernel's own ping does. Each reply takes its own ascending echo sequence (never
  a repeat), and the pool keeps roughly **one reply per request** like a real
  ping: whichever direction is light is topped up with cheap filler echoes — a
  request on the side that sends requests, a reply on the side that sends replies
  — so the heavy, data-carrying direction pays nothing (this holds in both direct
  and reverse).
- **Size.** Small packets, keepalives and fillers are padded to a handful of size
  buckets, so a frame's size no longer tracks its payload. Bulk packets (already
  near the MTU) are left as they are, so the bulk direction carries no padding
  overhead. This applies to every datagram encap (udp/icmp/gre/ipip/ipx); set
  `HS2_DG_PAD=0` to turn padding off entirely for the last few percent of goodput.

- **Stronger timing/id camouflage, opt-in (`HS2_ICMP_CAMO=1`, set on BOTH
  ends).** The default shaping above leaves two timing tells a stateful
  classifier could key on: a fixed ~10 Hz feedback beat (at idle, the only
  packets on the wire) and a fixed ~0.25 Hz dip as the whole pool base-probes
  together every 4 s. With this flag the feedback cadence is jittered and an
  idle carrier falls quiet (keepalive, ~5 s jittered, keeps the link alive), so
  a near-idle tunnel stops beaconing; the shared probe schedule is jittered off
  its fixed grid without desynchronising the pool (so the min-RTT measurement
  stays clean); and link ids are drawn as a pid-like ascending cluster rather
  than uniform-random 16-bit values. It changes only SEND TIMING and the id
  draw — not the wire format — so it needs no agreement with the peer and an
  old peer is unaffected (but set it on both ends to shape both directions).
  Honest limits: during an active download the receiver→sender feedback
  direction is mostly feedback, so its cadence is only jittered, not removed;
  and the per-flow sequence tag and the request/reply correlation are NOT
  changed — making the reply echo the request (full ping correlation) was
  evaluated and deferred because every variant trades one tell for another
  (a new id mismatch, or silencing the host's own ping) while the filtering
  seen in the field keys on size and volume, not sequence correlation.

The data itself is always end-to-end AEAD-encrypted (ChaCha20-Poly1305); the
obfuscation is cosmetic and keyed separately — it only removes patterns, it is
not the security boundary. This release changed the icmp wire format: it is **not
compatible with older hs2 icmp tunnels**, so upgrade both ends together.

**What it cannot hide — volume.** You cannot move real throughput and still look
like an ordinary ping. A normal ping is a slow trickle of tiny, low-entropy
packets; encrypted bulk is a stream of large, high-entropy ones. Framing erases
*patterns*, not raw rate, so a single server IP exchanging ICMP echo with one peer
at hundreds or thousands of packets per second is itself the tell — no amount of
header shaping changes that. The real mitigation is **deployment, not framing**:
spread the load across several server IPs so no single IP pair carries a
ping-unlike rate — `bind_local_ip` and multiple exit IPs let you split it across
IPs (several carriers to one IP do not help here, since they share the pair —
which is why a tun over icmp runs at most **8** carriers unless `max_links`
fixes a number: past that, more echo ids to one host add no bandwidth, only a
pattern ping never makes). And
reserve icmp for paths that pass *only* ICMP — where a path also passes udp or
tls, those carry far more per IP without pretending to be ping.

## What the installer checks for you

- **"Ready" means packets cross.** The server that pastes the link starts
  second, so the installer waits (up to 40 s) until the tunnel really carries
  traffic — a live authenticated link, or the other side's tun IP answering —
  before it says ready. If nothing comes back (typical: GRE / IP-in-IP / a raw
  protocol dropped on the path) it says so, names the likely cause and exits
  with an error; the service stays installed and connects by itself if the
  path opens later.
- **No tunnel port for raw encapsulations.** tun over icmp / gre / ipip / ipx
  rides a bare IP protocol, so no port is asked or put in the link.
- **The icmp tunnel keeps normal ping working.** Only the kernel's replies to
  the tunnel's own packets are dropped — by an nftables rule, or iptables — so
  the server keeps answering ordinary ping. If neither nftables nor iptables is
  usable it falls back to `net.ipv4.icmp_echo_ignore_all=1`, which *does* silence
  all ping replies while the tunnel runs (it logs a warning asking you to install
  nftables; `HS2_ICMP_SUPPRESS=nft|iptables|global` forces a method). The rule is
  removed when the tunnel stops; one left by a killed daemon is removed by the
  next start or by `hs2 cleanup` (never another running tunnel's). The kernel
  still builds each reply before the rule drops it (a copy of every tunnel
  packet received as an echo request — in reverse, the download on the Iran
  server); on a server that runs only the tunnel, `systemctl edit <service>`
  with `Environment=HS2_ICMP_SUPPRESS=global` stops it answering ping at all
  and saves that work.
- **The download is checked** against `hs2-linux-amd64.sha256` (catches a
  broken or altered download; it is not a signature — protect the GitHub
  account with 2FA, and pin a reviewed commit with
  `HS2_REPO_RAW=https://raw.githubusercontent.com/<owner>/<repo>/<commit>` if
  you need that). The full sha256 is printed so both servers can be compared.
- **Backups** (`/root/hs2-backups`, root-only, they contain the tunnel key)
  keep the newest 10 (`HS2_KEEP_BACKUPS`). Uninstall stops only this tunnel's
  process, never another hs2 tunnel on the same server.

## What changed in v3

- **One data path for all modes.** `tls` and `l3mtcp` used to carry IP packets
  (TCP inside TCP) and built multi-second queues under load; they now use the
  stream core. The tun interface remains in those modes as a **side channel**
  for ping and light non-TCP traffic, with a 60 ms queue-time limit — it is
  not a bulk path: under load it drops (the log then says `l3: dropped N
  packets in 30s on the tun side channel`), while the user ports, which ride
  the streams, are unaffected. For bulk traffic over a routed tun, use tun
  over udp/icmp (the datagram pool).
- **Connections spread across links.** Connections that arrived together all
  landed on the first link, so per-connection throttling capped the whole
  burst. They are now spread evenly.
- **Latency tuning measured in a lab** (lossy, throttled, long-haul paths):
  BBR on every link socket, a 32 KiB unsent-data limit, 16 KiB stream frames,
  and an adaptive link pool (2 up to a hardware-sized ceiling) sized live by
  the autopilot (see above).
- **Authenticated links.** Both ends prove the shared key bound to the exact
  TLS session (TLS exporter), so an interceptor with a forged certificate can
  neither read nor hijack the tunnel. v2 had no protection against that.
- **UDP forwarding** (`"udp": true`), `bind_local_ip` and `user_listen_ip`
  now work in every mode.

Lab results, v2 → v3 (median of 3 runs; 80–120 ms RTT; "throttled" = 0.5% loss
and a 10 Mbit/s cap on every single connection):

| path, mode           | throughput (Mbit/s) | latency under load (ms) | new connection (ms) |
|----------------------|---------------------|-------------------------|---------------------|
| throttled, `mtcp`    | 37.3 → **47.2**     | 234 → **202**           | 340 → **329**       |
| throttled, `l3mtcp`  | 34.8 → **47.1**     | 256 → **203**           | 526 → **343**       |
| clean 50 Mbit, `tls` | 42.2 → **46.3**     | 201 → **114**           | 399 → **138**       |
| slow 8 Mbit, `mtcp`  | 7.5 → **7.6**       | 1078 → **628**          | 1576 → **394**      |

`tls` is a single link, so under per-connection throttling it cannot exceed
the per-connection cap; use `mtcp` there.

## Requirements

- Two Linux servers (tested on Ubuntu 22.04+), root access.
- `net.ipv4.tcp_mtu_probing=1` on both (hs2's tuning sets it when it runs as
  root; `hs2 doctor` warns when it is not 1).
- **TLS modes only** (`mtcp` / `l3mtcp` / `tls`, and tun-over-tcp): a domain whose
  A record points to the **kharej** server, and port 80 free on kharej during the
  first install (for the certificate) — or an existing Let's Encrypt certificate.
  The `udp` / `auto` transports and the datagram tun encaps (udp/icmp/gre/ipip/ipx)
  need **no domain and no certificate** — they authenticate with the shared key.
- A free tunnel port on the kharej server (default 2096) for the port-based modes;
  the raw encaps (icmp/gre/ipip/ipx) ride a bare IP protocol and use no port.

## Install

### 1. Kharej (foreign server)

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/aliyaghoobi2323-cloud/hs2-/main/install.sh)
```

Choose **1**, pick a transport, then answer its prompts — for a TLS transport:
domain, tunnel port, panel inbound (the default for every user port, plus
optional per-port targets), mode, UDP; for a datagram transport
(`auto`/`udp` or a raw tun encap): the encapsulation and tunnel settings (no
domain or certificate). At the end it prints a **`hs2://…` setup link** — copy it.

### 2. Iran server

```bash
bash <(curl -fsSL https://raw.githubusercontent.com/aliyaghoobi2323-cloud/hs2-/main/install.sh)
```

Choose **2**, paste the `hs2://` link, pick the user port(s).

> If GitHub is unreachable from the Iran server, copy `hs2-linux-amd64` and
> `install.sh` from the kharej server into `/root/hs2/` and run
> `bash install.sh` there; the installer falls back to the local binary.

### 3. Point clients at Iran

In your panel, take a client config and change only its **address** to the Iran
server's IP (and port, if you chose a different one). Everything else — UUID,
SNI, security — stays the same.

## Upgrade an existing install (one command)

v3 is **not** wire-compatible with v2, and this release also changed the **icmp**
wire format — so both ends of a tunnel must run the same build. Upgrade the
**kharej server first, then Iran**; the tunnel is down only between the two.
Config and the `hs2://` link stay the same:

```bash
curl -fsSL https://raw.githubusercontent.com/aliyaghoobi2323-cloud/hs2-/main/install.sh | bash -s upgrade
```

If the Iran server cannot reach GitHub, copy the new binary from kharej first
(`scp /usr/local/bin/hs2 root@IRAN_IP:/root/hs2/hs2-linux-amd64`), then on Iran
run `cd /root/hs2 && bash install.sh upgrade`.

The upgrade first saves a backup (`/root/hs2-backups/`: binary, units, their
drop-ins, configs, certificates) and then restarts each tunnel and checks the
**running** binary is the new one. A drop-in that runs another binary
(`ExecStart=/usr/local/bin/hs2-r31 run -c …`, common on hand-tuned servers) is
pointed at `/usr/local/bin/hs2` with the same arguments; the old file is kept
as `override.conf.pre-upgrade`. Check with `systemctl cat hs2` and
`readlink /proc/$(systemctl show -p MainPID --value hs2)/exe`. A server where
rel52's installer turned an alert check (`hs2-alert-<unit>.service`) into a
second tunnel daemon is healed by the next upgrade (rel53): the unit is the
alert check again and only one `hs2 run` per config is left. Upgrade with
rel53's `install.sh`, not rel52's.

**Roll back** the binary and units to before the upgrade:
`cd /root/hs2 && bash install.sh restore` (the newest backup; or name a file
from `/root/hs2-backups/`). **Uninstall:** `bash install.sh uninstall`.
Uninstall and tunnel delete also remove the peer-IP list hs2 saved next to the
config (`<config>.peer-ips`, rel69r), so a new tunnel of the same name starts clean.

Existing configs keep their mode. To switch, edit `"carrier"` in
`/etc/hs2/config.json` on both servers and `systemctl restart hs2`.

### Zero-downtime upgrade (ZDU, optional, rel69r)

A normal upgrade restarts the tunnel, so every user reconnects once. With
**zero-downtime upgrade** (ZDU) the running hs2 hands its listening ports and
its tun device to the new binary instead: new users go to the new process at
once, while the users already connected stay on the old process until they
finish. Nobody is cut by the upgrade. ZDU is **off** until you turn it on per
tunnel, and it is not needed for normal `bash install.sh upgrade` use.

**What it needs**

- Both servers run rel69r or newer (`hs2 version --features` says `zdu`). Turn
  it on on the Kharej server first, then on Iran: a handover is refused until
  every connected peer runs ZDU too.
- Reverse mode (Iran listens, Kharej dials). Direct mode is refused; use a
  normal restart there.
- The four scripts from the release, `hs2-src/install/zdu/`
  (`hs2-zdu-lib.sh`, `hs2-safe-deploy.sh`, `hs2-zdu-install.sh`,
  `hs2-zdu-upgrade.sh`), copied together into one root-owned directory, for
  example `/root/zdu/` (`chown -R root:root /root/zdu; chmod 700 /root/zdu;
  chmod 755 /root/zdu/*.sh`).
- A systemd drop-in that holds the tunnel's `ExecStart` line. The scripts
  change only that line (the last `*.conf` in `/etc/systemd/system/UNIT.service.d/`
  with `ExecStart=/…`). If the tunnel has none yet, copy the line from the unit:

```bash
U=hs2                                             # your tunnel's unit name
grep '^ExecStart=' /etc/systemd/system/$U.service # e.g. ExecStart=/usr/local/bin/hs2 run -c /etc/hs2/config.json
mkdir -p /etc/systemd/system/$U.service.d
printf '[Service]\nExecStart=\nExecStart=/usr/local/bin/hs2 run -c /etc/hs2/config.json\n' \
  > /etc/systemd/system/$U.service.d/40-bin.conf
systemctl daemon-reload
```

- Every binary goes to its **own new path** (`/usr/local/bin/hs2-rel69r`,
  `/usr/local/bin/hs2-rel69s`, …), root-owned, mode 755, never written in place.
  The scripts check its sha256 (give at least the first 8 hex digits).

**Turn it on (one normal restart per server).** Start the scripts with
`systemd-run`, so a dropped ssh session cannot stop them half-way:

```bash
cp hs2-linux-amd64 /usr/local/bin/hs2-rel69r15p38 && chmod 755 /usr/local/bin/hs2-rel69r15p38
systemd-run --collect --unit=hs2zduinst /root/zdu/hs2-zdu-install.sh $U /usr/local/bin/hs2-rel69r15p40 9df12899
cat /root/hs2-safe-deploy.$U.out                  # OK … or the reason it stopped
```

This writes two drop-ins (`30-zdu.conf`: the unit tells systemd when it is
ready; `31-zdu-env.conf`: `HS2_ZDU=1`), switches the binary and restarts once
(users reconnect this one time). If the tunnel does not stay up for 45 s, the
old binary and the old drop-ins are put back by themselves.

**Upgrade with no outage (every later release).** Put the new binary at a new
path, then:

```bash
systemd-run --collect --unit=hs2zdu /root/zdu/hs2-zdu-upgrade.sh $U /usr/local/bin/hs2-NEW <sha256-prefix>
cat /root/hs2-zdu-upgrade.$U.out                  # OK | REVERTED | REFUSED … | ABORT …
```

The new process takes over the ports, then runs a **45 s probation**. If it
dies or stops answering in that time, the old process takes the ports back by
itself (`REVERTED`): nothing changed and nobody was cut. After `OK` the drop-in
points at the new binary (for future restarts) and the old process keeps
serving its existing users until they leave or until the next HH:03 UTC,
whichever comes first. Do Kharej first, then Iran, one server at a time; a
second handover on the same server is refused while the old process is still
draining (`REFUSED drain running`; wait for `DRAIN-END` in
`/run/hs2/$U.handover`).

**When it refuses (and changes nothing):**

- **HH:00–HH:03 UTC** of every hour: the window of the hourly reconnect storm
  (the Kharej side's scheduled restart). Start at HH:10–HH:35 to keep the
  probation and the drain clear of it. A server whose storm comes at another
  minute sets `HS2_ZDU_STORM_MIN` (default 1) in the unit's environment.
- The unit's `HS2_*` environment (drop-ins, `EnvironmentFile`) differs from the
  running process's: the new process inherits the running environment, so a
  changed key needs a normal restart (`hs2-safe-deploy.sh`) instead.
- Direct mode, a peer that does not run ZDU, a drain still running, a binary
  with a wrong sha256, on a writable path or without the `zdu` feature.

**Roll back.**

- Within the probation: automatic (`REVERTED`).
- After `OK`: hand over again with `hs2-zdu-upgrade.sh`, pointing it at the
  previous binary (it is still on disk; `/etc/hs2/last-good.$U.conf` records the
  last good one).
- To a binary from before rel69r (no `zdu` feature):
  `systemd-run --collect --unit=hs2deploy /root/zdu/hs2-safe-deploy.sh $U /usr/local/bin/hs2-OLD <sha256-prefix>`.
  It is a normal restart, and it removes `30-zdu.conf` by itself.
- Turn ZDU off: `/root/zdu/hs2-zdu-install.sh --remove $U` (both drop-ins go;
  the next restart is a normal one). Do this **before** `bash install.sh restore`
  to a pre-rel69r backup: an old binary never reports "ready", so with
  `30-zdu.conf` still in place its start would wait 90 s and fail.

`bash install.sh upgrade` keeps working on a ZDU tunnel: it is a normal upgrade
(users reconnect once) and points the `ExecStart` drop-in at `/usr/local/bin/hs2`.

**Duplicates during a handover (fixed in rel69r).** For a few seconds of a
handover both the old and the new process of the other server send packets. On
the full-tunnel (`l3mtcp`) path the receiving side used to see some of them
twice (`ping` showed `DUP!`, UDP apps got repeated datagrams). rel69r removes
duplicates per sending process, so a handover between rel69r servers shows none
(lab: 0 duplicates, 0 lost). A server still on an older build may show a few
`DUP!` replies while the other side hands over; they are harmless.

### Upgrading from r31 / r34 (rel40, rel52, rel53)

An r31 or r34 config runs **unchanged** on rel40: no new field is required,
nothing is rewritten, and a config without a `front` keeps the TLS front on
every IP (Reality is used only after you turn it on per IP, `hs2 reality
front` / new menu → 4). Behaviour changes only where a **new default** applies.

What changes for an existing deployment after the upgrade:

| what | where | before (r31 / r34) | after (rel52 / rel53 / rel54) |
|------|-------|--------------------|---------------|
| `HS2_LB_JUDGE_DATA` — the LB judge counts only dials that failed before TCP connected (a front's handshake failure no longer lowers a path) | both sides | off | **on** |
| `HS2_LB_RESCUE` — a light user whose only sub sits on a lowered / cut path gets a copy on a good path, at once | Iran (edge) | off | **on** |
| `HS2_LB_RESCUE_CALLFREE` — those rescue copies stay off the links a call is using | Iran (edge) | off | **on** |
| `HS2_LB_RESCUE_CUT` — a light user on a path the judge holds CUT (not merely lowered) gets its copy past the budget even while raw, and a dual one gives its sub on the cut path up through the close handshake (own bound, `HS2_LB_RESCUE_CUT_PER_SEC`, 600/s; stuck59, default since stuck61) | Iran (edge) | off | **on** |
| `HS2_LB_RESCUE_CUT_L3` — the TUN lane (ping, games, small packets) and its dup copy leave links on paths this tunnel's judge holds cut (stuck59/60; not a default: with both keys the lab download was 5.5% lower, see CHANGELOG stuck61) | both sides | off | off |
| `HS2_LB_CALL_LATE` — a call whose copy on one path runs >= 100 ms and twice behind its copy on another gets a fresh sub off that path and gives the late one up (acts only with `HS2_LB_RESCUE` on; since rel51 it also runs the stuck-call trigger: a call whose subs all sit on one path whose sockets stay in loss recovery / backlog for 500 ms, or that receives nothing for 600 ms while sending, gets a fresh sub off that path) | Iran (edge) | off | **on** |
| `HS2_REFILL_WAIT_MS` / `HS2_REFILL_WAIT_BYTES` — after a link loss the edge holds a new connection up to 300 ms for a link with the fewest bytes (branch start42) | Iran (edge) | off | **300 / 1** |
| `HS2_START_DIAL` — the first pool, and a pool back after an outage, dial through a start gate (32 at a time) | kharej (exit) | off | **on** |
| `HS2_MCONN_STRIPE_RESEND` — a striped connection's failed write is kept and resent when its link dies, with a 3 s last-sub grace (`HS2_MCONN_STRIPE_GRACE_MS`; rel49) | both sides | off | **on** |
| `HS2_MCONN_STRIPE_FAST` — a single upload's stripe widens fast (doubling chain, several pool links at once, 3 standing reserve links `HS2_MCONN_STRIPE_FAST_RESERVE`, 0 = no reserve; rel54). **On by default again since rel54c** by the operator's decision: one heavy upload gets +35–60 % single-connection upload; measured cost during that one heavy upload (whole lab, n=12): light p99 crowd +3 ms, echo +7.7 ms, ping +2 ms, game +1.6 ms. Turn off with `HS2_MCONN_STRIPE_FAST=0` on Iran | Iran (edge) | off | **on** |
| `HS2_MCONN_STRIPE_FAST_SOLO` — the fast rule only for an upload that stripes alone; while another upload stripes, uploads widen the rel53 way (rel54b) | Iran (edge) | off | **on** |
| `HS2_MCONN_STRIPE_FAST_EARLY_MS` — in a raw connection's first second the upload rate is sampled every 200 ms, so a fast upload upgrades to stripe in ~400 ms (rel54) | Iran (edge) | off | **200** |
| `HS2_MCONN_STRIPE_UP_PATHQ` — the upload stripe gate reads the light users' queue per path, not only the overall one (rel54) | Iran (edge) | off | **on** |
| `HS2_MCONN_STRIPE_UP_SPLIT` — the upload stripe gate grows on the median of 3 samples over the path's learned noise floor (its 30 s lower decile, capped at 10 ms) and cuts on the latest sample alone (10 ms floor, 67 % of the target), so the path's standing 3–7 ms queue no longer holds the stripe narrow while a queue spike still cuts at once (gate74: one upload +31 % in the production-like lab, light users' p99 unchanged). Turn off with `HS2_MCONN_STRIPE_UP_SPLIT=0` on Iran; tuning: `HS2_MCONN_STRIPE_UP_GROW_BASE_MAX`, `HS2_MCONN_STRIPE_UP_CUT_BASE_MAX` (ms), `HS2_MCONN_STRIPE_UP_CUT_PCT` | Iran (edge) | off | **on** |
| `HS2_LB_SILENT` — a blackholed path (its links have data waiting and get nothing acked while the other paths read) is read as 100 % loss and cut within ~7-12 s, held out while dark (only a byte acked ends the silence), and a path cooled for dials that got no SYN-ACK is probed every 2 s, so it is back 2-8 s after the blackhole clears (bh93-bh101); `HS2_LB_SILENT_REGROW` (lab key, off: no measured gain) lets the rebalance retire more idle links a round while such a path regrows | kharej (exit) | off | **on** |
| `HS2_MCONN_RESCUE` — a light connection (raw, and records-mode through `HS2_MCONN_RESCUE_REC`) whose path goes silent for 1.5 s is resent on a good path from a bounded per-connection ring (raw 128 KB / 64 MB total, records 32 KB / 48 MB total); blackhole lab: failed connections -74 %, 6.7 h soak memory flat, 0 failed rescues; costs: kharej +~80 MB in the bounded pools, crowd p99 +25 ms only inside blackhole windows (er91-er97, rel61). Both sides must run rel60+ (capability-negotiated: an older peer simply gets no rescue) | both sides | off | **on** |
| `HS2_MCONN_STRIPE_KEEPSTALL` — a striped heavy stream (download or upload) keeps each sub's chunks until the peer has read them, closes a sub whose link went dark (no ack progress, checked against its TCP state) and resends its chunks on a live sub; the receiver opens hole reorder room only after 1.5 s without progress. Blackhole lab: a heavy download/upload through a path that goes dark for 60 s survives (0 zero-throughput seconds) where it used to stall; quiet light p99 and throughput not worse than off (hs112-hs132, rel63). **Both sides need it** (rel63c+) for the full effect: the receiver opens its hole rooms only toward a peer that announces KEEPSTALL (capability ext bit10, hs133), so with one side on, a dark path behaves as before (r63d: an exit-only pair kept no dark protection, 3/6, and +120 MB exit RSS); a mixed pair is memory-safe either way. Roll out the exit (kharej) first, then Iran right after. `HS2_MCONN_STRIPE_KEEPSTALL_IDLE` (mb174, rel67b, on) frees what quiet connections keep, see the in-code defaults | both sides | off | **on** |
| `HS2_MCONN_RESCUE_JOINPICK` / `HS2_MCONN_RESCUE_SCALE` — a rescue join goes only to a link with fresh progress, on another Iran IP than the paths it leaves (a whole-IP outage darkens every path of that IP); the rescue ring budgets (records 48 MB, raw 64 MB) grow with the connections keeping a ring, capped at 4 % of MemTotal (`HS2_MCONN_RESCUE_RAMPCT`). Production-topology lab (6 Iran IPs × 2 kharej IPv4 + IPv6, whole-IP outages): JOINPICK cuts lost rescue joins, SCALE takes the exit's NAKs to ~0 for ~+100-270 MB on the exit (rs145, rs146). `HS2_MCONN_RESCUE_RETRY` (rel64): a rescue join lost before its answer (closed, or its link gone silent) is replaced once on another path, records lost joins ~106 -> ~19 a run with JOINPICK (rs146) | JOINPICK and RETRY Iran (edge), SCALE both sides | off | **on** |
| `HS2_LB_CUT_NONEW` — a path the dialing side reports cut gets no new connections (0 in the steering draw, and its links sort after every other link, before pressure, so a cut path's empty probe links no longer win new connections under a crowd's churn; with every path cut nothing changes). Flapping path lab (dark 25 s / clean 25 s): 0 vs 73-111 failed crowd connections in dark phases 2-5; single blackhole and quiet runs unchanged (fl107/fl108) | Iran (edge) | off | **on** |
| `HS2_RETIRE_KEEP_IDLE` — a pool shrink no longer resets live idle user connections (SSH, push, long-poll, IM keepalives, xray mux) on retiring links: they are reclaimed only after 60 m idle (`HS2_RETIRE_KEEP_IDLE_MIN`) instead of 5 m, and the 20 m trickle force-close is skipped; above max_links the surplus retiring links with the fewest connections still follow the old rules, cut-path drains unchanged. Production edge closed ~8.7k idle user conns a day this way; lab 0 vs 34 EOF on 900 idle conns (id125/rk127) | Iran (edge) | off | **on** |
| `HS2_MCONN_STRIPE_DL_FAIR` — the download fast-stripe slot is a 3 s lease taken only by a download's first growth (before, one long background download that once striped fast held it for its whole life), and a download at >= 80 Mbit/s may take one of 4 stripe slots past the 8-connection stripe cap (uploads and slow streams never). A single download among 3-10 background users: lab 427 -> 752 Mbit/s mean, p10 217 -> 393, striped at ~1.5 s in 10/10 runs; background users' throughput and light p99 unchanged (cs141/df142) | Iran (edge) | off | **on** |
| `hs2-menu` with no argument | installer | classic menu | classic menu (new menu: `n`, `hs2-menu --new`, `HS2_MENU=new`, `default_menu=new` in `/etc/hs2/menu.conf`) |

These keys (eight since rel52, three more Iran-side upload keys in rel54) are part of the production default table, so (like every key
in it) they apply only on **reverse `l3mtcp`** tunnels and not under
`HS2_DEFAULTS=legacy`; every other carrier and direct mode keep all keys off,
exactly as in r31. Every other key of that table already had its r31 / r34
value. The service log names what is in force at start (`defaults: production
set on (…)`).

Still **off** by default (nothing changes unless you set them):
`HS2_LB_CALL_RESCUE`, (`HS2_LB_CALL_STUCK=0` turns the stuck-call trigger off; since rel51 it runs under `HS2_LB_CALL_RESCUE` or `HS2_LB_CALL_LATE`),
`HS2_LB_RESCUE_RAW`, `HS2_LB_EVAC`, `HS2_LB_FAST_VERDICT`,
`HS2_MCONN_STRIPE_REBUILD` (rel52, Iran: after the pool falls under half of its
recent peak, a striped upload uses one stripe sub beside its primary for
`HS2_MCONN_STRIPE_REBUILD_MS`, default 5000, while that pool rebuilds; the
window is per tunnel; a first lab u8 battery gained (n=6+6) but the
confirmation round did not replicate it on either lab, so it stays a lab
key — `docs/reality-architecture.md` §11.11.7), and the lab-only
trace keys `HS2_MCONN_TRACE`, `HS2_MCONN_TRACE_PORT`, `HS2_MCONN_TRACE_GAME`
(rel52: also traces game-like light two-way connections); the up54–up57 lab keys `HS2_MCONN_STRIPE_XDIR`, `HS2_MCONN_STRIPE_UP_NOSHARE` (Iran) and `HS2_STRIPE_UP_SUB_WIN_MB` (kharej) stay off; fl107's `HS2_LB_CUT_NONEW` is a default since fl108 (see the table).

Behaviour that changed without a key since r31: a whole-peer outage no longer
cools the non-primary LB paths (rel51); refused dials before the peer listens
do not start the start back-off (rel47); on Reality fronts only, the
EncryptedExtensions and the post-Finished records match the target (ee51,
§11.8.3 of `docs/reality-architecture.md`). Release notes for an r31
deployment: the rel52 entry of `CHANGELOG.md`.

Restore the old behaviour:
- **exactly r31 / r34:** turn the eight new keys off in the tunnel's unit (a
  drop-in, e.g. `systemctl edit hs2`):
  `Environment=HS2_LB_JUDGE_DATA=0 HS2_MCONN_STRIPE_RESEND=0` (both servers),
  `Environment=HS2_LB_RESCUE=0 HS2_LB_RESCUE_CALLFREE=0 HS2_LB_CALL_LATE=0 HS2_REFILL_WAIT_MS=0 HS2_REFILL_WAIT_BYTES=0`
  (Iran), `Environment=HS2_START_DIAL=0` (kharej), then
  `systemctl restart hs2`;
- **before rel58** (back to rel54c defaults): `Environment=HS2_MCONN_STRIPE_SHARE_COPIES=0 HS2_LB_RESCUE_CUT=0 HS2_QUEUE_CTL_UP=0 HS2_LB_EDGE_SYNC=0 HS2_RELAY_LAZY=0`
  (Iran), `Environment=HS2_QUEUE_CTL=0 HS2_RELAY_LAZY=0` (kharej); one at a
  time: `HS2_MCONN_STRIPE_SHARE_COPIES=0` (share63), `HS2_QUEUE_CTL_UP=0` /
  `HS2_QUEUE_CTL=0` (qctl63), `HS2_LB_EDGE_SYNC=0` (judge58),
  `HS2_RELAY_LAZY=0` (mem70, both sides); the mem70 frozen-session guard
  `HS2_SMUX_STALL_S` is off by default (`=15` turns it on);
  u8lazy's writeReady is not in rel58 (wr72 reverted it: download in
  scenario P −6.4 %, u8 call p99 +25 ms); `HS2_QUEUE_CTL_UP` was NOT a rel58 default (rel58v: echo p99
  +9 ms under 8 uploads); it is one since rel69a together with `_KEEP` (see **before rel69a**);
- **before stuck61** (light users off cut paths): `Environment=HS2_LB_RESCUE_CUT=0`
  (Iran);
- **before bh101** (blackholed paths read as silent): `Environment=HS2_LB_SILENT=0`
  (kharej);
- **before fl108** (a cut path gets no new connections): `Environment=HS2_LB_CUT_NONEW=0`
  (Iran);
- **before rel61** (silent-path rescue of light connections): `Environment=HS2_MCONN_RESCUE=0`
- **before rel63** (striped heavy streams survive a dark path): `Environment=HS2_MCONN_STRIPE_KEEPSTALL=0`
  (both sides);
  since hs133 the receiver's hole rooms open only toward a peer announcing keepstall (kindInfo ext bit10) and
  are capped (`HS2_MCONN_HOLE_ROOM_MB`, default 256 MiB per connection; `HS2_MCONN_HOLE_ROOM_GLOBAL_MB`, default
  512 MiB per process), so a rel63 side next to an older one stays memory-bounded in the dark;
- **before rel69r-rc15p40** (a mixed rc15p38/rc15p40 pair works; upgrade Kharej first, then Iran): with `via: auto` a path compares its carriers all the time and leaves one that loses from about 1 % on, a path does not stay on bad TCP after its carriers came back, a UDP port that turns bad is left in about 15 s, and a download cut in its first second goes on over another link.
- **before rel69r-rc15p38** (a mixed rc15p37/rc15p38 pair works; upgrade Kharej first, then Iran; go back Iran first): loss repair in the UDP and
  GRE carriers, several UDP ports of which each path finds the best, new links off dead paths. Several ports and the repair need both sides **and the
  running carrier processes** (`hs2-tou@U`, `hs2-tougre@U`) on this version: restart them once after the upgrade, Kharej first, Iran right after; paths
  on them pause about 2 s. Before going back: one port in the list (`hs2 lb udp-listen -u U --port N`), an older carrier does not take several;
- **before rel69r-rc15p37** (no wire change, a mixed rc15p36/rc15p37 pair works; upgrade Kharej first, then Iran; go back Iran first): a download
  goes on when its path dies, a healthy path is used again at once after a restart, every Kharej address has its own UDP/GRE carrier. **on**, off
  with `=0`: `HS2_L79_KEEPCOPY`, `HS2_L83_*`, `HS2_L76_OPENSTALL`, `HS2_L82_OPENSHARE`, `HS2_TOU_SWAP`, `HS2_L81_BESIDE`, `HS2_L81_DIRASK`. An
  rc15p36 process hands over at most 32 listening sockets: a server with more is refused (nothing is cut); take unused addresses off first;
- **before rel69r-rc15p36** (no wire change on the links, a mixed rc15p35/rc15p36 pair works; upgrade Kharej first, then Iran; go back Iran
  first): a GRE path whose way from Iran is closed keeps working, paths come back in seconds after a cut. **on**, off with `=0`:
  `HS2_GRE_SPLIT`, `HS2_TOU_REVIVE`, `HS2_TOU_REVIVE_FRESH`, `HS2_P61_PROVE`. The GRE part starts only after `hs2` (the command) is this version and
  `hs2-tougre@NAME` was restarted on **both** servers. Before going back set every `gre` address to `tcp` on Iran and wait one minute;
- **before rel69r-rc15p35** (no wire change on the links; upgrade Kharej first, then Iran; go back Iran first): `via: auto` chooses between TCP,
  UDP and GRE, on IPv6 too. **on**, off with `=0`: `HS2_VIA_AUTO3`, `HS2_VIA_GRE6`, `HS2_VIA_SIDE`, `HS2_VIA_FLAP`. Before going back to
  rc15p33 take IPv6 addresses off `gre` and `auto` (`udp` or `tcp`) and IPv4 ones off `auto`, then `systemctl disable --now hs2-tougre6@NAME`;
- **before rel69r-rc15p33** (no wire change; a mixed rc15p32/rc15p33 pair works; upgrade Kharej first, then Iran; go
  back Iran first): a small message or reply that waits behind the queue of a slow link goes once more on another path. **on**, off with
  `HS2_P55_SLOWPAIR=0` on both servers. The full gain needs both servers on rc15p33.
  New, off until set: `hs2 lb via … gre`. Before going back set every `gre` address to `tcp` on Iran, then `udp-listen --gre=false` on
  Kharej: an older hs2 refuses a config with `via: gre`;
- **before rel69r-rc15p32** (no wire change, a mixed rc15p31/rc15p32 pair works; upgrade Kharej first, then Iran; go back Iran first):
  users leave a cut path sooner. **on**, off with `=0`: `HS2_P31_LIVECAP`, `HS2_P31_ACKDEAD`, `HS2_P31_PAIRWATCH`, `HS2_L627_FIRSTWAIT`,
  `HS2_L627_ACKDST`, `HS2_P32_ACKPROOF`, `HS2_P32_JOINWATCH`, `HS2_R39_HOLDLONE`. The full gain needs both servers on rc15p32;
- **before rel69r-rc15p31** (no wire change on the links, a mixed rc15p30/rc15p31 pair works; upgrade Kharej first, then Iran; go back Iran first):
  `auto` for direction and for carrier decides by measured loss on both sides; both servers need rc15p31 for it. **on**, off with `=0`:
  `HS2_DIR_SCORE`, `HS2_VIA_SCORE`, `HS2_VIA_DIAL2`. Addresses not on `auto` behave as before;
- **before rel69r-rc15p30** (no wire change on TCP, a mixed rc15p29/rc15p30 pair works; upgrade Kharej first, then Iran; go back Iran first):
  a load-balancing address may now be carried in UDP (`hs2 lb via`); unset = TCP, as before. `HS2_TOU_LB=0` turns all of it off. Set every
  address to `via tcp` before going back to an older binary. **on**, off with `=0`: Kharej `HS2_RESCUE_LATE`, Iran `HS2_TOU_MOVE`;
- **before rel69r-rc15p29** (no wire change, a mixed rc15p28/rc15p29 pair works; upgrade Kharej first, then Iran; go back Iran first):
  a load-balancing address may now be `direct` or `auto` (`hs2 lb dir`); unset = reverse, as before. Set every address to reverse before
  going back to an older binary.
- **before rel69r-rc15p28** (no wire change, a mixed rc15p27/rc15p28 pair works; upgrade Kharej first, then Iran; go back Iran first):
  Iran `HS2_L664_TXSTALL`, `HS2_L664_TXMARK` are now **on** (each off with `=0`);
- **before rel69r-rc15p27** (no wire change, a mixed rc15p26/rc15p27 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on**, each off with `=0`: Kharej `HS2_L650_REPLYLIVE`, `HS2_L664_REPLYACK`, `HS2_L669_EXITORPHAN`, `HS2_L676_TXDARK`;
  Iran `HS2_L655_TXSTUCK`, `HS2_L662_HEARDMARK`, `HS2_L663_PICKPRIO`, `HS2_L666_EARLYLANE`, `HS2_L668_SIGN`, `HS2_L677_BADREC`;
- **before rel69r-rc15p26** (no wire change, a mixed rc15p25/rc15p26 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on** `HS2_L641_TOMBLONG` (Kharej: the id of a finished connection is remembered for 170 s instead of 30 s, so a request that
  arrives late after a slow or cut path does not reach the target twice). `=0` turns it off;
- **before rel69r-rc15p25** (no wire change, a mixed rc15p24/rc15p25 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on** `HS2_L627_KEEPREC` with `HS2_L627_ACKPROOF` (Kharej: the answer of a small half-closed request is kept for a sub that arrives
  late after a path cut) and `HS2_L630_PPROFMARK` (a heap profile without a restart: `touch /run/hs2/UNIT.pprof.on`). `=0` on each
  turns it off;
- **before rel69r-rc15p24** (no wire change, a mixed rc15p23/rc15p24 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on** `HS2_L618_RSTFLUSH`, `HS2_L618_DRAINRST`, `HS2_L623_ONEMARK`, `HS2_L623_ABORTRST`, `HS2_L623_EXITFLUSH_MS` (a connection cut
  by its user reaches the target as cut, not as a clean end), `HS2_L619_UPHOLD` (Iran: no upgrade over a link that takes no
  bytes). `=0` on each turns it off. The installer now writes an `ExecStop=` line into `30-zdu.conf`; a unit that already has this
  file does not get it by itself: add the line by hand (see `RELEASE-rel69r15p24.md`) and run `systemctl daemon-reload`, no restart;
- **before rel69r-rc15p23** (no wire change, a mixed rc15p22/rc15p23 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on** `HS2_L612_CALLDARK` (both sides: a call whose links all go dark moves to a new link after about 0.4 s), `HS2_L613_KEEPACK`,
  `HS2_L613_WRPEND` and `HS2_L613_THIRD` (both sides: a light user's message left on dead links reaches a live one). `=0` on each
  turns that one off; all four `=0` restore rc15p22;
- **before rel69r-rc15p22** (no wire change, a mixed rc15p21/rc15p22 pair works; upgrade Kharej first, then Iran; go back Iran first):
  **on** `HS2_L607_LEND`, `HS2_L609_SLOWWIN` and `HS2_L609_UPDKEEP` (both sides: slow downloads no longer stop a link for its light
  users), `HS2_L606_LATESUB` (Kharej), `HS2_L606_HEDGEFIN` (Iran) and `HS2_L608_HCRESCUE` (both sides: small half-closed requests get
  their answer). `=0` on each turns that one off; all six `=0` restore rc15p21;
- **before rel69r-rc15p21** (no wire change, a mixed rc15p20/rc15p21 pair works; upgrade Kharej first, then Iran at once; go back Iran
  first): **on** `HS2_L597_LINKDEAD`, `HS2_L597_SESSERR`, `HS2_L597_HCWAIT` and `HS2_L603_STOPRST` (both sides), `HS2_L597_LONEDARK` (Iran),
  `HS2_L603_CUTFIRST` (hand-off) and a larger `HS2_L603_WATCHCAP`. `=0` on each restores rc15p20. Install the new
  `hs2-src/install/zdu/hs2-zdu-upgrade.sh` too;
- **before rel69r-rc15p20** (no wire change, a mixed rc15p19/rc15p20 pair works; upgrade Kharej first, then Iran soon after): **on**
  `HS2_L595_UPKEEP` (Iran: an upload goes on after a path cut), `HS2_L596_IDLEDARK` and `HS2_L599_JOINWATCH` (both sides: a message or
  reply left on dark subs goes to a live one) and `HS2_L598_SECONDSW` (both sides: a call's second switch does not wait 3 s). `=0` on each
  turns that one off; all four `=0` restore rc15p19;
- **before rel69r-rc15p19** (the previous release is rc15p18; two new kindInfo ext bits, 20 and 21, and a flag in the stats
  record, all skipped by an older peer, so a mixed rc15p18/rc15p19 pair works, but keep the time between the two sides' upgrades
  short): **on** `HS2_L590_JOINWAIT`, `HS2_L590_ONEIP`, `HS2_L591_STALLFAST`, `HS2_L591_NEVERREAD` (Iran: opens and rescues leave a silent
  link, also in a pool with one Iran IP), `HS2_L587_IDLECLOSE` (both sides: the exit asks before it closes an idle link),
  `HS2_L584_CLOSEHOLE` (each side alone) and `HS2_L592_GOSIGNAL`, `HS2_L592_CUTCHECK`, `HS2_L592_SURPLUS` (hand-over). `=0` on each turns
  that one off;
- **before rel69r-rc15p18** (the previous release is rc15p16; rc15p17 was never published; no wire change, a mixed
  rc15p16/rc15p18 pair is safe, but keep the time between the two sides' upgrades short): **on** `HS2_L562_RAWUP` (both sides: a
  connection caught by a cut in its raw -> records upgrade asks again on a live link instead of dying), `HS2_L573_NEWRESCUE` and
  `HS2_L580_CALLSOON` (Iran: a new connection, or a call on one raw sub, whose link has gone silent is rescued early),
  `HS2_L585_RRGAP` (Iran: a refused rescue does not hold a call's switch for 3 s), `HS2_L578_SWITCHALL` (both sides: a call's
  switch leaves no chunk behind) and `HS2_L577_TOMBRECHECK` (exit: a late sub does not repeat a request at the destination).
  `=0` on each turns that one off; all six `=0` restore rc15p16. Do not upgrade while many paths are cut;
- **before rel69r-rc15p16** (no wire change, a mixed rc15p15/rc15p16 pair is safe): **on** `HS2_L568_CUTLOOP` (Iran: with most Iran
  paths cut, a light connection's copy on a cut link is held until a good link off both IPs of its good copy is free, instead of
  being given up and rejoined on a cut link again). `HS2_L568_CUTLOOP=0` restores rc15p15; `joins peak/s` on the `l560:` line and
  the counters of the `lb rescue cut:` line stay.
- **before rel69r-rc15p15** (l560; no wire change, a mixed rel69r-rc15p14 / rel69r-rc15p15 pair is safe): **on**
  `HS2_L560_IDLEKEEP` (Iran: the good second sub of an idle light connection is kept up to 10-12.5 min instead of
  being closed after 10 s and reopened a second later). `HS2_L560_IDLEKEEP=0` restores rel69r-rc15p14; the counters
  in the `l560:` log line run either way.
- **before rel69r-rc15p14** (l559 + the probe's link rule; no frame change, ZDU kharej-first safe, a mixed
  rel69r-rc15p13 / rel69r-rc15p14 pair is safe): **on** `HS2_L559_PROBE` (Iran) and `HS2_L559_RESPONDER` (Kharej,
  announces ext bit 19). A probe connection and every sub of it (first, hedge, joins, rescue, stripes, end notice)
  goes only to a link whose own peer announced bit 19 (a mark in the avoid list, like the ZDU pin; a pick of a link
  without it is refused, `rej=`), so in a ZDU window an old Kharej never sees the 65535 tag (xray would read 32 bad
  bytes). No such link in the generation new connections go to: the round is skipped (`nobit=`). A probe is never in
  the user counters (l532, the mconn open/total gauges on both sides); the panel never sees it (the responder is
  inside hs2, not xray). `=0` on each restores rel69r-rc15p13. Simpler: run the rel69r-rc15p13 binary (Iran first,
  then Kharej);
- **before rel69r-rc15p13** (no wire change, a mixed rel69r-rc15p12 / rel69r-rc15p13 pair is safe): **on**
  `HS2_L546_DUPRATE` (sender side, both ends: a long dup window of a busy writer keeps dup off; rc15p12 lab 8 pairs:
  heavy cuts 2 -> 0, Iran RSS ~+83 MB), `HS2_L557_DIVSKIP` (Iran: a CALLDIV widened avoid list that covers the whole
  pool skips its doomed placement; same link chosen, 500-link pick 2-4x cheaper) and `HS2_L552_SRCSPREAD`=16 (Kharej
  exit: dials to the local panel 127.0.0.1:port go out from 127.0.0.1..127.0.0.16 with IP_BIND_ADDRESS_NO_PORT;
  storm connect() CPU 40 % -> 2 %; the panel sees up to 16 loopback source IPs, so leave it `=0` where the panel
  limits IPs per user). `=0` on each restores rel69r-rc15p12. `HS2_L557_DUPIDX` and `HS2_L555_CAPDEFER` are not part
  of this release. Simpler: run the rel69r-rc15p12a binary (Iran first, then Kharej);
- **before rel69r-rc15p12** (l553/l554/l556, sender side, both ends): **on** `HS2_L543_HEAVYKEEP` (a heavy
  connection keeps its sent bytes in the rescue ring up to `HS2_L543_KEEP_MB`, global budget `HS2_L543_BUDGET_MB`),
  `HS2_L553_KEEPADAPT` (that ring grows up to `HS2_L553_KEEP_MAX_MB`=16 while under half the budget is spent) and
  `HS2_L554_MOVEQ` (a stuck primary's queued chunks are copied to a fresh sub on another link instead of a reset);
  no wire change, a mixed rel69r-rc15p11 / rel69r-rc15p12 pair is safe; `=0` on each restores rel69r-rc15p11. Lab:
  heavy cuts 6 -> 0 (HEAVYKEEP), ring-cap kind 2 -> 0 (KEEPADAPT), r12B kind 5 -> 0 (MOVEQ); latency and CPU equal,
  Iran RSS ~+89 MB (bounded). `HS2_L546_DUPRATE` stays off. Simpler: run the rel69r-rc15p9 binary (sha256
  3ec136be…; Iran first, then Kharej);
- **before rel69r-rc15p11** (l539/l542/l548 and the heavy-rescue keys of l537..l550): **on** `HS2_L539_SKIPFAST`
  (Iran), `HS2_L542_SESSWAKE` (both) and `HS2_SMUX_SENDBATCH=1` (both); Iran: **on** `HS2_L537_IDLEHOLD`,
  `HS2_L549_LIVEOPEN`, `HS2_L537_LASTSUB` with `HS2_L540_LASTOPEN`, `HS2_L550_HSPOOL` (keep the last outside sub of
  a heavy connection alive and never leave a connection with 0 live subs); `HS2_L540_DUPPRIM`, `HS2_L546_DUPRATE`,
  `HS2_L550_IDLELAST`, `HS2_L550_ZEROLIVE` are in the build and stay off. No wire change, a mixed
  rel69r-rc15p10 / rel69r-rc15p11 pair is safe; `=0` on each restores rel69r-rc15p10;
- **before rel69r-rc15p10** (l534/l531/l532/l536): **on** `HS2_L522_SPARECAP` with `HS2_L522_SPARECAP_PCT=25`
  (Kharej; `=0` off restores rel69r-rc15p9): the b331 sparepath spare is not dialed past the slot cap while the pool
  is more than 25 % above the edge's target; `HS2_L523_UPGFAST` stays off; **on** `HS2_L532_TTFB` (Iran, log only,
  no wire change; `=0` off): one `l532 ttfb` line a minute with light-user time-to-first-byte histograms;
  `max_links: 0` (auto) ceiling raised (l531): one link per 32 MB of RAM, at most 500 (rel69r-rc15p9: 48 MB, at
  most 300) — set `max_links` to a number to keep the old ceiling; **on** `HS2_L536_AVOIDSET` (both ends, no wire
  change; `=0` off): a link pick's avoid list with >= 16 entries is indexed in a map once per pick (same pick
  result) — after a connection storm with 500 links the linear scan made picks ~quadratic (Iran: 21 s pick queue,
  light probe p99 941 ms; with the set 175 ms);
- **before rel69r-rc15p9a** (part of rel69r-rc15p10): **on** `HS2_L526_LITEFAST` (Iran) and `HS2_L529_SLOWH8`
  (Kharej), both off in rel69r-rc15p9; `=0` on each restores rel69r-rc15p9;
- **before rel69r-rc15p9** (RST flush at the exit, shorter exit hedge wait, a bound on the safe-retire hold, plus
  new counters / log lines and keys that ship off): **on** by default `HS2_L528_RSTFLUSH` (Kharej; `=0` off: the
  rel69r-rc15p8 end-of-connection sweep), `HS2_LITE_HEDGE8_MS=8` (Kharej; was 20; `Environment=HS2_LITE_HEDGE8_MS=20`
  restores rel69r-rc15p8) and `HS2_L508_RETIRESAFE_MAX_MS=30000` (both sides; `=0` = the unbounded rel69r-rc15p8
  hold). **Off** by default (`=1` on): `HS2_L522_SPARECAP` (Kharej; `HS2_L522_SPARECAP_PCT` 0..100, default 0) stops
  the b331 sparepath spare from dialing past the slot cap while the pool is already above the edge's target;
  `HS2_L523_UPGFAST` (Iran) ends a connection at the first raw-upgrade handshake sub that the exit FINs with nothing
  sent while its link lives ("upgsafe: peer has no conn") instead of retrying the upgrade; `HS2_L526_LITEFAST`
  (Iran), `HS2_L529_SLOWH8` (Kharej; `HS2_L529_SLOWH8_MS` 2) and `HS2_L525_TRACE` (lab only; `HS2_L525_TRACE_PORT`
  2090). Always on, log / status only: the `l527 rstcause` line (why connections end with an RST, incl.
  `tun_finrace`), the l522 nocand census (` · l522 nocand alone .. sameip ..` on the darkcall line), the
  `l523_seen` / `l523_noconn` counters in the `b449j_upgsafe` status block (only once non-zero), the `l517_calldiv`
  totals in the status JSON and the `mem:` line, and `HS2_L523_V6LOG` (both sides, LB only; `=0` off): status block
  `v6share` (configured vs actual share per Iran address and family) and an `l523 v6share` log line at most every
  60 s when the figures change. The smux fork gains `Stream.PeerFin()` (read only). No wire change; mixed
  rel69r-rc15p8 / rel69r-rc15p9 pairs work either way round (see CHANGELOG rel69r-rc15p9). Simpler: run the
  rel69r-rc15p8 binary (sha256 fb8bc3ac…; Iran first, then Kharej);
- **before rel69r-rc15p8** (same-path switch of a call off a dark sub, upgrade-death diagnostics, safe link retire,
  fast hedge onto the lowest-RTT path, adaptive exit hedge wait, call-sub Iran/Kharej IP diversity):
  `Environment=HS2_L512_SAMEPATH=0` (both sides), `Environment=HS2_L513_UPGDIAG=0` (both sides; counters and a
  bounded log only), `Environment=HS2_L508_RETIRESAFE=0` (both sides), `Environment=HS2_L508_HEDGEFAST=0` (Iran),
  `Environment=HS2_L514_H8ADAPT=0` (Kharej) and `Environment=HS2_L517_CALLDIV=0` (Iran); each key can be turned off
  on its own. HEDGEFAST puts a light connection's hedge sub on the lowest-base-RTT path when its first sub sits on a
  clearly slower one; H8ADAPT lets the exit's HEDGE8 wait grow from 20 ms by the RTT gap between the other paths and
  the hedge's path (at most `HS2_L514_H8ADAPT_MAX_MS`, 40). SAMEPATH lets darkcall / b342 / xs261 switch a call to a
  sub on the same path (local IP > remote IP) as its dark primary when that sub's link is demonstrably live (a read
  within `HS2_L512_FRESH_MS`, default 300, and no write unanswered for as long). RETIRESAFE closes a retiring link
  (Kharej LB rebalance, Iran pool) only once its last user sub ended >= `HS2_L508_RETIRESAFE_MS` (3000) ago and its
  socket has nothing unsent / unacknowledged. CALLDIV places every extra light sub of a connection (call pair sub,
  hedges, raw upgrade, rescues) first on a link whose Iran IP and Kharej IP no live sub of the connection rides, so
  a cut of one Iran IP no longer stalls a call for ~1.2 s. `HS2_L512_ALLDARK` and `HS2_L512_LIVEOPEN` ship off.
  Simpler: run the rel69r-rc15p7 binary (sha256 0958f8d1…; Iran first, then Kharej). No wire change; mixed
  rel69r-rc15p7 / rel69r-rc15p8 pairs work either way round (see CHANGELOG rel69r-rc15p8);
- **before rel69r-rc15p7** (call hedge onto another Iran IP, per-Iran-IP LB path weights, a grace before idle
  connections on a cut link are reclaimed, idle-connection move off a silent link):
  `Environment=HS2_L507_HEDGE=0 HS2_L509_CUTIDLE_S=0 HS2_L511_IDLEMOVE=0` (Iran) and `Environment=HS2_L508_V6SHARE=0`
  (the dialing side of the LB config, Kharej). Each key can be turned off on its own. V6SHARE changes the LB path
  weights so each Iran address keeps its configured share across address families (with a v6-only Iran address that
  has one v6 Kharej partner, its share roughly doubles); it acts on the dialing side only. Simpler: run the
  rel69r-rc15p6 binary (Iran first, then Kharej). No wire change; mixed rel69r-rc15p6 / rel69r-rc15p7 pairs work
  either way round (see CHANGELOG rel69r-rc15p7);
- **before rel69r-rc15p6** (first-byte rescue of a new light connection that receives nothing: early hedge sub
  when its links are read-silent in retransmit, rescue sub after 400 ms without a response byte):
  `Environment=HS2_L502_EARLY=0 HS2_L502_REPLAY=0` (Iran) and `HS2_L501_FIRSTBYTE=0` (both sides; `HS2_L501_MS=0`
  or `HS2_L501_WIN_MS=0` also turn it off). Each key can be turned off on its own. Simpler: run the rel69r-rc15p5
  binary (Iran first, then Kharej). No wire change; mixed versions work either way round (see CHANGELOG
  rel69r-rc15p6), but the full gain needs both sides on rel69r-rc15p6 (Kharej keeps the 800 ms replay window), so
  upgrade Kharej first;
- **before rel69r-rc15p5** (acked chunks left out of give-up resends, call-only time window updates, no light/call
  sub on a link with a long-waiting ping, dark open of a new connection as first-or-join, fast cut of a silent
  Iran IP, held hard moves, exit tombstones): `Environment=HS2_L495_ACKSKIP=0`, `HS2_L496_UPDCALL=0`,
  `HS2_L499_WAITMS=0`, `HS2_L499_FIRSTRESCUE=0`, `HS2_L493_SAFEMOVE=0`, `HS2_L498_DARKLIVE=0` and
  `HS2_L500_PINGSIL=0` **all together** (both sides; never `HS2_L499_WAITMS=0` alone, and DARKLIVE / PINGSIL
  always together), plus `HS2_L502_TOMB=0` on Kharej (independent). Simpler: run the rel69r-rc15p4 binary. No
  wire change (see CHANGELOG rel69r-rc15p5). Before rel69r-rc15p5, `=0` did not turn `HS2_L499_WAITMS` /
  `HS2_L496_UPDCALL` off;
- **before rel69r-rc15p4** (sub kept chunks held while a link is silent with unacked bytes, hedge sub on another
  Iran IP, no b274 loop in a call's open backoff): `Environment=HS2_L491_KEEP=0`, `HS2_L491_HEDGE=0` (or
  `HS2_L491=0` for both) and `HS2_L495_B274LOOP=0` (both sides; no wire change, either side alone is fine; see
  CHANGELOG rel69r-rc15p4). The LB screen's ZDU drain view is menu/status only and needs no switch;
- **before rel69r-rc15p3** (darkcall visits every call-like connection, recovering links left out of new light
  picks): `Environment=HS2_L487_CALLDETECT=0` and `HS2_L488_FRESHBACK=0` (both sides; no wire change, either side
  alone is fine; see CHANGELOG rel69r-rc15p3);
- **before rel69r-rc15p1** (sticky primary, live-link picks, fast reopen with tail resend, call open fixes):
  `Environment=HS2_L480=0` and `HS2_L485_CALLOPEN=0` (both sides; no wire change, either side alone is fine);
  `HS2_L480=0` turns off STICK, LIVEPICK, NEWPICK, FASTOPEN, TAILRES and PAIRSK at once (see CHANGELOG
  rel69r-rc15p1);
- **before rel69r-rc15** (light-user hedge, call join resend, on-time ZDU drain end): `Environment=HS2_LITE_HEDGE8=0`
  (both sides; Iran decides, so the Iran side alone stops new hedges), `HS2_RC15F_JOINRES=0` and `HS2_B470_PACEFIX=0`
  (Kharej); `HS2_RC15_HEAVY_KBPS` and `HS2_RC15_HEDGE_NOWAIT` act only on hedged connections (see CHANGELOG
  rel69r-rc15);
- **before rel69r-rc14** (heavy-download stall fixes, smooth ZDU drain end, close pacing): `Environment=HS2_B449J_UPGSAFE=0`,
  `HS2_B449_PSTUCK=0`, `HS2_B449_TGT_WAIT_MS=0`, `HS2_B449_KEEP_FLOOR_KB=0` (both sides), `HS2_B449_DARKOPEN=0`,
  `HS2_B449_SLOWOPEN_MS=0`, `HS2_B449H_OPENSKIP=0`, `HS2_B469_DRAINSMOOTH=0` (Iran), `HS2_B468_DRAINFAST=0` and
  `HS2_ZDU_PACE_RATE=0` (Kharej), `HS2_B457_PICKCAP=0`, `HS2_CLOSE_PACE=0`, `HS2_RESC_FASTPICK=0`, `HS2_ZDU_LBSEED=0`
  (both); freebind and the certificate hook have no key (see CHANGELOG rel69r-rc14);
- **before rel69r** (new opens avoid a silent path, censorship detector, saved peer IPs, L3 duplicate filter per
  process): `Environment=HS2_B399_STALLPICK=0` (both sides; new user connections are again placed on a path that has
  gone silent until the LB cuts it), `Environment=HS2_CENSOR_DETECT=0` (Iran; the detector only logs, so this only
  stops the `censor351:` lines and the `censor` status block). The saved peer IPs go with
  `HS2_B388_PEEREXEMPT=0` (see **before rel69q**); ZDU is off unless you turned it on (see *Zero-downtime upgrade*);
  the `auto6` default-route rule and the per-process duplicate filter have no key (see CHANGELOG rel69r);
- **before rel69q** (reality peer exemption, security hardening): `Environment=HS2_B388_PEEREXEMPT=0` (both sides;
  peer IPs count against the 64-per-/24 pre-hello cap again), `Environment=HS2_RUN_SHARED=1` (world-readable `/run/hs2`
  status files again), `HS2_KEEP_PERMS=1` for `bash install.sh upgrade` (existing file modes left as they are),
  `HS2_ALLOW_UNVERIFIED=1` for `tunnel renew --upgrade-from` without a sha256; `HS2_B375_RRCOVER` and
  `HS2_B375_RINGFLOOR` are off by default, the watchdog rules are switched with `alert.conf`, and the sd381 stop fix
  has no key (see CHANGELOG rel69q);
- **before rel69p / rel69o / rel69n** (pick list, path-stall hold and hysteresis, spare per path, rescue-cut backoff,
  cut-mark skip/clear, call move, fast darkcall switch; exit sub watchers; async sub close, copy counter, dup stick/avoid/scan,
  lock-free join opens): `Environment=HS2_B327_PICKLIST=0 HS2_B331_SPAREPATH=0 HS2_B338_RC_GAP0_MS=0 HS2_B340_SKIPCUT=0
  HS2_B340_CUTCLEAR=0 HS2_B342_DCFAST=0 HS2_B307_ASYNCCLOSE=0 HS2_B302_COPYCNT=0 HS2_B303_DUPSTICK=0 HS2_B308_DUPAVOID=0
  HS2_B309_DUPSCAN=0` (both sides), `Environment=HS2_B337_PATHSTALL=0 HS2_B339_PATHHYST=0 HS2_B336_CALLMOVE=0
  HS2_B312_OPENNOLOCK=0 HS2_B313_RJMEMO=0 HS2_B313_RJFAST=0` (Iran), `Environment=HS2_B322_EXITNOWATCH=0` (kharej);
  the 64-way lock shards, the atomic smux close flag and `auto6` have no key (see CHANGELOG rel69p);
- **before rel69m** (allocation/GC cuts, rescue ring pool, darkcall idle skip, exit stats scan outside the lock): `Environment=HS2_B296_DCSKIP=0`
  (both sides; the darkcall timer visits every conn on every 200 ms tick again, as in rel69l), `Environment=HS2_GC296_RINGPOOL=0`
  (both sides; rescue ring buffers are made and dropped per ring again, as in rel69l). gc295's allocation cuts
  (typed smux shaper heap, pooled smux request ctx, writer batch-list reuse, batch buffer pool, alloc-free TCP_INFO) and
  b296's exit stats copy, cs226 lite-gate order and cached link meter have **no key**: behaviour is identical by design;
  to undo them, roll back the binary (rel69l build, sha256 5674c6bb...);
- **before rel69l** (data-dark raw rescue, TUN ping stall fix, extra stripe slot for new fast uploads, call copy apart): `Environment=HS2_UL268_RESCUE=0` (Iran; the TCP_INFO watch,
  the dark-link rescue and the larger raw ring for fast uploads all go back to rel69k behaviour),
  `Environment=HS2_B278_L3STALL=0` (both sides; the TUN lane and the HS2_L3_DUP second copy pick links as in rel69k),
  `Environment=HS2_UL281_SLOT=0` (Iran; a new fast upload no longer takes an extra stripe slot past the cap),
  `Environment=HS2_CS286_CALLAPART=0` (both sides; a call's copy sub may again be placed on the path of its other sub, as in rel69k);
- **before rel69k** (cross-side call switch, darkcall switch coverage fixes): `Environment=HS2_XS261=0` (both sides;
  XS records are still parsed; the capability bit is no longer announced), `Environment=HS2_B262_COVER=0` (both sides);
  `HS2_B262_REPLACE` is off by default; `HS2_B262_WAIT_MS=0` gives back the unbounded darkwait (default 500 ms);
  `Environment=HS2_B270_TXRES=0` (both sides; stranded call-copy resend), `Environment=HS2_B274_REPAIR=0` (Iran;
  one-sub call repair), `Environment=HS2_JM271_RST=0` (kharej; missed-join RST);
  all together: `Environment=HS2_XS261=0 HS2_B262_COVER=0 HS2_B270_TXRES=0 HS2_B274_REPAIR=0 HS2_JM271_RST=0`;
- **before rel69j** (per-path download gate, stuck raw upload, dc254 send-frozen call switch, call copy hold):
  `Environment=HS2_DL259_PATHQ=0` (kharej), `Environment=HS2_UL257_STUCK=0` (Iran), `Environment=HS2_DC254=0`
  (both sides; the dc254 detector counters still run); b255's L7 cap: `Environment=HS2_HALF_CLOSE_MAX=4096`;
  all together: `Environment=HS2_DL259_PATHQ=0 HS2_UL257_STUCK=0 HS2_DC254=0 HS2_HALF_CLOSE_MAX=4096`;
- **before rel69h** (storm pacing of lite raw->dual upgrades): `Environment=HS2_ST244_UPG_RATE=0` (Iran);
  rel69i's grouped shaper filters and the restart adoption of a stale hs2 class have no switch;
- **before rel69f / rel69g** (young stripe sub's first hole re-sent on an older sub): `Environment=HS2_DL243_RESCUE=0`
  (kharej); the fx247 shaper self-heal, tc timeouts and the cs228 lock fix have no switch;
- **before rel69e** (queue-ctl shaper on the last mq child): `Environment=HS2_QUEUE_CTL_SHAPER=root` (both sides; the
  rel69d root-mode htb). Never run a pre-fx247 (before rel69g) root-mode hs2 on the same device as a mqchild one
  (its root replace re-grafts the mqchild htb as the root);
- **before rel69a** (edge upload queue controller, fast onset, kept caps, BBR refresh):
  `Environment=HS2_QUEUE_CTL_UP=0 HS2_QUEUE_CTL_FAST=0 HS2_QUEUE_CTL_KEEP=0 HS2_LINK_CC_REFRESH=0` (Iran),
  `Environment=HS2_QUEUE_CTL_FAST=0 HS2_QUEUE_CTL_KEEP=0 HS2_LINK_CC_REFRESH=0` (kharej); one at a time works too;
- **before rel68e** (call and lite dark-path fixes cs221..cs229, download rank mode):
  `Environment=HS2_CS221_DARKCALL=0 HS2_CS223_CALLRESEND=0 HS2_CS223_DARKRESEND=0 HS2_CS224_COPYIDLE=0 HS2_CS224_STALESWITCH=0 HS2_CS225_CALLPATH=0 HS2_CS226_LITEPATH=0 HS2_CS229_MINPLACE=0`
  (both sides; `HS2_CS226_LITEPATH=0` alone turns off LITEVISIT and MINPLACE's lite part),
  `Environment=HS2_FX212_DL_PRIM=1` (Iran, back to rel68d's refuse rule); one at a time works too;
- **before rel68d** (fx212 fixes): `Environment=HS2_FX212_DARKCALL=0 HS2_FX212_SUB_RESEND=0 HS2_FX212_AGE_GAP=0` (both sides),
  `Environment=HS2_FX212_DL_PRIM=0` (Iran); one at a time works too. The half-close fixes (hc213) and the abandoned-sub
  kept-chunk release (audit211 H2) have no switch;
- **before rel68c** (small-connection resend): `Environment=HS2_MCONN_SUB_RESEND=0` (both sides);
- **before rel68b** (dark-call switch, call resend, stripe steering, copy-sharing downloads and raw-upgrade uploads):
  `Environment=HS2_MCONN_DARKCALL=0 HS2_MCONN_CALL_RESEND=0 HS2_LB_STRIPE_STEER=0` (both sides),
  `Environment=HS2_MCONN_STRIPE_DL_COPIES=0 HS2_MCONN_STRIPE_UP_RAW_COPIES=0` (Iran); one at a time works too;
- **before rel64** (lost rescue join replaced once): `Environment=HS2_MCONN_RESCUE_RETRY=0` (Iran);
- **before rs146** (rescue join pick + scaled rescue rings): `Environment=HS2_MCONN_RESCUE_JOINPICK=0 HS2_MCONN_RESCUE_SCALE=0`
  (Iran), `Environment=HS2_MCONN_RESCUE_SCALE=0` (kharej);
- **before rel62k** (idle user connections kept on retiring links): `Environment=HS2_RETIRE_KEEP_IDLE=0`
  (both sides);
- **before rel62k3** (download fast-stripe slot as a lease, extra stripe slots for fast downloads): `Environment=HS2_MCONN_STRIPE_DL_FAIR=0`
  (Iran);
- **rel54's fast upload** (on by default since rel54c; it costs light users
  about +3 ms crowd / +7.7 ms echo p99 while one heavy upload runs): on Iran
  `Environment=HS2_MCONN_STRIPE_FAST=0` turns FAST, its reserve, SOLO and
  EARLY_MS off; or, keeping it on, one part at a time: `HS2_MCONN_STRIPE_FAST_RESERVE=0`,
  `HS2_MCONN_STRIPE_FAST_EARLY_MS=0`, `HS2_MCONN_STRIPE_UP_PATHQ=0`,
  `HS2_MCONN_STRIPE_UP_SPLIT=0` (gate74's split gate);
  `HS2_MCONN_STRIPE_FAST_SOLO=0` gives every parallel upload the fast rule
  again (rel54 before rel54b);
- **the whole default table off** (as before `defaults22`, older than r31):
  `Environment=HS2_DEFAULTS=legacy`;
- **the classic menu:** the default again; `default_menu=new` opens the new one (new menu → 9 → 4).

Mixed versions: rel54c and rel69j interoperate in both directions (2-tunnel lab
rehearsal of the reference tunnel's upgrade: new kharej + old Iran and old kharej + new
Iran, reverse `l3mtcp` with a Reality front, traffic at every step, config files
unchanged). rel40 and r31 interoperate in both directions (tested: new
kharej + old Iran and old kharej + new Iran, reverse `l3mtcp` with lb, 130 s
of traffic each, 0 loss), so either server may be upgraded first; upgrade the
other one soon after so both run the same defaults.

## Stream modes (TLS)

These ride TLS and need a domain + certificate (see Requirements). The installer's
recommended transport is **`auto`** (it probes udp first, then falls back to
tcp/TLS); these are the TLS carriers it can land on:

| mode     | links     | hs0 tunnel IPs | use it when                              |
|----------|-----------|----------------|------------------------------------------|
| `mtcp`   | 2–ceiling | no         | fastest TLS mode, beats per-connection caps  |
| `l3mtcp` | 2–ceiling | yes        | you also need 10.77.0.x (ping, non-TCP)      |
| `tls`    | 1         | yes        | you want a single connection on the wire     |

For the **datagram** transports — `auto` / `udp`, and tun over udp/icmp/gre/ipip/ipx
(no domain, no certificate) — see *Datagram tunnels on throttled paths* above.

On a slow path that is **not** throttled per connection, fewer links give
lower latency under full load, because several parallel flows keep a standing
queue in the path. The autopilot handles this automatically — it keeps added
links only when they raise throughput — but you can also cap it by lowering
`max_links` (on the Iran server; in reverse mode the lower of the two servers'
applies, so either one caps it).

## Security

- TLS 1.3 with a real Let's Encrypt certificate; the client looks like Chrome.
- Links are authenticated in both directions with HMAC-BLAKE2s over the shared
  key and the TLS session's exporter secret. The client sends no traffic until
  the server has proven the key, so certificate forgery or interception gets
  nothing. Auth records are padded to normal HTTP sizes.
- The port shows **one consistent identity** to every unauthenticated probe —
  an ordinary HTTPS web server — so no single probe stands out. A completed TLS
  handshake that is not an authenticated hs2 client (a browser, a probe, a short
  or malformed request) is served a plain, self-contained cover website; a
  plain-HTTP request on the TLS port gets the exact *"Client sent an HTTP request
  to an HTTPS server"* reply a real HTTPS server gives (not a silent close); and
  anything that is neither TLS nor HTTP is closed just as a TLS server closes on
  garbage. No response reveals the tunnel.
- The built-in cover page is **different on every install**: a per-install
  random seed (`cover_seed`, written by the installer and never derived from the
  key) varies its brand, text, colours, layout and size, so no two servers share
  a page hash and a bulk scan cannot find every hs2 server by one known hash.
  The seed is stable, so a server shows the same page across restarts. This
  defeats cheap hash/structural enumeration; it is **not** a disguise against a
  determined prober (the TLS stack is still Go's, and a classifier trained on
  several pages could still recognise the family). For the strongest cover, set
  `backend_addr` in the config to a real local web server of your own — probes
  are then served your own site and `cover_seed` is ignored.
- **Best cover: a real nginx behind the tunnel port.** The installer does not
  set this up for you; it is a manual, optional step on the server that
  *listens* for links (Kharej in direct mode, Iran in reverse). Install nginx,
  make it listen on loopback only (so it does not take the public port), give
  it an ordinary site, and point hs2 at it:

  ```nginx
  # /etc/nginx/sites-enabled/cover — plain HTTP on loopback; hs2 terminates TLS
  server {
      listen 127.0.0.1:8081 default_server;
      server_tokens off;
      root /var/www/cover;          # any real static site
      index index.html;
      location / { try_files $uri $uri/ =404; }
  }
  ```

  then set `"backend_addr": "127.0.0.1:8081"` in `/etc/hs2/config.json` and
  restart hs2. Every probe that fails the tunnel auth is then answered by
  that nginx (its headers, error pages, keep-alive and timeouts are the real
  thing). Keep it on loopback: hs2 already holds the public port, and the
  backend must not be reachable from outside directly.
- Without a real backend, `HS2_COVER_NGINX=1` (environment of the hs2
  service) makes the built-in cover answer like a stock nginx — `Server:
  nginx`, nginx's header order, its HTML 404/400/405 pages and keep-alive —
  instead of like Go's net/http. The TLS layer in front is still Go's either
  way (for example its 7-day session-ticket lifetime), so a real nginx
  backend remains the stronger cover.
- **Answers to active probes, nginx-identical (since P31).** With
  `HS2_COVER_NGINX` (on by default) the built-in cover also copies how
  nginx 1.24 treats *malformed* and *stalled* requests, measured side by
  side against a real nginx with certbot's default TLS config:
  - the request line is checked as the bytes arrive; the first byte that
    cannot belong to one (random bytes, a lowercase method, …) gets nginx's
    `400 Bad Request` at once and the connection is closed — before, random
    bytes without a `\n` got no answer at all;
  - a request line over 8 KB → `414 Request-URI Too Large`; a header line
    over 8 KB or a request head over 32 KB → nginx's `400` *"Request Header
    Or Cookie Too Large"* (nginx's `large_client_header_buffers 4 8k`);
  - a connection that completes the handshake and sends nothing is closed
    after **60 s** with a TLS `close_notify` (was 30 s); a partial request
    (e.g. `GET / HTT` and then silence) is closed **silently** after 60 s,
    without a response — nginx's `client_header_timeout`;
  - `/robots.txt` and `/favicon.ico` are served (an ordinary site has them);
  - **HTTP/2 is deliberately not offered** (ALPN stays `http/1.1`): nginx
    with certbot's default config offers only `http/1.1`, and Go's h2
    `SETTINGS` frame would fingerprint differently from nginx's.

  All of this only affects connections that have **not** authenticated as a
  tunnel link — an hs2 link sends its auth record first and never reaches
  the cover — so tunnel traffic and speed are unchanged. Only the side that
  **listens** for links answers probes (the Iran edge in reverse mode,
  Kharej in direct mode), so only that side needs the new build; the other
  side may stay on its current version. With `backend_addr` set, your own
  backend answers instead, as before.

  | Probe (over TLS) | nginx 1.24 | hs2 before P31 | hs2 P31 |
  |---|---|---|---|
  | 300 random bytes, no `\n` | `400`, close | no answer (open) | `400`, close |
  | lowercase method `get / HTTP/1.1` | `400` | `405` | `400` |
  | 9 KB URI | `414` | `404`, keep-alive | `414` |
  | 10 KB header line / 40 KB of headers | `400` too large | `200` | `400` too large |
  | idle after the handshake | `close_notify` at 60 s | `close_notify` at 30 s | `close_notify` at 60 s |
  | partial `GET / HTT`, then stall | silent close at 60 s | `400` at 60 s | silent close at 60 s |
  | ALPN `h2,http/1.1` | `http/1.1` | `http/1.1` | `http/1.1` |
  | `GET /`, `/nonexistent`, `HEAD`, `OPTIONS`, `FOO`, plain HTTP | same as nginx | same | same |

  The remaining differences are intended: the cover's own page body and
  sizes, and `/robots.txt`/`/favicon.ico` returning `200` where a bare
  nginx with no such files returns `404`.

### Production defaults (on by default for reverse `l3mtcp`)

Since build `defaults22`, a plain install needs **no** `Environment=` lines:
on the `l3mtcp` carrier in **reverse** mode, every key the reference tunnel
runs is **on by default**, per side, exactly as that tunnel runs it. Every
other carrier (`mtcp`, `tls`, `udp`, `auto`, `dgtun`, `reality`, `noise`)
and direct mode keep the old defaults (all off). The service log says what is
in force at start: `defaults: production set on (edge side, N keys from
defaults; ...)`.

- **Turn one key off:** set it explicitly, e.g. `Environment=HS2_QUIET_IDLE=0`
  (an explicit value always wins: `0`, `off` or an empty `HS2_X=` mean what
  they always meant — off).
- **Change one value:** set it, e.g. `Environment=HS2_MCONN_STRIPE=4`.
- **Old behaviour, all keys off:** `Environment=HS2_DEFAULTS=legacy` (or `0`);
  then only the keys you set explicitly apply, as before `defaults22`.

| key | default | side |
|-----|---------|------|
| `HS2_SHAPE_FAST`, `HS2_SHAPE_SMALL`, `HS2_SHAPE_BULK` | `1` | both |
| `HS2_L3_LANE`, `HS2_HEAVY_BACKLOG`, `HS2_L3_DUP`, `HS2_FAST_LINK` | `1` | both |
| `HS2_MCONN` | `lite` | both |
| `HS2_MCONN_BATCH`, `HS2_MCONN_DEADLINE_FIX`, `HS2_MCONN_CLOSE_HS` | `1` | both |
| `HS2_MCONN_CALL`, `HS2_MCONN_CALL_AVOID` | `1` | both |
| `HS2_MCONN_STRIPE` | `8` | both |
| `HS2_MCONN_STRIPE_UP`, `HS2_MCONN_STRIPE_SHARE`, `HS2_MCONN_STRIPE_REL` | `1` | both |
| `HS2_MCONN_STRIPE_RESEND` (resend + 3 s rejoin when a striped connection's link dies; `HS2_MCONN_STRIPE_GRACE_MS`, default 3000, 0 = no rejoin) | `1` | both |
| `HS2_MCONN_STRIPE_QWIN_MS` | `8000` | both |
| `HS2_QUIET_IDLE`, `HS2_TLS_RESUME`, `HS2_AUTH_PAD`, `HS2_COVER_NGINX` | `1` | both |
| `HS2_LB_AUTO2`, `HS2_LB_CUT_DRAIN`, `HS2_LB_FAST_RECOVER` | `1` | both |
| `HS2_LB_START_GRACE_S` | `20` | both |
| `HS2_LB_JUDGE_DATA` | `1` | both |
| `HS2_SMUX_AUTOWIN`, `HS2_SMUX_AUTOWIN_REL` | `1` | both |
| `HS2_SMUX_AUTOWIN_SHARE_MB` | `32` | both |
| `HS2_MCONN_RESCUE` (rel61; silent-path rescue of light connections, records-mode included unless `HS2_MCONN_RESCUE_REC=0`; `=0` turns it off) | `1` | both |
| `HS2_MCONN_STRIPE_KEEPSTALL` (rel63; a striped heavy stream keeps unacked chunks and resends them off a dark sub; `=0` turns it off) | `1` | both |
| `HS2_MCONN_RESCUE_SCALE` (rs146; rescue ring budgets grow with the ring connections, capped at `HS2_MCONN_RESCUE_RAMPCT`=4 % of MemTotal; `=0` = fixed 48/64 MB) | `1` | both |
| `HS2_AP_SHRINK_HYST` (sp176; the autopilot shrinks only a link's worth under the grow line, no boundary flap; `=0` turns it off) | `1` | both |
| `HS2_MCONN_DARKCALL` (cs193/cs194, rel68b; a 200 ms timer finds a call's dark sub — no ack progress, repeated RTO and nothing received for `HS2_MCONN_DARKCALL_MS`, in-code `1000`, clamped 300-5000 — and moves the call's primary to a live sub on another socket and path with a ring resend; Iran starts a records rescue when there is none; each side acts on its own sending direction, no wire change; `HS2_MCONN_DARKCALL_TRACE` stays off; `=0` turns it off) | `1` | both |
| `HS2_LB_STRIPE_STEER` (st149/st150, rel68b; stripes keep off paths the steering reports cut — Iran: stripe picks and the upload sender, kharej: the judge steers the download sender; never stalls a stripe that has only cut-path subs; in production by drop-in since 2026-11-14; `=0` turns it off) | `1` | both |
| `HS2_MCONN_SUB_RESEND` (r68fix2..r68fix4, rel68c; a small light connection — at most `HS2_MCONN_SUB_RESEND_SCOPE_KB`, in-code 256, sent — keeps its subs' unacked chunks and resends them on a fresh live sub when one dies instead of a lost-copy reset; keep age max(300 ms, 3 x srtt), per-sub healing gaps, 32 MiB global cap; `=0` turns it off) | `1` | both |
| `HS2_FX212_DARKCALL` (fx212, rel68d; the DARKCALL in-flight cap applies only on a stalled link — bytes in flight, no ack progress for half the dark time — a call with 2+ live subs never has them all capped, and the cap fits the resend ring; `=0` gives back the rel68c cap) | `1` | both |
| `HS2_FX212_SUB_RESEND` (fx212, rel68d; SUB/CALL_RESEND light-path cost: a given-up sub of a small connection resends only when it holds undelivered bytes, one shared 1 s keep sweeper instead of per-connection polls, keptMax noted per tick, the resend skips chunks the target sub already holds; `=0` gives back rel68c) | `1` | both |
| `HS2_FX212_AGE_GAP` (fx212 / audit211 M2, rel68d; a sub-resend age trim on the write path, without TCP proof, opens the sub's gap so a death in that window takes the fast reset instead of a resend with a hole and a 30 s stall; `=0` turns it off) | `1` | both |
| `HS2_CS221_DARKCALL` (cs221, rel68e; a darkcall switch resends only what the target sub lacks; a call pair never puts both copies of a chunk on one path while another path has room; the darkcall rx rescue waits while a live sub reads; `=0` gives back rel68d) | `1` | both |
| `HS2_CS223_CALLRESEND` (cs223, rel68e; a given-up call sub's chunks are resent at give-up on a live sub instead of at the sub's death, and every resend skips chunks the target already delivered; `=0` gives back cs221) | `1` | both |
| `HS2_CS223_DARKRESEND` (cs223, rel68e; a call sub that goes dark while not the primary resends at once the chunks the other subs lack (needs CALLRESEND); `=0` turns it off) | `1` | both |
| `HS2_CS224_COPYIDLE` (cs224, rel68e; a copy-only sub that moves bytes is not idle for the drain reclaim; `=0` gives back the old rule) | `1` | both |
| `HS2_CS224_STALESWITCH` (cs224, rel68e; no ring resend off a sub an earlier darkcall switch already left; `=0` gives back the old rule) | `1` | both |
| `HS2_DC254` (dc254, rel69j; darkcall also switches a call primary whose sends sit frozen in RTO backoff (no ack progress for darkcallAfter, backoff >= 2 or >= 2 retransmits) while its link still receives (call visits only; a cs226 lite visit keeps rel69i's DARK-only switch/rescue), and a copying call keeps both copies while it was call-like within callFreeTTL under mCallMaxRate; the silent-rx / tx-stall / late-tick detector (`dc254` part of the darkcall log line, its own 10 lines/min budget) runs with the key on or off; `HS2_DEFAULTS=legacy` turns it off unless `=1`; `=0` gives back rel69i) | `1` | both |
| `HS2_XS261` (xs261, rel69k; cross-side call switch: a side that moves a call off a dark/txDark sub, or whose call receive is silent >= 800 ms while another sub's link receives, sends an XS record (kind 0x15 + seq) on the sub the peer should make its primary; the receiver switches through darkcall (resend of what the peer may lack), at most one act per 500 ms, stale seq ignored, never echoed; sent only to a peer announcing ext bit 14 (older peers, incl. r54c, never see the record); also b258's cs224 fix (a sub a darkcall switch chooses loses its "left" mark); `=0` gives back rel69j) | `1` | both |
| `HS2_B262_COVER` (b262, rel69k; a darkcall switch trusts "the target holds it" only for bytes the target provably wrote or still queues, a ring that misses provably unconsumed bytes is short (not covered), a chunk's only copy never goes to a dark sub, and a call pair (3+ subs) never leaves a chunk on dark subs only (the writer waits, "darkwait"); `=0` gives back b261) | `1` | both |
| `HS2_B262_WAIT_MS` (b262, rel69k; upper bound in ms of one darkwait episode; at the bound the chunk goes out as b261 sent it (counted "give"); `0` = no bound; default 500 since b266: unbounded, Kharej held sends up to 5 s in lab1) | `500` | both |
| `HS2_B278_L3STALL` (b278, rel69l; the TUN lane moves an interactive flow off a link whose TCP has data in flight and no ack progress — RTO backoff, or bytes_acked still for max(400 ms, 3 srtt) — and the dup's second copy skips such a link; lab3 data-dark ping gaps; `=0` gives back the old pick) | `1` | both |
| `HS2_B270_TXRES` (b270; a 2-sub call's copies that went only on a non-primary sub whose link is half dead — dc254 txDark (our sends frozen in RTO), or the link received nothing for darkcallAfter while the conn's receive advances over the other sub (the peer->us direction dead) — are resent on the live sub at the edge and every 300 ms while it lasts, repeats only past what was covered; data-dark lab3 ab270: 7-10 s call stalls on rel69j/b266 gone; `=0` gives back rel69k-pre) | `1` | both |
| `HS2_B274_REPAIR` (b274, rel69k; a call conn left with one live sub (its second died) re-opens the second at the next manager tick when it was call-like within 5 s, instead of waiting for the lite sampler's two steady call-like windows (lab1 R1: ~48 s on one sub; a data cut on that sole sub had no darkcall candidate, 12.3 s stall); call budget and the 2 s reopen backoff still apply; `=0` gives back the sampler only) | `1` | Iran (edge) |
| `HS2_B270_RECENT_MS` (b274, rel69k; a b270 resend takes only the half-dead sub's chunks sent within this many ms (plus its queue): lab1 one-direction cuts, the rx edge misfired on subs whose own direction worked and pushed 450-1260 old chunks in front of the live sub's call data; `0`/unset = default 600000 (in effect unbounded = b270); lab1 TH1 with 3000 resent 0 chunks in 15 edges, so turn it down only after a lab3 data-dark check) | `600000` | both |
| `HS2_JM271_RST` (b271, rel69k; the exit answers a join for a conn it does not know (missed join, e.g. after an exit restart) with an RST record (base record 0x05, understood by every mconn peer since part A, incl. rel69i/rel69j/r54c) so Iran ends the conn at once instead of re-joining it forever; 500/s, burst 2000, over the bucket the sub is closed bare as before; lab3 rs271: 1000 long-lived conns after an exit restart 70-700 hung -> 0, all ended by RST within p50 2 s; `HS2_DEFAULTS=legacy` turns it off unless `=1`; `=0` gives back rel69j) | `1` | kharej (exit) |
| `HS2_B262_REPLACE` (b262, rel69k; Iran closes (CLOSE-REQ) a call sub a darkcall switch left that has had no TCP ack progress for >= 2 s with >= 16 KB in its socket while the primary is live; its link goes on the dead-key avoid list and the call opens a fresh sub; one per conn per 10 s, 20/s per process; lab1 ABAB not proven, so off; `=1` turns it on) | `0` | Iran (edge) |
| `HS2_CS225_CALLPATH` (cs225, rel68e; a call's copy/pair sub goes to another healthy path than its other subs first; replaced by `HS2_CS229_MINPLACE` while that is on; `=0` gives back cs224) | `1` | both |
| `HS2_CS226_LITEPATH` (cs226, rel68e; master switch of the lite dark-path rules (LITEVISIT, MINPLACE's lite part, LITEPLACE); `=0` gives back cs225) | `1` | both |
| `HS2_CS228_LITEVISIT` (cs228, rel68e; darkcall visits a non-call lite connection only while a live sub has bytes the peer has not consumed and its link is silent while pending or lowered/cut with writes > reads, and moves it off; `=0` turns it off) | `1` | both |
| `HS2_CS228_LITEPLACE` (cs228; a lite second sub only on another path whose RTT/loss matches the primary's; off in rel68e (MINPLACE replaces it); `=1` turns it on when MINPLACE is `0`) | `0` | both |
| `HS2_CS229_MINPLACE` (cs229, rel68e; a lite second sub and a call's extra sub keep the original pick and are re-picked on another healthy path only when that pick shares a path with the connection's live subs; replaces LITEPLACE and CALLPATH while on; `=0` turns it off) | `1` | both |
| `HS2_LINK_PROBATION`, `HS2_PARTIAL_REFILL` | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_SHARE_COPIES` (an upload's stripe may share links that carry lite's copies; uploads only, the game's lane links last — `HS2_MCONN_STRIPE_SHARE_COPIES_LANEQ=0` turns that order off) | `1` | Iran (edge) |
| `HS2_PICK_LANE` | `on` | Iran (edge) |
| `HS2_LM_FASTPICK` (fp185; new user connections and mconn subs are placed under the pool's read lock with a CAS-checked placement, so a connection storm no longer queues on the pool's write lock; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_MCONN_RESCUE_JOINPICK` (rs146; a rescue join only on a fresh link of another Iran IP; `=0` = the old pick) | `1` | Iran (edge) |
| `HS2_MCONN_RESCUE_RETRY` (rel64; a rescue join lost before its answer is replaced once on another path; `=0` = no retry) | `1` | Iran (edge) |
| `HS2_STRIPE_AW_SOLO` | `1` | Iran (edge) |
| `HS2_STRIPE_AW_HEAVY` | `2` | Iran (edge) |
| `HS2_LB_RESCUE`, `HS2_LB_RESCUE_CALLFREE` | `1` | Iran (edge) |
| `HS2_LB_CALL_LATE` | `1` | Iran (edge) |
| `HS2_LB_RESCUE_CUT` (stuck61) | `1` | Iran (edge) |
| `HS2_LB_EDGE_SYNC` (judge58; the edge keeps a cut the dialing side's fresh report still holds — no ping-pong) | `1` | Iran (edge) |
| `HS2_LB_SLOW_SKIP_COPY` (lb89; the force close of trickling streams on retiring / cut-drained links skips mconn copy subs, whose rate is never measured) | `1` | Iran (edge) |
| `HS2_LB_CUT_NONEW` (fl108; a path the dialing side reports cut gets no new connections: 0 in the steering draw, its links sorted after every other link; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_RETIRE_KEEP_IDLE` (rel62k; a pool shrink keeps live idle user connections on retiring links, reclaimed after 60 m idle; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_DL_FAST` (dr116/rel62; a single download stripes from its first 200 ms samples — 80 Mbit/s twice in a row — and widens by doubling, solo; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_DL_FAIR` (rel62k3/cs141; the download fast-stripe slot is a 3 s lease for a download's first growth, fast downloads may take 4 stripe slots past the cap; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_STRIPE_HEAVY_FLOOR_MB` (dl79; a download's sub windows never under 4 MiB once it proves heavy; `=0` turns the floor off) | `4` | Iran (edge) |
| `HS2_STRIPE_HEAVY_FLOOR_GATE` (dl79; the floor drops while the stream's own loop shows this many queued probes in a row; `0` = floor without the gate) | `2` | Iran (edge) |
| `HS2_REFILL_WAIT_MS` | `300` | Iran (edge) |
| `HS2_REFILL_WAIT_BYTES` | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_FAST` (rel54, default again since rel54c; reserve `HS2_MCONN_STRIPE_FAST_RESERVE`, default 3; `0` turns it off) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_FAST_SOLO` (rel54b; acts only while `HS2_MCONN_STRIPE_FAST` is on) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_FAST_EARLY_MS` (rel54; acts only while `HS2_MCONN_STRIPE_FAST` is on) | `200` | Iran (edge) |
| `HS2_MCONN_STRIPE_UP_PATHQ` (rel54) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_UP_SPLIT` (gate74) | `1` | Iran (edge) |
| `HS2_MCONN_STRIPE_DL_COPIES` (dl186/dl188, rel68b; a download's stripe picks may share links that carry lite's copies, as uploads do under SHARE_COPIES, at most `HS2_MCONN_STRIPE_DL_COPIES_MAX` (in-code `4`, `0` = no bound) such subs; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_FX212_DL_PRIM` (fx212 rel68d, rank mode dlp217 rel68e; `2`: a download grades the links carrying lite copy-only subs — no open primary first, then idle primaries, then at most `HS2_FX212_DL_PRIM_HOTK` (in-code `1`) sub on a link whose primaries moved bytes in the last `HS2_FX212_DL_PRIM_QUIET_MS` (in-code `1000`); `1` gives back rel68d (refuse any link with a primary), `0` rel68c) | `2` | Iran (edge) |
| `HS2_MCONN_STRIPE_UP_RAW_COPIES` (ul197, rel68b; an upload's raw upgrade takes the share-copies hint too, so its first stripe sub may share a link with lite's copies; `HS2_MCONN_STRIPE_UPGATE_HYST` stays off; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_START_DIAL` | `1` | kharej (exit) |
| `HS2_LB_FILL_PCT` | `25` | kharej (exit) |
| `HS2_LB_SPARE_PER_ROUND` | `3` | kharej (exit) |
| `HS2_LB_SPARE_EDGE` (sp176; a spare is asked only where the edge would serve it, with a per-path backoff when it did not stay; `=0` turns it off) | `1` | kharej (exit) |
| `HS2_LB_REC_CONFIRM` | `1` | kharej (exit) |
| `HS2_LB_FLAP_PEN` | `1` | kharej (exit) |
| `HS2_LB_SILENT` (bh101; a blackholed path — data waiting, nothing acked — reads as 100 % loss, is cut in ~7-12 s and probed back 2-8 s after it clears) | `1` | kharej (exit) |
| `HS2_QUEUE_CTL` (qctl63; the path-queue controller for what kharej sends) | `1` | kharej (exit) |
| `HS2_QUEUE_CTL_UP` (qctl63; the path-queue controller for what Iran sends; a default since rel69a with _KEEP; `=0` turns it off) | `1` | Iran (edge) |
| `HS2_QUEUE_CTL_FAST` (lat58; a controller caps a big queue after `qFastTicks` instead of `qStartTicks`; rel69a; `=0` gives back the slow onset) | `1` | both |
| `HS2_QUEUE_CTL_KEEP` (hl204..hl232, rel69a; an idle cap is kept at the path's measured rate, a new burst is capped at its onset, the cap probes past the measured rate, Iran's upload stripe gate takes the edge cap's target; `=0` gives back rel68e's controller; sub-switches `HS2_QUEUE_CTL_SEEN=0`, `HS2_QUEUE_CTL_STRIPE=0`, `HS2_QUEUE_CTL_STRIPE_SPIKE=0`) | `1` | both |
| `HS2_QUEUE_CTL_SHAPER` (pk239, rel69e; where the queue-ctl shaper (htb + cake) lives: `mqchild` = on the last child of a multi-queue NIC's mq root, links steered there only under a cap (clsact skbedit queue_mapping), the mq root kept; a 1-queue NIC, a non-mq root or a kernel < 5.18 falls back to root mode by itself; `root` gives back rel69d (htb as the root qdisc); `ifb` is lab-only, it breaks TSQ) | `mqchild` | both |
| `HS2_DL243_RESCUE` (dl243/dl244, rel69f; a young stripe sub whose own TCP link has acked nothing for max(300 ms, 2 x srtt) gets its first hole (<= 256 KiB) re-sent on an older sub, 1 per sub, 2 per conn per 10 s; `=0` turns it off) | `1` | kharej (exit) |
| `HS2_DL259_PATHQ` (dl259, rel69j; the download stripe's 3 ms queue gate is judged per path: a path whose other busy links queue over the target is cut for that download (no chunk, no width slot) until under half the target after 2 s, and the width is judged on the uncut stripe paths only, so a download whose primary loads its own path can still widen onto unloaded paths; `=0` gives back rel69i) | `1` | kharej (exit) |
| `HS2_ST244_UPG_RATE` (st244..st246, rel69h; the edge paces lite raw->dual upgrades through one token bucket so a connection storm's second-sub upgrades spread over a few seconds; `auto` = max(500, 100 x GOMAXPROCS) a second, burst rate/10; call upgrades and interactive flows (`HS2_ST246_INTERACTIVE_BPS`, in-code 1000 B/s, `0` = off) are not paced; a number sets the rate, `=0` turns it off) | `auto` | Iran (edge) |
| `HS2_LINK_CC_REFRESH` (us200/cc203, rel69a; a light link whose BBR left STARTUP with a collapsed estimate is re-inited by a reno->bbr toggle; `=0` turns it off) | `1` | both |

The table is `hs2-src/envdef/envdef.go` row for row (132 keys). Not in it on
purpose: `HS2_MCONN_STRIPE_JUMP_MS` (no proven gain). `HS2_QUEUE_CTL_UP` was
opt-in until rel69a (rel58v measured echo p99 +10 ms without _KEEP); rel69a
turns it on together with `_FAST` and `_KEEP` (CHANGELOG rel69a). Opt-in keys, off unless set
(see CHANGELOG): `HS2_LB_UPLOSS` (Iran; judge of upload-only loss; leave it off:
with a path that loses both ways some downloads stall), `HS2_LB_ZDUGEN` (Kharej, with `HS2_ZDU`). Off unless set
since rel68: `HS2_MCONN_RESCUE_RST` (rr166) (`HS2_SMUX_SENDBATCH`, lk179, is on in code since rc15p11),
`HS2_MCONN_STRIPE_DL_SHARE` / `_HEADROOM` (dl18x); since rel68b:
`HS2_MCONN_STRIPE_UPGATE_HYST` (ul197), `HS2_MCONN_DARKCALL_TRACE` (cs194). The lab
key `HS2_MCONN_RESCUE_AGAIN` is not in this build.

**In-code defaults (every carrier and mode, not in the table).** These keys
are read straight from the environment, so `HS2_DEFAULTS=legacy` does not
touch them; each acts only while the feature it refines is on (on reverse
`l3mtcp`, through the table above). `=0` (or the value shown) restores the
older behaviour.

| key | default | side | what |
|-----|---------|------|------|
| `HS2_MCONN_RESCUE_REC` | on (`=0` off) | both | records-mode rescue rides `HS2_MCONN_RESCUE` |
| `HS2_MCONN_RESCUE_IDEM` (rs169, rel67b) | on (`=0` off) | both | idempotent rescue under `HS2_MCONN_RESCUE_RETRY`: a RESCUE repeated by the edge's retry is answered again (the answer kept 60 s) instead of refused with a reset; a late answer on a replaced join counts; no raw retry when no records ring covers the bytes; a peer that read past this side's raw count needs nothing resent. No wire change |
| `HS2_P55_SLOWPAIR` (rc15p33) | on (`=0` off) | both; no wire change | bytes that a light connection left for 0.4 to 1 s behind a slow, not silent, link go once more on its live sub on another path; Iran opens a second sub for a lone one whose link's ping takes 1 s or more. The whole process sends at most 512 KB/s of such copies, or 64 B/s per open connection when that is more. Counter `p55 slowpair` |
| `HS2_LB_UPLOSS` (reworked in rc15p33) | **off** (`=1` on) | Iran | a path that loses packets only from Iran to Kharej loses its share of new connections. Leave it off: in the lab, with 20 % loss both ways on one path, 17 downloads broke in 9 of 23 runs with it on and none in 20 runs with it off or on rc15p32; the cause is open |
| `HS2_LB_ZDUGEN` (rc15p33) | **off** (`=1` on) | Kharej, with `HS2_ZDU` | the balancer leaves the links of a draining Iran process out of its per-path counts. Its gain is not proven |
| `HS2_P31_LIVECAP`, `HS2_P31_ACKDEAD`, `HS2_P31_PAIRWATCH` (rc15p32) | on (`=0` off) | see text | a connection whose links all died gets a rescue link even when it already has more than 3 (Iran); a link that is written to but no longer acked is left without waiting for the TCP retransmit timeout; a message stuck on two dead links reaches the third, live one |
| `HS2_L627_FIRSTWAIT`, `HS2_L627_ACKDST` (rc15p32) | on (`=0` off) | Iran | a new connection whose first link is silent is opened again on another link, chosen among links with fresh TCP acks |
| `HS2_P32_ACKPROOF`, `HS2_P32_JOINWATCH` (rc15p32) | on (`=0` off) | both | kept bytes are dropped only when TCP acked them, not because the link was read; a link that joins next to one with bytes in flight is watched too |
| `HS2_R39_HOLDLONE` (rc15p32) | on (`=0` off) | Iran | draining a worn link does not close the only live link of a connection |
| `HS2_P33_SEEN` (rc15p32) | on (`=0` off) | both | log and status counters of slow opens; no change of behaviour |
| `HS2_P32_TXDEAD`, `HS2_LB_MINPATH`, `HS2_DIR_UDP` (rc15p32) | **off** (`=1` on) | both | experiments that did not pass the lab with 6000 connections; leave them off |
| `HS2_DIR_SCORE` (rc15p31) | on (`=0` off) | both | direction `auto`: a cut path tries the other direction with 2 links and changes only if its measured loss is clearly lower; `=0`: turns at every cut, at most every 5 min |
| `HS2_VIA_SCORE` (rc15p31) | on (`=0` off) | both | carrier `auto`: TCP and UDP are compared by the loss of both sides, weighed by the bytes the users move each way; `=0`: by the worse side only |
| `HS2_VIA_AUTO3` (p33gre2) | on (`=0` off) | both | `"via": "auto"`, with GRE allowed on Kharej: a UDP and a GRE carrier are kept ready and the healthier one is used while TCP is bad or does not get through; off, or towards an older hs2: TCP and UDP only, as before. Needs `HS2_VIA_SCORE` |
| `HS2_VIA_GRE6` (p34) | on (`=0` off) | both | the same on IPv6 addresses, when both sides have it; off: auto knows GRE on IPv4 only |
| `HS2_VIA_SIDE` (p35) | on (`=0` off) | Kharej | auto between UDP and GRE: also changes when the carrier in use loses 5 % or more one way only and the other one is at least twice better and no worse either way; `=0`: only the loss weighed by bytes counts |
| `HS2_P61_PROVE` (p61) | on (`=0` off) | both | a path that went silent, lost all its links or comes back from a cool-down gets new connections only after a small echo test (64 KB, no user data) passed over its newest link; the first pass brings it back at once on both sides. An older peer refuses the test and nothing changes |
| `HS2_GRE_SPLIT` (p69) | on (`=0` off) | both | GRE whose two directions take different ways: Kharej to Iran on the path's own address, Iran to Kharej by the first that is open of: packets of TCP's form on the same address, GRE from another Iran address (IPv4, then IPv6), a TCP relay over two other paths. Needs both sides; `hs2 lb status` shows `down ... up via ...` |
| `HS2_GRE_SPLIT_BACK` (p69) | `60` s | Iran, GRE service | the path's own address is used again after being open this long without a break |
| `HS2_TOU_REVIVE` (p69b) | on (`=0` off) | each side alone | a UDP or GRE carrier that comes back wakes the TCP links inside it at once: while no answer comes the first segment missing of each is kept (one each) and sent again with the first answer, instead of waiting for TCP's own timer (up to 25 s, or never: 20 s is TCP's limit). Counter `revived` |
| `HS2_TOU_REVIVE_FRESH` (p74) | on (`=0` off) | each side alone | what `HS2_TOU_REVIVE` sends again carries the connection's newest ack and clock, and no timestamp echo. With the old ack the peer's kernel echoed a time from before the cut; the sender's kernel then took the loss for a false alarm and waited with a 21 s timer, and the link (with the only copy of a download) was closed by its 20 s / 24 s limits |
| `HS2_GRE_RAW_MBIT` (p69) | `100` | Iran, GRE service | cap of one path's TCP-form packets |
| `HS2_TOU_FEC` (p84) | auto (`=0` off) | both must have it | a UDP or GRE carrier repairs single lost packets of a lossy route: light packets go again after 4 ms (above 5% also after 12 ms), the rest gets Reed-Solomon parity (7% loss: 20+5). On by itself from 1.5% loss, off under 0.8%; on a path with little traffic (the load balancer has left it, or nobody uses it yet) after 4 lost packets, 3 to 6 s after the carrier opens, for which pings are faster in its first 8 s; the loss of the last session is remembered for 10 minutes. While a queue stands on the route it comes later and goes sooner; at most 30% more bytes plus 1.5 Mbit/s. Each direction alone. Off, or towards an older hs2, nothing changes. Status: `repair`, `tx_raw_loss_pct`, `rx_raw_loss_pct`; the other loss figures, which the load balancer uses, are after repair |
| `HS2_TOU_FEC_BURST` (p84) | on (`=0` off) | the sending side | loss in bursts (5 to 20 s of some percent every minute or few, the round trip unchanged): repair comes within about a second instead of 3 to 5, and a path that had two bursts within 15 minutes stays ready until 15 minutes after the last: light packets go twice and 20 packets get one parity packet, at most 8% more bytes plus 64 kbit/s; the next burst then raises it at once. Not while a queue stands on the route. Scattered loss up to 0.5% turns nothing on. Status: `repair.ready`, `repair.bursts` |
| `HS2_L100_PORTS` (p100) | on (`=0` off) | both | with several UDP ports (`udp-listen --port N,N,...`): Kharej's carrier opens them all on its address, and answers on none of them what no key opens; Iran's tests them with about 30 packets a second of 200 to 1200 bytes for 3 s, at most three at a time beside the one in use: at the start, when the traffic loses 3 % or more, when answers stop, and every ten minutes. It takes another port when the one in use lost 5 % or more in the test and the other at most a third of that; the former one is not taken again for 10 min (then 20, up to 2 h). Same session, same interface: connections inside go on. Only carrier processes that know it get the ports; off: the first port only |
| `HS2_L100_WARMLOSS` (p100) | on (`=0` off) | both | links kept on plain TCP beside a path's carrier never count for the path's loss, also while Iran does not know the carrier's state, nor does a path test run on one; what such a link resent before is no reading once it counts again |
| `HS2_L100_WARMREST` (p100) | on (`=0` off) | Kharej | such a link that ended within 2 min of its dial is dialed again only after 1 min, then 2, 4 ... 10 min, until one lasts. The TCP relays of `HS2_GRE_SPLIT` keep off a path that ended one that soon for the same times, while any other path is free |
| `HS2_L93_REVIVE_ECHO` (p93) | on (`=0` off) | each side alone | for up to 30 s after a UDP or GRE carrier is back, an inner answer that echoes a clock from before the outage is delivered with the clock of one round trip ago. The old echo (newer acks overtook the segment `HS2_TOU_REVIVE` sends again, or the peer had it already and only its ack was lost) makes the kernel take the loss for a false alarm with a round trip as long as the outage: timer 9 to 21 s, and the link stands still 4 to 15 s |
| `HS2_VIA_REPAIR` (p86) | on (`=0` off) | Kharej | `via: auto`: a carrier whose loss repair is on takes the path from 3% TCP loss (both directions weighed), not `loss_pct` (5%): the load balancer leaves a plain TCP path at 3% already |
| `HS2_VIA_SHELTER` (p110) | on (`=0` off) | Kharej | `via: auto`: a path that went to TCP only because its carriers died leaves it without the hold time (300 s) while TCP is bad (5 % or more, or two probes failed, and not well in the last 15 s): the first carrier open for 7 s without a break, longer for one that flaps, and seen to work takes it back. Healthy TCP keeps it. Also with `HS2_VIA_FINE=0`, and for a path with one carrier. Not kept over a restart of hs2 |
| `HS2_VIA_FULL` (p113) | **off** (`=1` on, not proven: in whole-tunnel runs it did not hold the path) | Kharej (Iran tells its carriers' raw loss; an older Iran: as before) | `via: auto` with both carriers: TCP that fills its line loses 10 to 40 % in the queue and serves its users better than a carrier over the same line, so that loss is no reason to leave it. Taken for that only while the unused carriers' round trip is 15 ms or more over its least of 30 min, TCP loses nothing without the queue, and those carriers lose at least half of what TCP does before repair. Everything else, and a dead TCP, as before |
| `HS2_VIA_YOUNG` (p113) | on (`=0` off) | Kharej | `via: auto` with both carriers: for the first 150 s an unused carrier is open, a probe (about 100 packets each way) goes through it every 5 to 9 s, so the fine rule can judge it after a minute and not after two |
| `HS2_GRE_WAYLOSS` (p113) | on (`=0` off) | Iran's GRE carrier process | split GRE: the way of Iran's packets is left when it loses clearly more than another open one, by its pings or by the peer's count before repair; a way left so rests 1 min, doubled up to 30 |
| `HS2_GRE_RAWREST` (p113) | on (`=0` off) | Iran (Kharej tells which paths' TCP is bad) | hs2 takes `rawtcp` out of a GRE carrier's list of ways while it loses clearly more than another open way, or while the path's plain TCP is bad and another GRE way has been clean for a minute (the TCP relays do not count); for 2 min, doubled up to 32, or until no other way carries Iran's packets well. Works with a carrier process of an older build, which takes the new list without a restart |
| `HS2_VIA_FINE` (p106) | on (`=0` off) | Kharej | `via: auto` with both carriers: a path leaves what it uses (TCP, UDP or GRE) from 0.9% steady loss one way on, after repair, when another one is at least 0.6 points and 40 % better there beyond chance and no worse the other way; 3 points take about half a minute, 1.5 points under a minute, 1 point up to 5 minutes. 1 ms more round trip (from 3 ms on) counts as 0.05 points. A single burst is no reason, bursts again and again are, after some 15 minutes. What a carrier lost in use is remembered for 6 hours (24 after a wrong move, doubled each time, 4 days at most) unless it goes on losing unused, so one that is clean only while idle is tried once and left within about a minute. Healthy TCP takes the path back only when it loses at most 0.3 points more than the carrier. Plain links that all fall silent for 3 s ask for a probe at once, and one failed probe (4.5 s) then says TCP is closed: about 8 s, before up to 25 s, or never while new connections got their first packets through. Not kept over a restart of hs2 |
| `HS2_L108_PORTJUDGE` (p108) | on (`=0` off) | Iran | with several UDP ports: the port in use is judged by the loss of its own traffic (pings included) over 10 s, each way, before repair. A rest after a test that found nothing better holds only against about as much loss as that test saw: clearly more starts a test 10 s after it at the latest, so a port that turns bad is left within 30 s with no traffic too. Own loss alone needs a second test, whose packets come in bursts as the traffic does (a limited port lets even ones through), and every result must be more than chance, and when the traffic loses as much on three ports in turn it is the route: own loss then does not count for 10 min (doubles). `=0`: by the test packets alone, with rests of up to 5 min. `hs2 lb status` shows for the port in use what it loses now |
| `HS2_VIA_BURST` (p89b) | on (`=0` off) | Kharej | `via: auto`: a path whose plain TCP loses in bursts (5 to 20 s of some percent, which `window_s` averages away) goes to a carrier that repairs after its second burst within 15 minutes. Bursts are counted from TCP's own retransmits, and from `repair.bursts` / `repair.ready` of a carrier in use; loss while the carrier's round trip is 25 ms over its least (a standing queue) is none. Only to a carrier that both sides can repair on and that lost at most 1 point more than TCP over the last 5 windows, each way; at most one such move in 15 minutes. Back to TCP after 15 minutes without a burst and `back_s` of healthy TCP, or when the carrier loses 2 points more than TCP (each next try then waits twice as long, up to 2 h). Towards an hs2 without repair nothing changes |
| `HS2_TOU_NAP` (p89c) | exact (`=go` as before, `=0` none) | both, each side its own loops | above 4000 packets a second a UDP or GRE carrier rests 200 µs between batches so that packets gather. The rest is now about 270 µs by the kernel's own timer; Go's sleep made 1.1 ms of it, which every packet of the path waited for. `=0` never rests: more CPU on a busy path |
| `HS2_L98_SILENTPICK` (p98) | off (`=1` on) | Iran (edge; no wire change) | last look at the link of a new connection's first sub. The steps before it each test one sign and undo each other: `HS2_L499_WAITMS` left a link that hears but has an old ping for one silent for 1 to 4 s, `HS2_L526_LITEFAST` went back to the "best" path by an RTT from before it stalled, `HS2_L573_NEWRESCUE` left a path silent for 0.3 s for a link silent for 4 s. A link with bytes or a ping unanswered for 600 ms gives way to one whose oldest is at most half as old. An idle link stays (nothing unacked), and so does the choice when all links are as silent. Established connections are not moved. Log: `l98 silentpick` |
| `HS2_L98_FIRSTCAP_MS` (p98) | 0 (off); 1500 tested | Iran (edge; no wire change); with `HS2_L627_FIRSTWAIT` | the first sub of a new connection still at its SYN for this long, on a link that read nothing for as long, moves to a link heard lately. Without it the bar is 3 x the link's last ping RTT, and behind a full queue that is many seconds: with a ping of 6.4 s eight connections waited 19.8 s on a link that went silent just after the pick. At most two moves, no header has gone out |
| `HS2_L98_BUDFLOOR_KBPS` (p98) | 0 (off) | each side alone (no wire change) | a floor in KB/s for the share of `HS2_L82_OPENSHARE`. The share is 1.5 % of the last 5 s of traffic and one grant takes 8 KB, so below about 109 KB/s no new connection ever gets a second copy. With 32 about four a second do |
| `HS2_L95_DIRFALL` (l95) | off (`=1` on) | both sides of a reverse tunnel, each for itself; both must know it (one optional field in the carrier block, an older peer sees nothing and the path behaves as before); Kharej needs `hs2 lb direct-listen` | an emergency way for an address with `via` udp, gre or auto: while none of its carriers is open and plain TCP does not get through in the set direction (two transfers of 128 KB each way fail within about 6 s, or lose 15% or more) but does in the other one (one transfer with at most 5% loss), new links go the other way. The setting is not changed. It ends with the carrier, or after three clean transfers in the set direction, at the earliest after 1 min (doubled, up to 30 min, when it comes again within 10 min). Nothing is measured while a carrier works (with `via` auto: while one could be used, chosen or not), and nothing happens when the set direction works or the other one passes only downloads. Iran needs no domain: Kharej tells the one of its certificate. `hs2 lb status` says what goes on, and why there is no way out when there is none. The path carries data again about 10 s after the carrier closed (`HS2_L95_FALLFILL`). Addresses on `tcp` are not covered |
| `HS2_L90_PEERLIST` (l90) | on (`=0` off) | the dialing side (Kharej of a reverse tunnel); no wire change, any peer | the other server's last announced address list (addresses, weights, fronts; the paths only Iran dials are marked) is kept in `<config>.peer-list.json` (0600, atomic, bound to `addr`) and dialed at the next start, cold or in a zero-downtime upgrade, until a live announcement arrives; that one replaces it entirely. Before, such a start knew only the addresses of its own config. A missing, damaged, foreign or over 7 days old file: as before. When there is no file, a status file under 10 minutes old is read instead (the first upgrade to this version). `"lb_source": "remembered"` in the status file while it is in use |
| `HS2_L90_ADVRETRY` (l90) | on (`=0` off) | Iran of a reverse tunnel; no wire change, any peer | the address list is sent on a new link at once, not after that link's kindInfo answer (an answer that a path dead Kharej -> Iran loses), at most once per 5 s and path and only when the other server took an announcement before in this run; and an exchange without an answer for 1 s is tried on a link of another path beside it (before: 5 s each, one after the other) |
| `HS2_L88_QUIETLINK` (l88) | on (`=0` off) | Iran; no wire change, any peer | a tunnel with one live Iran IP: a raw connection whose link died waits (up to 12.5 s) until another link of that IP is heard. Before, three looks in 0.9 s that found none ended it, with healthy but quiet links beside it. Log: `l88 quietlink` in the `l597` line |
| `HS2_L88_UPFIRST` (l88) | on (`=0` off) | Iran; no wire change, any peer | an upload whose first link had just died: the ring keeps the whole first 256 KB while the exit has read nothing (from the ul268 budget), so the rescue opens the connection at the exit. Before, it joined a connection the exit never saw and was reset after 5 s |
| `HS2_L88_UPRING` (l88) | on (`=0` off) | each side alone; no wire change, any peer | a connection whose link dies suddenly can resend all the peer has not read. Records (both sides): the ring armed at the death of the only sub is made for the whole unread tail (at most 16 MB a connection, 6 MB while the budget is half used; from the `HS2_L543_BUDGET_MB` budget, RAM/10 and at most 2 GB for the process, for the rescue round only); before, it kept the last 32 KB and the connection was reset 0.1 s after the death. Raw (Iran): the ring follows, before each write, what the exit has not reported read, at most 2 MB a connection, from the ul268 budget (at most MemTotal/16) and only while that is at most half used. No process bound grows with users. More in flight than a ring holds: still a reset, never inexact bytes. Log in the `l88 quietlink` part: `upring` (`grown`, `refused`, `over`, `nocov`, `short`), `armed whole`, `refused` |
| `HS2_L88_REPLYDARK` (l88) | on (`=0` off) | each side alone; no wire change, any peer | a striped connection is watched by `HS2_L595_UPKEEP` from its first send and while a chunk waits unwritten, so an answer (or FIN) queued behind a dark link goes to a live sub within about a second. Before, it waited until the path came back or TCP gave the link up (20-30 s). Log: `replydark` (`reg`, `held`) |
| `HS2_TOU_SWAP` (p65) | on (`=0` off) | both | each pair of a registered Kharej address and an Iran address has a UDP/GRE carrier of its own on that Kharej address; a carrier whose address, port or mtu changes stays until the new one works and its last link has ended; up to 128 carriers of a kind (towards an older hs2: 32, and the address of `udp_listen.ip` as before) |
| `HS2_L76_OPENSTALL` (p76) | on (`=0` off) | Iran | a new connection's first open, also a raw one, is given up on a link gone silent for about 300 ms and done again on another link (at most twice, rate-capped; before its header is sent, so the destination is dialled once). Before, it waited for the dead link's own 20 s limit. Log: `l76 openstall` |
| `HS2_L80_SLOWPROBE`, `HS2_L80_SLOW_MS`, `HS2_L80_PER_MIN` (p80) | on (`=0` off) / 110 / 6 | both (each side its own lines) | log only: one line for an l559 probe slower than `HS2_L80_SLOW_MS`, at most `HS2_L80_PER_MIN` a minute: where the time went (`at=up`, `down`, `write`, `exit`, `open`), the link and path of each copy, why there was no second copy (`budget`: the duplication budget was full, so the connection was raw and alone; `noslot`; `oldexit`), the link socket at the write, after 110 ms and at the answer (request acked, segments resent, `probertt`: BBR held it to 4 segments). `l80 probes 60s` counts probes with one and with two copies apart (all / slow). The exit logs an answer that stood in the write or was unacked after 110 ms. The exit's clock travels inside the probe answer's 16 bytes: no frame change, any mix of versions (an older exit: `exit old`) |
| `HS2_L82_OPENSHARE`, `HS2_L82_CONN_KB`, `HS2_L82_PERMILLE`, `HS2_L82_KBPS` (p80) | on (`=0` off) / 4 / 15 / 1024 | Iran decides; the exit only for replays (no wire change, any mix of versions; needs `HS2_MCONN_RESCUE_RST` on both sides) | while the 5 % duplication budget is full, a new connection still sends and receives its first `HS2_L82_CONN_KB` each way in two copies on two links, then goes on with one. The copies have a share of their own: a connection is charged twice `HS2_L82_CONN_KB` in advance, all of them together at most `HS2_L82_PERMILLE` (1.5 %) of all bytes over 5 s and `HS2_L82_KBPS` a second; more connections get fewer grants, not more bytes. Log, each minute: `l82 openshare .. new conns N, two copies A + share B \| one copy: key off, share part, share rate, old exit \| no hedge sub \| copies up/down/replay, % of all \| closed at bound` |
| `HS2_L80_MINRTT`, `HS2_L80_MINRTT_KB`, `HS2_L80_MINRTT_MBIT` (p80) | **off** (`=1` on) / 2048 / 20 | both (each for its own sending; no wire change; BBR and `HS2_LINK_CC_REFRESH`) | BBR sends at most 4 segments for 200 ms and a round when it saw no lower round trip for 10 s (PROBE_RTT); on a link with other users' data a small request then waits 30 to 250 ms with no packet lost. With the key a link that acknowledged less than `HS2_L80_MINRTT_KB` in 2 s has its congestion state restarted every 8 s, so the clock does not run out; transfers and warm links (an estimate of `HS2_L80_MINRTT_MBIT` and more) are left alone. Lab (lab1, 76 ms, no loss, 40 light users on 12 links, every link covered with KB 4096 and MBIT 10000): probes over 110 ms 65 -> 2 of 4872, p99 118 -> 81 ms; at MBIT 20 all of the lab's links counted as warm and nothing changed; not yet measured beside downloads. Counter `l80 minrtt N (late M, left alone busy B warm W)` in the `link cc refresh` line |
| `HS2_L83_REFUSED`, `HS2_L83_DIALBACK` (l83) | on (`=0` off) | Kharej; no wire change, any peer | a path on UDP or GRE: a dial inside the carrier that is refused, reset or ended was answered by the other host, so it does not close the carrier (before: TCP for 90 s, 300 s with `"via": "auto"`, after each restart of Iran). Refused twice over 1 s while TCP reaches hs2: closed as before. `DIALBACK`: a carrier left for failed dials alone is taken again, without the hold, once a probe went through it to hs2 and back |
| `HS2_L83_TURNFRESH` (l83) | on (`=0` off) | both; no wire change | a path that changed its carrier is judged afresh: the kharej drops its "unproven" mark, Iran its cuts, losses and flap penalty, and tests it at once (`HS2_P61_PROVE`) on a link of the new carrier |
| `HS2_L83_TURNFILL` (l83) | on (`=0` off) | Kharej; Iran keeps such links; no wire change | a path added, or moved to another carrier, in the last 10 minutes gets two links on it even when the pool is over its target, the second only once the first stood for 5 s. Nothing is closed for them |
| `HS2_L79_KEEPCOPY`, `HS2_L79_BUDGET_MB` (l79) | on (`=0` off): lab, 23 cut blocks: broken downloads 46 -> 0, stalls over 3 s 80 -> 11, light messages over 200 ms x0.97 (bound 1.09) / unset: RAM/10 in 64 MB..2 GB | Kharej, the download's sender; no wire change, any peer | a download that opened hedged (no records ring) and sent over 256 KB keeps the chunks the other side has not read yet (a reference, no extra copy of the bytes). When its link goes dark it goes on from there on another link, paced by `HS2_L607_PACE` and by what that link can send now (`HS2_L79_FIT=0`: not); without the key it stands still for 10 to 40 s and breaks. At most 16 MB per connection (6 MB past half of the budget). A connection over its cap, or one that finds the budget spent, keeps nothing for its next 32 MB and behaves as with the key off; the others stay covered. Log: `l79 keepcopy .. now N KB of N MB out: full N conncap N` |
| `HS2_L81_BESIDE` (l81) | on (`=0` off) | Kharej (the running process decides; no wire change) | an Iran address set from `via udp` straight to `gre`, or back, gets its new carrier at once beside the one in use (the second place `auto` has for it). New links stay on the former carrier until the new one is open, or go over TCP if it dies; when the last UDP link has ended the GRE carrier goes on as the only one. Without it no GRE carrier is made until the last UDP link has ended, which with users on them may be hours, and new links go over plain TCP meanwhile. Needs an Iran side that knows two carriers a path (`HS2_VIA_AUTO3`, for IPv6 also `HS2_VIA_GRE6`), else as before. |
| `HS2_L81_DIRASK` (l81) | on (`=0` off) | Iran (no wire change) | for a path just set to `dir auto`, Iran asks for an exchange as soon as Kharej keeps one of its connections (every 3 s, at most 10 times) instead of waiting for the next one, 15 s apart. The texts do not depend on it: until Kharej's first reading the status says what is waited for, or that Kharej takes no connection (no `hs2 lb direct-listen` there); then how far a count is (`37 of 200 packets so far`), the last known number, and how long a try still runs. When a direction changes is as before. |
| `HS2_L78_HALFBORN` (l78) | on (`=0` off; only with `HS2_ZDU=1`) | either side (the running process decides) | the peer check leaves out a half-born link: without any kindInfo answer 2 s after it came up on a cut path, or 7 s after on any path and silent for 7 s, with no user, in a pool where at least as many links did announce ZDU. UNIT.peers then reads `ZDU-OK links=93 zdu=90 half=3`. A peer that answers without ZDU is refused as before. A draining Kharej closes such links. No wire change. |
| `HS2_VIA_FLAP` (p34) | on (`=0` off) | Kharej | a carrier that opens for less than 5 minutes again and again: each such opening from the second on doubles the wait before its next use (fixed 30 s to 4 min, auto 60 s to 8 min), also over an upgrade |
| `HS2_VIA_DIAL2` (rc15p31) | on (`=0` off) | both | carrier `auto`: it takes two failed dials in a row inside a live UDP carrier to go back to TCP; `=0`: one |
| `HS2_RESCUE_LATE` (rc15p30) | on (`=0` off) | Kharej | a RESCUE or RREC that arrives after its own retry was answered: the join the user is on is not closed; both stay until new bytes tell which one leads. Counters `late kept / moved / first / retry` on the rescue line. No wire change |
| `HS2_TOU_MOVE` (rc15p30) | on (`=0` off) | Iran | light users on a lossy plain TCP link of a path on UDP get a sub in the carrier (at most `HS2_TOU_MOVE_PER_SEC`, 100, a second); the last sub outside the carrier stays as the second copy. Counters on the `lb via:` line. No wire change |
| `HS2_MCONN_STRIPE_KEEPSTALL_IDLE` (mb174, rel67b) | on (`=0` off) | both | a striped connection that keeps chunks (KEEPSTALL) is polled every 1 s so what the peer acked is freed; one quiet for 30 s (10 s while the process keeps over half of the 320 MiB global cap) drops its unacked tail. Before, quiet keep-alive connections pinned their last in-flight chunks and filled the global cap, and an active connection then lost its dark-path hole chunk (reset after 30 s) |
| `HS2_MCONN_RESCUE_KB` / `HS2_MCONN_RESCUE_MB` | `128` / `64` | both | raw rescue ring per connection / total |
| `HS2_MCONN_RESCUE_MS` | `1500` | both | silence before a rescue starts |
| `HS2_MCONN_RESCUE_REC_KB` / `HS2_MCONN_RESCUE_REC_MB` | `32` / `48` | both | records ring base size / total for the base rings |
| `HS2_MCONN_RESCUE_REC_SECS` / `HS2_MCONN_RESCUE_REC_MAXKB` | `3` / `1024` | both | cd152: a records ring holds 3 s of its connection's write rate, at most 1 MB (`MAXKB=32` = the old fixed ring) |
| `HS2_MCONN_RESCUE_REC_BIGMB` | unset: **sized from RAM** (rel67b; before: `64`) | both | budget for ring growth past 32 KB (a 2 Mbit/s call's ring is ~0.75 MB). Unset, rel67b takes max(min(256 MB, 10 % of RAM), 2 % of RAM), at most 1 GB — RAM is MemTotal or the service's cgroup memory limit when smaller (23 GB → ~470 MB, 4 GB → 256 MB, 1 GB → ~102 MB); the startup log line `mconn rescue-rec: big ring budget N MB (source …)` shows the value, and the `mconn rescue-rec:` counters line shows `big X KB of N MB`. Setting the key (MB) overrides it. mb174: a ring whose rate wants at most half its size for 3 s shrinks back; growth is tiered — calls up to 100 % of the budget, sustained writers 60 %, bursts 40 %. Production (~4.2k connections on rel66b/rel67) sat at the old 64 MB cap. A cap, taken only while used |
| `HS2_MCONN_RESCUE_RAMPCT` | `4` | both | with `HS2_MCONN_RESCUE_SCALE`, the ring budgets' cap in % of MemTotal |
| `HS2_HALF_CLOSE` (hc183, rel68) | on (`=0` off) | both | TCP half-close through the tunnel: a user's or target's FIN ends one direction only, the other keeps flowing (curl --data, nc -N, SMTP/RPC clients). Only toward a peer announcing ext bit13; an older peer gets the old full close. A half-closed relay waits at most 2 min (edge) / 3 min (exit) without progress |
| `HS2_HALF_CLOSE_MAX` (hc183b, rel68; 16384 since rel69j, b255 L7; was 4096) | `16384` (`0` = no cap) | both | at most this many relays wait half-closed per process; over it a relay ends at once with a reset (hc213 abandon mark; before rel69j a FIN) |
| `HS2_LB_REC_RAMP`, `HS2_LB_LOWER_EVID` (wj178, rel68) | on (`=0` off) | both | a recovered path climbs back to 1.0 on a ramp; a weight is lowered only on evidence (two low readings or real loss) |
| `HS2_LB_CALL_STUCK_GAP_STRICT` (wj178, rel68) | on (`=0` off) | Iran (edge) | a receive gap alone (talk-spurt pause) no longer counts a call as stuck |
| `HS2_MCONN_CALL_RESEND` (r68fix, rel68b) | on (`=0` off) | both | a lite call's chunks are kept until TCP acked them and a dead sub's unacked ones are sent again on a live sub (with `HS2_MCONN_STRIPE_RESEND`); on Iran a sub given up by the stuck-call trigger whose close handshake never completed counts as unclean. Before, a call whose subs went dark was reset 10-30 s after the stuck-call give-up ("missing bytes never arrived"; rel67b too). The receiver drops what it already has by offset; no wire change |
| `HS2_MCONN_DARKCALL_MS` (cs194, rel68b) | `1000` (clamped 300-5000) | both | the dark-evidence window of `HS2_MCONN_DARKCALL` |
| `HS2_MCONN_STRIPE_DL_COPIES_MAX` (dl188) | `4` (`0` = no bound) | Iran (edge) | the cap of `HS2_MCONN_STRIPE_DL_COPIES` |
| `HS2_UL268_RESCUE` (ul268, rel69l) | on (`=0` off) | Iran (edge) | data-dark path rescue: a link whose data is frozen (TCP_INFO: unacked and bytes_acked unchanged for >= max(1 s, 8 x srtt), or backoff >= 2) on 2 consecutive 250 ms watch ticks, while a link on another path still acks, joins the rescue set; only the Iran conns with a non-bulk sub on that link are visited (link index), a raw one is rescued only when its ring covers the link's SIOCOUTQ + 64 KB, calls are left to darkcall (dc254), the two exclude each other per conn for 1.5 s; a fast raw writer's ring grows to half a second of its rate (<= 8 MB per conn, <= min(256 MB, RAM/16) per process); logs "ul268: dark ..." and "ul268 scale: ..." |
| `HS2_UL268_HOLD_MS` (ul268, rel69l) | `2000` | Iran (edge) | after a dark link's visit started a rescue, that link is not visited again for this long (it stays in the join avoid set) |
| `HS2_UL281_SLOT` (ul281, rel69l) | on (`=0` off) | Iran (edge) | a NEW fast upload (raw sample >= 80 Mbit/s, raw conn younger than 20 s, first growth only) whose growth finds all 8 stripe slots held may take one of the 4 extra stripe slots that `HS2_MCONN_STRIPE_DL_FAIR` gives fast downloads (shared, bounded at 12 per process); before, every upload was refused and stayed on its raw first link (~200 Mbit/s at 80 ms once autowin cut the window to the 2 MiB base). lab2 ul281d, 10 interleaved off/on pairs: upload 229 -> 327 Mbit/s (+98, CI [+72, +123], 10/10), light p99 unchanged, 0 fails; logs "ul281: new upload took stripe slot ..."; no wire change |
| `HS2_CS286_CALLAPART` (cs286, rel69l) | on (`=0` off) | both | a call's copy sub never rides the path of the call's other sub while another path exists: re-picked on a healthy other path, else a lowered/cooled one (a lowered path beats both copies on one path), else a degraded one; also when the call placement falls back to the plain pick; logs "cs286 kept/moved/nocand" in the "mconn call" 10 s line |
| `HS2_B296_DCSKIP` (b296, rel69m) | on (`=0` off) | both | the darkcall timer (every 200 ms) skips a non-call conn proven idle: its last visit found nothing to do and every live sub fully consumed by the peer (written == consumed, none dark or capped, no outcome check due, no dc254 episode), and no write, new sub or call roll happened since (the conn's write sequence is unchanged); call conns are never skipped and every 25th tick (5 s) visits all conns. Cuts the timer's m.mu and ack-mark reads on idle conns (5-6 % CPU and late ticks at 2x load). lab3 sc4x: 7 interleaved 1x pairs neutral (all CIs straddle 0), 1.5x equal or better (crowd p99, stall seconds, 0 darkcall switches vs 3); the darkcall stats line ends "b296 skip N"; no wire change |
| `HS2_GC296_RINGPOOL` (gc296, rel69m) | on (`=0` off) | both | rescue ring buffers (rescue/raw rings and rrBig rings) are taken from a sync.Pool per power-of-two size class (4 KB-8 MB) and returned when the ring is dropped, instead of a fresh make each time; the ring bytes still count against the existing budgets (rescue mem cap, `HS2_UL268_MEM_MB`, rrBig RAM-scaled) and a pooled buffer survives at most 2 GC cycles, so the pool is bounded by those budgets, not by user count. lab2 storm pairs: alloc -26..-50 %, kharej GC cycles -32 %, Iran RSS +137 MB, latency within noise; no wire change |
| `HS2_B302_COPYCNT` (b302, lab) | on (`=0` off) | both | each link keeps a counter of its copy subs, so linkCopies reads one number instead of walking every stream on the link under LinkManager.mu (sc307 2x scale: an O(streams) walk per placement). No wire change |
| `HS2_B307_ASYNCCLOSE` (b307, rel69n) | on (`=0` off) | both | default on since b315 (b310 had turned it off after a lab2 1x re-check showed about 20 % less heavy throughput; the p313 fair A/B with per-half RPS masks traced that to the lab H1 softirq bias: async is neutral on heavy, -2.5 % n.s., and equal or better on ICMP p99 5/6 and call p99 4/6). With it on, msub.close does its bookkeeping at once, runs the smux Stream.Close (whose FIN waits behind every queued link write) in a goroutine and waits for it at most 1 ms; a slower close finishes alone. Other closers no longer queue in the close Once (sc307 3x: Iran Once wait 116 s -> 1.6 s per 20 s). The mem line shows `b307close: async/pending`. No wire change |
| `HS2_B311_HEAVYSYNC` (b311, rel69n) | on (`=0` off) | both | only matters with `HS2_B307_ASYNCCLOSE` on: a heavy connection (ever striped, or switched to bulk) keeps the synchronous sub close, so its retire/subDied order stays as in rel69m; light connections keep the async close. The mem line shows " b311: heavysync=N"; `HS2_B311_TRACE=1|all` logs one line per heavy (or every) sub close; no wire change |
| `HS2_B303_DUPSTICK` (b303, lab) | on (`=0` off) | both | with `HS2_B278_L3STALL` on, an interactive TUN flow keeps the dup's second link (the dupSecond + b278 pick) in its lane slot while the first copy's link and the link list are unchanged and that link stays alive, dup-capable, not stuck, not newly heavy or cut and off the first's path, re-picking at most every 1 s; a same-path fallback pick is not kept. The pick itself is unchanged; it ran per packet before (~4 us over 130 links, now ~36 ns kept). b278's "moved off the first's path" counter now counts flow moves, not packets. No wire change |
| `HS2_B308_DUPAVOID` (b308, lab) | on (`=0` off) | both | with `HS2_B303_DUPSTICK` on: when an interactive flow's first copy leaves a link that is stuck (b278 verdict) or on a cut path, that path is avoided by the flow's second copy for 3 s: a kept or fresh second-copy pick on that path or on the new first's path is re-picked (rendezvous over not-stuck links, light/off-cut first) on a third path; with no third path the pick stays. The stuck verdict is per link, so the dark path's other links looked healthy right after the first moved (ab306: 4-14 second copies on the dark path, then up to 3.8 s with both copies on one path). The b278 stall line ends "b308 on/held/moved". No wire change |
| `HS2_B309_DUPSCAN` (b309, lab) | on (`=0` off) | both | with `HS2_B278_L3STALL` on: when the dup's second-copy pick is left on the first copy's path, on a stuck link, on a cut path or on an avoided path, every link on another path is tried in rank order (the dupSecond rendezvous rank; light first; skipping dead, non-dup, stuck, cut and avoided-path links) instead of only the single top-ranked one; with `HS2_B303_DUPSTICK` on the flow also avoids, for 3 s, the path of a kept second link it left stuck or cut. Nothing valid: the old pick stands (never dropped). ab308 b303 R1A: a dark on the second copy's path kept both copies on one path for 86 echoes. No allocation; the stuck read is done only for candidates outranking the best valid one. The b278 stall line ends "b309 on/held/moved". No wire change |
| `HS2_B312_OPENNOLOCK` (b312) | on (`=0` off) | Iran (edge) | a connection's join and stripe sub opens (every sub after the first) pick their link, open the stream and write the header without the connection's own lock; only the install takes it, and an install that finds the connection ended closes the stream and releases the pick (the open fails as one after the end would). The first sub keeps the locked path. Removes the per-connection wait behind pickPlaneCall (and its retry sleeps) that every sub Close/forget, end and the other plane's open queued on at 3x load; the pick itself is unchanged; the mem line shows " b312open: nolock=N locked=N ended=N"; no wire change |
| `HS2_B313_RJMEMO` (b313) | on (`=0` off) | Iran (edge) | a rescue join's placement (rs145, under LinkManager.mu's write lock) evaluates its per-link filter (path not left, fresh, other Iran IP, not lowered, light/no copies) once per pick instead of in each of up to 16 scans, and skips a scan no link can pass; the link chosen is the same; the mem line shows " b313rj: joins=N skipped=N"; no wire change |
| `HS2_B313_RJFAST` (b313) | on (`=0` off) | Iran (edge) | with `HS2_LM_FASTPICK` on, a rescue join is placed under LinkManager.mu's READ lock with the fpPicks compare-and-swap (as lk162's fast picks), retried a few times and then left to the old write-locked path; same pick order; removes the writer convoy that made the rescue joins 40-90 % of the Iran LinkManager wait; mem line " b313rj: ... fast=N none=N retry=N fallback=N"; no wire change |
| `HS2_B322_EXITNOWATCH` (b322, rel69o) | on (`=0` off) | Kharej (exit) | an exit sub (non-raw first sub or join sub, e.g. a call's copy) gets no watcher goroutine parked on its stream's and connection's death; the same bookkeeping (close the stream on connection death, traffic.done, exit-sub gauge) runs exactly once from the sub's close or from the connection's end. In the hourly reconnect storm that is ~2 fewer goroutine spawns/wakeups per reopen on the exit (st328 lab3 A/B with an equality round: Kharej storm run-queue peak -16 %, sched-latency p99 -16 ms, goroutines created -4.6 %, storm ICMP p99 slightly better, quiet call/ICMP equal within noise; watch the Iran sched p99 and storm open p99 tail in the canary). The mem line shows ` b322: nowatch/close/die`. No wire change |
| `HS2_B327_PICKLIST` (b327, rel69p) | on (`=0` off) | both | a user connection's fast pick (pickHeldFast, under LinkManager.mu's read lock) scans a short candidate list instead of every link: per steering group (one path's links not turned off; the off links of all paths) the best 16 tier-0 links by the pick key plus the group's next-best as a threshold, stripe-held links always included; rebuilt by one picker when the pool, a sample or a steer tick moved the epoch or a threshold beats the choice (others take the full scan meanwhile). The path's steering factor is cached on each link at every steer tick. Same class order and (slack 0) the class's lightest load, as the full scan; the fpPicks compare-and-swap is unchanged; no allocation. st327 lab2 5-round A/B: Iran pick CPU per reconnect storm -65..-75 %, mconnEdge.open -32..-45 %, no latency metric significantly worse (quiet game p99 +4.5 ms median, inside the equality noise; watch it in the canary). The mem line shows ` b327: list/build/stale/full/scan k= slack=` and ` b327pile:` (most placements on one link per second); seconds with >= 40 placements log `b327pile:`. No wire change |
| `HS2_B327_K` / `HS2_B327_SLACK` (b327) | 16 / 0 | both | with `HS2_B327_PICKLIST` on: candidates per steering group (1..16) and the load a list pick may exceed a group's threshold by (0 = always the class's lightest load; 1 put up to half the storm picks one placement above it). Lab tuning only |
| `HS2_B325_STORMPICK` (b325, lab) | off (`=1` on) | both | the full-scan held pick reads the smux session's closed flag directly and picks power-of-two-choices inside the best class (breaks the lost-CAS herd: -89 % rescans) - no CPU or latency gain over noise in st325, kept off; `HS2_B327_PICKLIST` takes precedence when its list is valid. Mem line ` fp: held= plane= retry= fallback= heldretry= heldfallback=`, ` b325: picks= p2c=` |
| `HS2_B337_PATHSTALL` (b337, rel69p) | on (`=0` off) | Iran (edge) | a waiting link whose own path is stalled whole (2+ of its links wait and they outnumber that path's prompt links) is not judged stuck before its wait reaches 20 s (a path throttled for everyone is still judged, ~14 s later; lone throttled links as before); stops the stuck-drain storm after a down-direction cut (ab337: 66 -> 4 verdicts per run at 4500 users); mem line ` b337: held=N paths=N` |
| `HS2_B339_PATHHYST` (b339, rel69p-rc2) | on (`=0` off) | Iran (edge) | once a path is stalled whole, its links stay held from stuck verdicts for 20 s from the first stalled sample while part of the path answers again (a path still stalled whole keeps the b337 rule); ab339/ab339b: short cuts close no idle users, a dead path is still judged by 20 s; mem line ` b339: hyst grace cuts flaps short` |
| `HS2_B339_CUTGRACE` (b339, dark) | off (`=1` on) | Iran (edge) | drainTick does not reclaim (idle close, evac, trickling force) on a cut-drained link until its path's cut has lasted 30 s (no grace for a re-cut within 120 s); re-marks retiring links on a newly cut path; ab339c: no user-visible gain while `HS2_LB_EVAC` is off |
| `HS2_B338_RC_GAP0_MS` (b338, rel69p-rc2) | 500 (`=0` off) | both | rescue-cut per-connection backoff: the first drop is taken, each further drop on the same conn within 30 s waits 0.5 s << n (max 16 s); counted as `held by the per-connection backoff N` on the `lb rescue cut` line (rb339: bounds a 148-subs-in-11-s loop) |
| `HS2_B340_SKIPCUT` (b340, rel69p-rc2) | on (`=0` off) | both | light / call / rescue placement first skips links marked by rescue-cut, falling back to them only when no unmarked link exists (rb340: 0 copies placed on marked links, backoff idle) |
| `HS2_B342_DCFAST` (b342, rel69p-rc3) | on (`=0` off) | both | darkcall switches a call's primary that has bytes in flight and no ack progress for max(3 x srtt, 300 ms) to another live copy on another path, not cut-marked, with recent ack progress of its own, without waiting for RTO backoff; never to a stalled or unheard copy; one action per 3 s darkcall gap (rb342: switch at ~0.4 s instead of 1.2-2 s, no flapping). Counters `b342 dcfast on sw N nocand N maxage ms` on the darkcall stat line; log `darkcall b342 fast` |
| `HS2_B388_PEEREXEMPT` (b388, sec353 1a) | on (`=0` off) | both | the reality front's pre-hello cap (64 connections per client /24 before the ClientHello) exempts peer IPs: the other side's lb IPs (re-read on reload) and IPs that authenticated a link in the last 24 h; each peer IP has its own bound of 2*max_links+8 pre-hello connections. A same-/24 neighbour can no longer push our own link refill off reality. Probe answers are unchanged. b411: an IPv6 peer is exempt by its /64 (an `auto6` address that moves inside it stays exempt; the bound is shared by the /64), and the IPs that authenticated a link are saved to `<config>.peer-ips` (0600, 7 days, at most 256) and loaded into the static part at the next start, because the listening side's config usually does not list the dialer's own source IPs (its primary is never listed there, `auto6` resolves only on the other side). Counters `reality.peer_exempt` (`static`, `saved`, `learned`, `bound`, `exempted`, `capped`) in the status file, reject reason `prehello_cap_peer` |
| `HS2_B375_RRCOVER` (b375, rel69q-rc1; off since rel69q-rc2) | off (`=1` on) | both | rel69q-rc2: off by default (sk393: drop-storm opens p50/p99 +30-40 % with it on, never covered in any lab run). With `=1`, an er97 records rescue (`HS2_MCONN_RESCUE_REC`) covers the exit's missing range [Rk, Bi) from the retired subs' queued, in-write and kept (sent-list) chunks below the records ring, byte-exact (the exit drops offsets it has); only a range nothing holds still ends the conn (nocover). rb372 B2 k7: a 2 Mbit call ended nocover with 62.5 KB still on Iran. Counters `b375 on floor F ext N (KB) full N short N infl N` on the rescue-rec stat line |
| `HS2_B375_RINGFLOOR` (b375) | off (`=1` calls + heavy queue, `=2` all) | both | a records ring's cap is at least the conn's in-flight bytes (largest sub queue + written-unacked from darkcall's tcp_info, at least one lite queue; never shrunk below it) and the young window's rate, up to `HS2_MCONN_RESCUE_REC_MAXKB`, growth from the big budget. `=1` only for calls and conns whose largest sub queue reached `HS2_B375_RINGFLOOR_QKB` (32 KB, sticky). Covers bytes written into a dark socket and kept nowhere. Dark: rb375 (on for every conn) +150-380 MB RSS and ring grow/shrink churn |
| `HS2_B399_STALLPICK` (b399, rel69r-rc2; off in rel69r-rc4; on again since rel69r-rc5) | on (`=0` off) | both | rel69r-rc5: on again with the v3 marks (sk405: precision 74 %, reconnect-wave fails -97 %, storm call tails within A/A noise; a mark needs >= 2 pending links that read within 2 s of now, a cleared path re-marks only after 3 s; a marked path is no callmove target, b406). rc4 had it off (sk402: rc3 precision 34-47 %). New user opens rank the links of a silent path last (as a reported cut is) before the LB judge's cut verdict: no read on any link of the path for `HS2_B399_STALL_MS` and >= 2 links with writes unanswered as long, while another path is healthy (every path silent: no mark). A new mark needs the pool and the path up >= 10 s and a read on the path within 10 s (no start-up marks). Nothing is closed or moved; marked links are still used when nothing else is eligible. sk399b (lab3, 5 pairs): reconnect-wave open fails -98 %, storm-open fails and p99 better, tail cost = A/A noise. Log `b399 stallpick: path P stalled` / `clear after` |
| `HS2_B399_STALL_MS` (b399, rel69r-rc2) | 300 | both | the silence (ms, 150-10000) that makes a path stalled for `HS2_B399_STALLPICK` |
| `HS2_CENSOR_DETECT` (b382, step-3 F2 censor351 v1 level 1, rel69r-rc6; alias `HS2_CENSOR`) | Iran: on, Kharej: off (`=0` off, `=1` on; per host) | both | rel69r-rc6: on by default on the Iran side only (LOGONLY data collection); the Kharej side stays off until its version is proven (`=1` turns it on there).  censorship detector, **detect and log only**: read-only hooks (dial stage, listener handshake outcome, link death class with TCP_INFO RST timing, LB path loss/queue/silence, front, user opens) feed a bounded event ring; an evaluator every 5 s groups trouble into episodes per Iran IP and classifies them into 9 censorship and 7 ordinary classes with a confidence. Lines `censor351: v1 ep=… class=… conf=…` (max 30/min), status block `censor`, `hs2 status --censor`. Feeds no LB, dial, close or timing; off = no goroutine, no allocation. Level 2 (raw RST/SYN sampler) not built (owner decision D4) |
| `HS2_B449_PSTUCK` / `HS2_B449_PSTUCK_MS` / `HS2_B449_PSTUCK_HARD_MS` (b449, rel69r-rc12) | on / 1500 / 8000 (`=0` off) | both | a lite one-copy connection whose primary sub has not written for 1.5 s while another usable sub exists moves to the live sub (its kept chunks resent); one with nothing kept is ended cleanly after 8 s instead of hanging (lab b446: heavy downloads hung 63-87 s after a link-retire wave) |
| `HS2_B449_DARKOPEN` (b449, rel69r-rc12) | on (`=0` off) | Iran (edge) | a connection that received within 10 s and whose link went silent while a write waits for an answer gets a light sub on another link at once (the Kharej's stuck rule moves the primary there) |
| `HS2_B449_KEEP_FLOOR_KB` (b449c) | 64 (`=0` off) | both | a connection's kept bytes up to the floor are dropped only on TCP proof and kept over the global cap, so a small request never has an age or cap gap (no lost-copy reset after a sub death) |
| `HS2_B449_FLOORFAST` (rc14d) | on (`=0` the old scan) | both | when a connection's kept bytes are at or under the floor the write path skips the age-trim scan (same result; Iran CPU) |
| `HS2_B449_TGT_WAIT_MS` (b449d) | 1500 (`=0` off) | both | where the old rule reset a connection for a lost copy with no fresh target, its chunks wait up to this long for a live sub (or a new join) and are resent; at the deadline it resets as before |
| `HS2_B449_SLOWOPEN_MS` (b449e) | 1000 (`=0` off) | Iran (edge) | a light open still pending after this long gets one second open in parallel on another link; the first to answer carries the connection |
| `HS2_B449E_CAPWAIT` (b449e, rel69r-rc14) | on (`=0` off) | Iran (edge) | the slow-open clock skips the time an open waited for a `HS2_B457_PICKCAP` slot (a queue wait is not a dark link; without it a ZDU exit fired ~4.6k second opens) |
| `HS2_B449H_OPENSKIP` (b449h) | on (`=0` off) | Iran (edge) | an open retry leaves out the links this connection's open already failed on whenever another link can take it |
| `HS2_B449J_UPGSAFE` (b449j, rel69r-rc14) | on (`=0` off) | both | a non-raw sub dying in the raw -> records upgrade handshake keeps the connection when the raw first sub lives and nothing was lost: Iran sends UPGRADE again (same boundary) on another sub, Kharej answers it again. Lab: every heavy-download death in the handshake (second 5-6) is gone. Mixed versions end as before |
| `HS2_B457_PICKCAP` (b457, rel69r-rc14) | 2 (`=0` off) | both | at most N join-sub link picks run at once in the process (a new connection's first sub is not capped). At a ZDU exit thousands of joins used to scan every link together (Iran 8-9 of 10 cores, TUN ping waiting behind them) |
| `HS2_B458_CAPLAT` (b458, rel69r-rc14) | on (`=0` off; acts only with the cap on) | both | call- and game-like connections skip the pick cap. Counters `pickcap_*` / `join_*` in `status.json`, a `b458:` log line every 30 s while they move |
| `HS2_ZDU_PACE_RATE` (b447/b454) | 2667 (`=0` unpaced) | Kharej (old ZDU process) | users closed a second at a drain end with users left; the pace starts early enough to exit at the deadline |
| `HS2_B468_DRAINFAST` (b468, rel69r-rc14) | on (`=0` the b454 link pace) | Kharej (old ZDU process) | the drain-end pace closes user connections (each one cleanly, all its subs at once) instead of links; every link stays up for the users not yet closed and the links close together right before the exit |
| `HS2_B469_STEP_MS` (b469, rel69r-rc14) | 5 (1..25; 25 = the rc14g step) | Kharej (old ZDU process) | the DRAINFAST pace step: the same rate in smaller batches (~13 users instead of ~66) |
| `HS2_B469_DRAINSMOOTH` / `HS2_B469_ENDS` / `HS2_B469_PCT` (b469, rel69r-rc14) | on / 500 / 400 (`=0` off) | Iran (edge) | >= ENDS user-connection ends in 500 ms raise the GC target to PCT % until 2 s after the storm (15 s at most; the soft memory limit still bounds the heap), so the GC cycle does not land inside a drain-end pace (lab: TUN stalls 116-161 ms before the exit gone) |
| `HS2_CLOSE_PACE` / `HS2_CLOSE_PACE_MAXWAIT` (b450/b452) | 500 x GOMAXPROCS a second / 2.5s (`=0` off / no cap) | both | a burst of user-connection closes (drain end, HH:01 xray restart, client network drop) tears down at a paced rate so the TUN's links keep their turn (lab 6000 users: one-way TUN delay 37 -> 250-380 ms without it) |
| `HS2_RESC_FASTPICK` (b451) | on (`=0` off) | both | rescue placement scans under the read lock with the fast path's compare-and-swap (the same link a serial pick would choose); no writer convoy in open storms |
| `HS2_ZDU_LBSEED` (b438) | on (`=0` off) | both | the old ZDU process sends its LB judge's per-path state; the new one seeds its judge from it instead of starting with "no reading yet" for 10-16 s |
| `HS2_B459_DEADGEN` / `HS2_B460_DGBATCH` (b459/b460, lab) | off (`=1` on) | Iran (edge) | joins pinned to a dead old ZDU generation fail at once / in batches (off: ping max +77 ms after the exit in r459) |
| `HS2_LITE_HEDGE8` (b466/b467 K4M2, rel69r-rc15) | on (`=0` off) | both (Iran decides) | light-user hedge: a lite connection opens a second (hedge) sub at connect, first-or-join at the exit (role 7, HEDGE3), the exit makes Iran's first sub the primary (HEDGE4), an early download stripe sampler (HEDGE7), and the exit waits up to `HS2_LITE_HEDGE8_MS` for the first sub before a hedge sub creates the connection. A connection turns heavy (one copy on the primary, hedge sub dropped) by `HS2_LITE_HEDGE3_BYTES` and `HS2_RC15_HEAVY_KBPS`. Iran hedges only toward an exit that announces ext cap bit 18 (`capExtLiteHedge`): a rel69r-rc14 / rc12 exit gets the old raw first sub and no hedge, so mixed versions work |
| `HS2_LITE_HEDGE3_BYTES` / `HS2_LITE_HEDGE3_MS` (rel69r-rc15) | 4096 / 200 | both | the hedge window: the early buffer kept for the join replay, and the base of the heavy (one-copy) threshold; `0` is honoured. The b464 lab defaults were 16384 / 400 |
| `HS2_LITE_HEDGE8_MS` (b466, rel69r-rc15; default 8 since rel69r-rc15p9) | 8 (20 before rel69r-rc15p9) | Kharej (exit) | how long the exit waits for a hedged connection's first sub before the hedge sub creates the connection (lab, equal paths: light probe p99 99.8 -> 88.1 ms, p99.9 -12 ms; unequal paths and made-by-hedge unchanged) |
| `HS2_RC15_HEAVY_KBPS` (rc15b, rel69r-rc15) | 32 (`=0` the old cumulative rule) | both | a hedged connection turns heavy only after it moved more than `HS2_LITE_HEDGE3_BYTES` plus this many KB for every second of its age in one direction: downloads and bursts cross it at once, long-lived light connections keep both copies (lab under link kills: crowd p99 3617 -> 173 ms against the cumulative rule) |
| `HS2_RC15_HEDGE_NOWAIT` (rc15b, rel69r-rc15) | on (`=0` off) | Iran (edge) | the hedge sub open never queues for a `HS2_B457_PICKCAP` slot; no free slot = no hedge for that connection (12k ZDU exit: cap wait back near rel69r-rc14) |
| `HS2_RC15F_JOINRES` (rc15f, rel69r-rc15) | on (`=0` off) | Kharej (exit) | when a fresh light sub joins a call connection, the copies stranded on the call's subs that received nothing for >= 400 ms are resent on it at once; no wire change (real WAN with partial link faults: longest call stall -4.7 s against rel69r-rc14 in the first 4 pairs) |
| `HS2_B470_PACEFIX` (b470, rc14j, rel69r-rc15) | on (`=0` the rel69r-rc14 open-loop pace) | Kharej (old ZDU process) | the paced ZDU drain end keeps its deadline: the user pace spreads its users over the lead it started with (never above `HS2_ZDU_PACE_RATE`), keeps a debt for close work and oversleep, and closes big batches in parallel. Lab ZDU exit at 24k connections: the old process exits on time (-0.55 s) instead of 1.7 s late with a hand-off timeout |
| `HS2_RC15C_BURST`, `HS2_RC15C_CAPQUIET_MS`, `HS2_RC15D_HEDGE_BURSTS`, `HS2_RC15D_FRESH_MS` (rc15c/rc15d, lab) | off / 0 | both | hedge-CPU experiments kept in the tree, not release settings; all failed their A/B |
| `HS2_LITE_HEDGE10`, `HS2_LITE_H6`, `HS2_B463_NORAW`, `HS2_B462_DBG`, `HS2_LITE_HEDGE2` (b455-b469n, lab) | off | both | experiments and debug counters kept in the tree, not release settings; `HS2_LITE_HEDGE10` and `HS2_LITE_H6` (ext cap bit 17) failed their A/B |
| `HS2_L480` (l480b, rel69r-rc15p1) | on (`=0` turns the whole family off) | both | master key: turns on `HS2_L480_STICK`, `HS2_L480_LIVEPICK`, `HS2_L480_NEWPICK`, `HS2_L478_FASTOPEN`, `HS2_L477_TAILRES` and `HS2_L480D_PAIRSK` at once (with the master `0`, STICK / LIVEPICK / NEWPICK / FASTOPEN / TAILRES can still be turned on one by one with `=1`; PAIRSK needs the master); no wire change, mixed versions safe |
| `HS2_L480_STICK` / `HS2_L480_HOLD_MS` (l480, rel69r-rc15p1) | on with `HS2_L480` / 3000 | both | after a lite connection's dark primary moves to a live sub, the old sub is not made primary again and gets no duplicate copies until its link reads again plus `HOLD_MS` |
| `HS2_L480_LIVEPICK` / `HS2_L480_NEWPICK` (l480/l480b, rel69r-rc15p1) | on with `HS2_L480` | both | opens for a dark connection pick only links that read within 400 ms (pool-wide; none = the pick is unchanged); a new connection's first sub and hedge sub leave out links that are silent while they have opens pending |
| `HS2_L478_FASTOPEN`, `HS2_L478_GLOBAL`, `HS2_L477_TAILRES` (l477/l478, rel69r-rc15p1) | on with `HS2_L480` / 256 | both | a lite connection whose primary went silent opens a fresh sub at once (at most `GLOBAL` such opens in flight per process), moves the primary to it and resends the silent episode's tail on it |
| `HS2_L480D_PAIRSK` (l480d, rel69r-rc15p1) | on with `HS2_L480` | both | while a STICK holds, a call pair is still placed (the old stuck sub left out) instead of falling back to the plain duplicating path (real WAN: calls stuck > 3 s back to rel69r-rc15) |
| `HS2_L485_CALLOPEN` (l485, rel69r-rc15p1) | on (`=0` off) | both | one slow second open (b449e) per pending open, the LIVEPICK mark on every call open, and no new call / slow-open sub while a connection has 3 fresh (< 2 s) subs that received nothing; no wire change (lab: call p99 3838 -> 854 ms, longest call stall -4.5 s, nothing worse) |
| `HS2_L480D_CALLPEND`, `HS2_L480D_CALLLIVE`, `HS2_L476_JOINRES`, `HS2_L476_JOINPRIM`, `HS2_L480C_DBG` (l476-l480d, lab) | off | both | experiments and a debug trace kept in the tree, not release settings (CALLPEND / CALLLIVE failed their A/B) |
| `HS2_L487_CALLDETECT` (l487, rel69r-rc15p3) | on (`=0` off) | both | a call-like connection that is not rescue-capable (its first sub opened hedged, non-raw) is registered for darkcall too, so its dark primary is proven, switched to a live sub, and a fresh sub is asked for when no live candidate is left; finished connections leave the list; no wire change (lab: call samples > 3 s -176 a run, call freeze episodes > 3 s -2.3 a run, longest call stall -1316 ms, light p99 -170 ms) |
| `HS2_L487_DBG` (l487, lab) | off | both | darkcall registration / kick trace, not a release setting |
| `HS2_L488_FRESHBACK`, `HS2_L488_REC_MAX_MS`, `HS2_L488_REC_NOTCP_MS` (l488, rel69r-rc15p3) | on (`=0` off) / 5000 / 1500 | both (picks on Iran) | a link whose read resumes after >= 600 ms of pending silence is "recovering" until its TCP_INFO shows no retransmit backoff (at most 5 s; 1.5 s without a socket); a new light connection's first sub and hedge sub leave it out (none left = pick unchanged); no wire change (lab: light p99.9 2874 -> 188 ms, light samples > 2 s 32 -> 3) |
| `HS2_L491_KEEP`, `HS2_L491_HEDGE` (l491, rel69r-rc15p4) | on (`=0` off; `HS2_L491=0` turns both off) | Iran (edge) | KEEP (KEEPPROOF): the 1 s sweeper's TCP look no longer drops a sub's kept chunks while its link still has unacked bytes and read nothing for the keep age (a message written just before its Iran IP went dark stays resendable); HEDGE (APART): a light connection's hedge sub is placed on an Iran IP none of its other live subs ride (none usable = pick unchanged); no wire change (lab, one Iran IP blackholed at a time: crowd broken connections 9.0 -> 0 a run, missing bytes 8.8 -> 0 a run, both proven) |
| `HS2_L491_CALL` (l491, lab) | off (= `HS2_L491`, default off) | Iran (edge) | APART for call subs too; kept off until its own A/B (lab: call p99 trend worse, n.s.) |
| `HS2_L495_B274LOOP` (l495, rel69r-rc15p4) | on (`=0` off) | both | a one-sub call in its open backoff no longer asks b274 for its second sub and passes the call budget on every manager wake; no wire change (lab: b274 / upgrade log lines 5050 -> 34 a run, proven; no light or call metric worse) |
| `HS2_L495_ACKSKIP` (l495, rel69r-rc15p5) | on (`=0` off) | both | the cs223 give-up resend leaves out chunks acked on any sub (give-up resends -35 %, proven); with UPDCALL the per-sub ack is fresh enough on calls |
| `HS2_L496_UPDCALL` (l496, rel69r-rc15p5) | 250 ms (`=0` off) | both | smux sends a time window update (every 250 ms of consumed bytes) only on the subs of a connection this side sees as a call, so ACKSKIP leaves out what the peer already read; wins over `HS2_L496_UPDTIME` |
| `HS2_L496_UPDTIME` (l496, lab) | 0 (off) | both | the same time update on every stream; not a release setting (+12 % CPU in the lab) |
| `HS2_L499_WAITMS` (l499, rel69r-rc15p5) | 1000 (`=0` off) | Iran (edge) | a light or call sub is not placed on a link whose oldest control ping has waited >= 1 s while another link exists (first sub, hedge / join / call picks); no wire change (lab: light p99.9 -41 ms, proven). **Never turn it off alone**: the other rel69r-rc15p5 keys lean on it (lab: calls stuck ~20 s in 3 of 8 runs without it); roll back all rel69r-rc15p5 keys together or run the older binary |
| `HS2_L499_FIRSTRESCUE` (l499, rel69r-rc15p5) | on (`=0` off) | Iran (edge) | b449's dark open of a connection that has received nothing yet goes with the hedge role (first-or-join), so the exit creates the connection from it instead of waiting for a blackholed first sub; no wire change (lab: light probe failures and samples > 2 s 1.5 / 1.7 -> 0 a run, p99.9 incl. failures 5000 -> 1099 ms, proven) |
| `HS2_L498_DARKLIVE` + `HS2_L500_PINGSIL`, `HS2_L500_PINGSIL_MS` (l498 / l500, rel69r-rc15p5) | on + on (`=0` off) / 1500 | Iran (edge) | DARKLIVE: b449 dark / no-sub / target-wait opens carry the LIVEPICK + NEWPICK marks, so a call's new sub avoids the dead group's links; PINGSIL: a path all of whose answered links have a control ping unanswered >= 1.5 s with no read since, while >= 2 other paths answer, is cut at once (one Iran IP blackholed: path cut 20.8 -> 9.2 s, proven). **Always together**: PINGSIL without DARKLIVE hurt light (probe p99.9 +59 ms, proven). `PINGSIL_MS=0` keeps the default; turn it off with `HS2_L500_PINGSIL=0` |
| `HS2_L493_SAFEMOVE`, `HS2_L493_SAFEMOVE_MS` (l493, rel69r-rc15p5) | on (`=0` off) / 30000 | both (the writing side of a light connection) | a hard b449 move without a kept copy is held up to 30 s so it does not cause a one-copy reset (lab: resets after a move 46 -> 2, light unchanged); the b449 log line also carries a log-only bp / net split of the no-target cases. `SAFEMOVE_MS=0` keeps the default |
| `HS2_L502_TOMB`, `HS2_L502_TOMBCOUNT` (l502, rel69r-rc15p5) | on (`=0` off; independent of the other keys) / off | Kharej (exit) | the exit keeps the id of a connection it ended as a tombstone for 30-60 s; a late creating sub (first / hedge / rescue join) for that id gets an RST instead of dialing the destination again and repeating the request (bug since rel69r-rc15p4: ~3 % of lab light probes reached the destination twice; lab: duplicates 210 -> 0 in 6 pairs, light / calls n.s.). TOMBCOUNT (lab) keeps the tombstones but only counts the late subs (no RST). Log: `l502 tomb (HS2_L502_TOMB=true): kept=.. late-creating-subs=.. refused=..` |
| `HS2_L502_EARLY`, `HS2_L502_REPLAY`, `HS2_L502_EARLY_MS`, `HS2_L502_RD_MS` (l502 / l504, rel69r-rc15p6) | on / on (`=0` off) / 350 / 250 | Iran (edge) | EARLY: a new light connection that has received nothing 350 ms after its newest sub opened, with every sub's link read-silent for 250 ms and in TCP retransmit, opens one sub at once with the hedge role on a link that read recently (needs `HS2_L499_FIRSTRESCUE`); REPLAY keeps the early buffer up to 1.5 s past its window while nothing was received, so that sub carries the request from byte 0. With FIRSTBYTE: one rescue per connection. Log: `l502 early (HS2_L502_EARLY_MS=350 RD_MS=250): checked=.. opens=..` |
| `HS2_L501_FIRSTBYTE`, `HS2_L501_MS`, `HS2_L501_WIN_MS` (l501 / l504, rel69r-rc15p6) | on (`=0` off; `HS2_L501_MS=0` or `HS2_L501_WIN_MS=0` also off) / 400 / 800 | both (Kharej holds the replay window) | a light connection with no response byte 400 ms after it opened gets one rescue sub with the hedge role on a link without unanswered writes (not a slow / policed one); the early (replay) buffer stays open 800 ms on both sides. Log: `l501 firstbyte: on, after 400ms, early window 800ms` at start, `l501 firstbyte: opens .. slow-avoided .. no-fast ..`. Lab (a quarter of the links blackholed, a quarter policed to 16 kb/s, 10 ABBA pairs): light p99.9 -2556 ms, max -2710 ms, samples > 1 s -4.8 a run (proven), p50 / p90 / p99 and CPU n.s. |
| `HS2_L507_HEDGE`, `HS2_L507_EVERY_MS` (l507 / p7pre, rel69r-rc15p7) | on (`=0` off) / 1000 | Iran (edge) | a call whose live subs all ride one Iran IP that looks bad (a link of its subs is marked low by PINGSIL or an LB cut, or all >= 2 live subs are dark / data-dark / stalled) opens one hedge sub on another Iran IP. Log (minute line): `l507 hedge same .. sus .. opened .. busy .. picked .. nocand ..`. Lab (10 ABBA pairs): crowd p99 -0.0 [-5,+5] ms, calls and probes n.s.; earlier 12-pair call-on-one-IP series: call max -181 ms (proven) |
| `HS2_L505_JRNARROW`, `HS2_L505_JRCAP` (l505, lab) | off (`=1` on) / 64 | Kharej (exit) | join resend narrowed to the chunks a silent sub may have lost; lab: resent chunks -72 % but light probe p99 +132 ms (6 / 6 pairs), so it stays off |
| `HS2_L508_V6SHARE` (l508, rel69r-rc15p7) | on (`=0` off) | the dialing side of the LB config (Kharej); no wire change | LB path weights per Iran address instead of local % x remote %: each Iran address keeps its configured share, split among the Kharej addresses of its family by their weights. A v6-only Iran address with one v6 Kharej partner gets the same base share as an IPv4 Iran address with two (production config: ~6 % -> ~12 %); auto2 factors and caps act on it as on any path (a lossy v6 path is still cut). Absolute path weights use a fixed-point scale of 1000 (larger numbers than before); ratios within one family are unchanged. Lab (v6 path better, 6 pairs): v6 share 16 -> 29 %, crowd p50 116 -> 79 ms |
| `HS2_L509_CUTIDLE_S` (l509, rel69r-rc15p7) | 30 (`=0` off; 1..600 s) | Iran (edge) | the idle reclaim of a link drained by an LB cut waits this long, so idle connections on a briefly cut Iran IP are not lost (lab, 12 s cut, full load: idle connections lost 26.8 -> 0, nothing worse). The minute `mem:` line also carries `rt rss=..MB heapinuse=..MB heapidle_unrel=..MB goroutines=..` (always on, log only). Log: `l509 cutidle 30s held ..` |
| `HS2_L511_IDLEMOVE`, `HS2_L511_PER_SEC`, `HS2_L511_SIL_MS` (l511, rel69r-rc15p7) | on (`=0` off) / 500 / 3000 | Iran (edge) | an idle lite connection whose subs all sit on links silent >= 3 s (a write unanswered, nothing read) gets a fresh sub on a live link, outside the copy budget, and that sub becomes primary (at most 500 opens a second per process, one per connection per 5 s), so idle connections survive an IP outage longer than the CUTIDLE grace (lab, 30 s cut, 7 pairs: idle connections lost 16.8 -> 0.14; 1500 idle connections: 515 -> 0, CPU +0.14 core in the burst). Log: `l511 idlemove sil 3s opens .. done .. failed .. refused ..` |
| `HS2_L512_SAMEPATH`, `HS2_L512_FRESH_MS` (l512, rel69r-rc15p8) | on (`=0` off) / 300 (50..2000) | both | darkcall's switch, b342's fast switch and xs261's rx-silent ask may pick a sub on the same path as the dark primary when that sub's link is demonstrably live (a per-link failure, not an IP-wide one); cs194 still prefers another path. Log: `l512 samepath ok .. skip ..` in the `mconn rescue` line. Lab (20 pairs): crowd p99 +0.3 ms, no regression |
| `HS2_L512_ALLDARK`, `HS2_L512_LIVEOPEN` (l512, lab) | off (`=1` on) | Iran (edge) | a call whose live subs are all dark opens a fresh sub / openers take only a demonstrably live link; lab: no gain, so they stay off |
| `HS2_L508_RETIRESAFE`, `HS2_L508_RETIRESAFE_MS` (l508g / l508h, rel69r-rc15p8) | on (`=0` off) / 3000 | both | a link is closed by the LB rebalance (Kharej) or as a retired pool link (Iran) only once its last user sub ended >= 3 s ago and its socket has nothing unsent / unacknowledged, so the last bytes of a just-ended sub are not dropped. Log: `l508g retiresafe (on=.. quiet=..): lb retires ok=.. risky young=.. inflight=.. held=..` (Kharej), `l508h retiresafe pool ..` (Iran). Lab (6 vs 6 runs): no measurable cost; retired Iran links close ~8 s later |
| `HS2_L508_HEDGEFAST` (l508f, rel69r-rc15p8) | on (`=0` off) | Iran (edge) | a light connection's hedge sub goes to the path with the lowest base RTT (median TCP min_rtt per path at each steer tick; never a cut or lowered path) when its first sub's path is > 25 % and > 20 ms slower; no free link there: the plain pick. Log: `l508f hedgefast: hedge on best path=.. (first already best .., not slower .., no link .., no view ..)`. Lab (unequal paths): probe mean -8..-14 ms, p50 122 -> 100 ms |
| `HS2_L514_H8ADAPT`, `HS2_L514_H8ADAPT_MAX_MS` (l514, rel69r-rc15p8) | on (`=0` off) / 40 | Kharej (exit) | HEDGE8's wait for a hedge sub = `HS2_LITE_HEDGE8_MS` (8; 20 before rel69r-rc15p9) + max(0, median min_rtt of the links not on the hedge's path - the hedge path's), capped; equal paths stay at `HS2_LITE_HEDGE8_MS`. Log: `l514 h8adapt: waits base=.. longer=.. (capped .., mean extra .. ms) unknown=..`. Lab: unequal paths keep HEDGEFAST's gain with made / swaps 454 -> 30; equal paths p99 98.3 vs 99.0 ms |
| `HS2_L517_CALLDIV` (l517 / p8c, rel69r-rc15p8) | on (`=0` off) | Iran (edge) | every extra light sub of a connection (call pair sub, b455 hedge, raw upgrade, l507 hedge, rescues) is placed first on a link whose Iran IP AND Kharej IP no live sub of the connection rides, then off its Iran IP only, then as before (no wire change). Log: `l517 div marks .. both .. iran .. fall .. none ..` in the `mconn call` line. Lab, one Iran IP cut for 30 s (12 pairs): runs with a call stalled > 1 s 5/12 -> 0/12, ~97 % of the placements on another Iran and Kharej IP, fallback 0; everyday multi-IP faults (6 pairs): no light / call / failure regression |
| `HS2_L513_UPGDIAG` (l513, rel69r-rc15p8) | on (`=0` off) | both | log / counters only: why a handshake sub's death was refused, the kept handshake time, burst seconds (>= 3 deaths in 1 s per link key); new names in the `b449j_upgsafe` status block. Log: `l513 upgdiag ..` (bounded) |
| `HS2_L528_RSTFLUSH` (l528, rel69r-rc15p9) | on (`=0` off) | Kharej (exit) | an exit connection ended with an RST (destination reset, lost copy, gap) no longer has its RST-pending subs closed by the end-of-connection sweep (b322Died) before their writer sends the RST record; they close after it (at most 1 s). rel69r-rc15p8 lost that race about half the time and Iran logged a destination reset as `every sub died`. No wire change (works with an rel69r-rc15p8 Iran). Log: `rstkeep=N` on the `b322:` mem line. Lab (destination resetting ~20 connections/s): Iran `every sub died` 690 -> 0, `reset by peer` 493 -> 1178; user outcome unchanged (100 % reset). l528 also files the exit's `tun_lost` from a sub EOF after both FINs (Iran already ended clean) as `tun_finrace` in the `l527 rstcause` line (counter only) |
| `HS2_L508_RETIRESAFE_MAX_MS` (l530, rel69r-rc15p9) | 30000 (`=0` no bound) | both | bounds the RETIRESAFE "inflight" hold: an empty link whose socket keeps unsent / unacknowledged bytes (stuck-but-alive or very lossy path; only keepalive / control bytes are left) is closed anyway once it has been empty this long, so a retire can never be held forever; counted as `capped=` on the `l508g retiresafe` / `l508h retiresafe pool` lines |
| `HS2_L526_LITEFAST` (l526, rel69r-rc15p9) | on since rel69r-rc15p9a (`=0` off) | Iran (edge) | a light connection's first sub moves from a clearly slower path (HEDGEFAST's test: > 25 % and 20 ms) to the fastest path, up to a share of new connections min(0.75, 2x that path's link share); equal paths: no move. Log: `l526 litefast`. Lab (unequal paths): calls mean 107 -> 77 ms, probe mean -6 ms, but probe p99 +5..+7 ms, so it ships off |
| `HS2_L529_SLOWH8`, `HS2_L529_SLOWH8_MS` (l529, rel69r-rc15p9) | on since rel69r-rc15p9a (`=0` off) / 2 | Kharej (exit) | HEDGE8's wait for a hedge sub on a clearly slow path (another path's median min_rtt lower by > 20 ms and 25 %) is cut to `HS2_L529_SLOWH8_MS`: with LITEFAST the first sub rides the fast path, and when it has not arrived by the time the slow hedge does, its request was lost. Log: `l529 slowh8` |
| `HS2_L525_TRACE`, `HS2_L525_TRACE_PORT` (l525, lab) | off (`=1` on) / 2090 | both | lab only: wall-clock time of each stage of the first request / response (accept, first sub, write, hedge8 wait, receive) for the connections of one user port, one log line per side; no behaviour change; leave off in production |
| `HS2_L522_SPARECAP`, `HS2_L522_SPARECAP_PCT` (l522, rel69r-rc15p9) | **on** since rel69r-rc15p10 (l534; `=0` off) / 25 since rel69r-rc15p10 (0..100; was 0) | Kharej (exit) | the b331 sparepath spare (`addSparePast`, past the slot cap) is not dialed while the pool's slots (live + links the edge holds retiring + pending) are above the edge's target (+ `HS2_L522_SPARECAP_PCT` percent). Counter: `l522 sparecap pct N refused N` on the darkcall line; the always-on nocand census adds ` · l522 nocand alone .. sameip ..` to the same line |
| `HS2_L523_V6LOG` (l523, rel69r-rc15p9) | on (`=0` off) | both (LB only) | log / status only: status block `v6share` (per Iran address and per family: configured `target_pct` vs actual `users_pct` / `links_pct` / edge `new_pct`) and a line `l523 v6share (HS2_L508_V6SHARE on=...)` at most every 60 s, only when the rounded figures change. The `mem:` line also carries ` · l517 div marks/both/iran/fall/none` and the status file `l517_calldiv` (HS2_L517_CALLDIV totals) always while that key is on |
| `HS2_L523_UPGFAST` (l523, rel69r-rc15p9) | off (`=1` on) | Iran (edge; no wire change) | a raw-upgrade handshake sub that the exit FINs with nothing sent while its link lives (the exit's attach of a join to an ending / closing connection) ends the connection at once with `mconn: upgsafe: peer has no conn` instead of up to 3 more UPGRADE tries; such deaths are counted (`b449j_upgsafe` `l523_seen`, with the key `l523_noconn`) and logged (`l523 upgfast ...`, at most 1/s) with the key off too |
| `HS2_L532_TTFB`, `HS2_L532_PORT` (l532, rel69r-rc15p10) | on (`=0` off) / 0 (every port) | Iran | log only, no wire change: per user connection the time from the accept to its first response byte, in lock-free log histograms; one line a minute `l532 ttfb 60s n=N \| full p50/p90/p99/p999/max \| req (first Write -> first byte) \| open (accept -> first sub) \| v4 / v6 / first / hedge / capw: n and p50/p90/p99 \| heavy N` (ms); `HS2_L532_PORT` (lab) counts one forward port only |
| `HS2_L536_AVOIDSET` (l536, rel69r-rc15p10) | on (`=0` off) | both | no wire change: a link pick's avoid / skip list with >= 16 entries is indexed in a map once per pick (same `==` semantics, same result); shorter lists keep the plain scan; l536 lab1 storm (4000 light connections reopened within 1 s, 500 links): pick queue 21 s -> 69 ms, light probe p99 941 -> 175 ms |
| `HS2_L539_SKIPFAST` (l539, rel69r-rc15p11) | **on** (`=0` off) | Iran | no wire change: `pickSkip` (l480 FIRSTPICK, l499 WAITSKIP, b449h OPENSKIP) runs the same scan under the pool's read lock with the fast path's CAS placement (as `HS2_LM_FASTPICK`; lost races fall back to the write lock); `l480SilentLinks` indexes its skip list; status line `l539: fast= retry= fallback=` |
| `HS2_L542_SESSWAKE` (l542, rel69r-rc15p11) | **on** (`=0` off) | both | no wire change: a smux session error wakes each stream on its own channel, so `Stream.waitRead` no longer serialises on the session's shared channels; lab1 storm 3 vs 3: Iran lock wait 272-337 s -> 34-45 s, probe equal or better, CPU neutral; l545 16k connections: Iran lock 1494-2495 -> 442-598 s (with SKIPFAST) |
| `HS2_SMUX_SENDBATCH` (lk179 / l548, rel69r-rc15p11) | **1** (`=0` off, `=<n>` bytes) | both | queued smux frames of a link go out in one write (no waiting); l548 lab1 16k connections 3 vs 3: write syscalls Iran -14 %, exit -24 %, steady probe p99 and p999 better, storm recovery p99 4.5-4.7 vs 4.9-5.8 s; 4k neutral |
| `HS2_L537_IDLEHOLD`, `HS2_L549_LIVEOPEN`, `HS2_L537_LASTSUB` / `HS2_L540_LASTOPEN`, `HS2_L550_HSPOOL` (l537..l550, rel69r-rc15p11) | **on** (`=0` off) | Iran | heavy rescue: keep the last outside sub of a heavy connection alive and never leave a connection with 0 live subs (lab3 8 pairs: b449 stuck 146 -> 42, stuck-to-the-end 1 -> 0; probe, call and CPU equal) |
| `HS2_L540_DUPPRIM`, `HS2_L550_IDLELAST`, `HS2_L550_ZEROLIVE` (l540..l550) | off (`=1` on) | see CHANGELOG | in the build, off by default; DUPPRIM moves the risk to a cut primary (l550) and stays off |
| `HS2_L543_HEAVYKEEP` (l543 / l553, rel69r-rc15p12) | **on** (`=0` off) | sender (both) | no wire change: a heavy connection's rescue ring keeps `HS2_L543_KEEP_MB` (6) of sent bytes, charged to a global budget (`HS2_L543_BUDGET_MB`); lab heavy cuts 6 -> 0 in two series, latency / CPU equal, Iran RSS ~+89 MB |
| `HS2_L553_KEEPADAPT` (l553 / l554, rel69r-rc15p12) | **on** (`=0` off) | sender (both) | needs HEAVYKEEP: the ring cap grows up to `HS2_L553_KEEP_MAX_MB` (16) while under half the global budget is spent; ring-cap kind (darkcall covered=false) 2 -> 0 in 9 pairs |
| `HS2_L554_MOVEQ` (l554 / l556, rel69r-rc15p12) | **on** (`=0` off) | sender (both) | a b449 hard move of a stuck primary gives its queued chunks to a fresh sub on another link (no reset, no SAFEMOVE hold when covered); r12B kind 5 -> 0 in 10 runs |
| `HS2_L560_IDLEKEEP`, `HS2_L560_KEEP_S` (rc15p15, l560) | **on** since rc15p15 (`=0` off) / 600 | Iran | no wire change: an idle light connection keeps its good second sub instead of the close (10 s idle) / rejoin (1 s later) cycle; closed after KEEP_S (+ up to 25 %, by connection id), when its link retires, is lowered, dark or of an old generation, when only this sub is idle, at a ZDU drain, or at the first bytes while the duplication budget is capped (not for calls); lab1, 7000 idle conns: slot waits 16630 -> 151 a minute, Iran CPU 161 % -> 127 %; line every 30 s `l560: second sub asked idle live · capped looks · idle closes · keep on kept budget-closed` |
| `HS2_L568_CUTLOOP` (rc15p16, l568) | **on** since rc15p16 (`=0` off) | Iran | no wire change: ends the rescue-cut loop. With most Iran IPs cut, every free unmarked link sits on the primary's Iran IP, which l517 CALLDIV leaves out, so each replacement of a given-up copy landed on a cut link again. With the key a light connection's copy on a cut link is held (the good copy is its primary) until a link neither lowered nor cut, off both IPs of the good copy, would take the replacement. It is given up earlier when the connection sends one copy a chunk, when its link is retiring or draining (spread over 40 s; replaced once), or while the duplication budget is capped and the connection has moved bytes for 10 s (a 16th of them a second; calls never). No copy is closed while the good one's link is silent or was in the last 10 s. IDLEKEEP keeps idle copies on cut links. Counters at the end of the `lb rescue cut:` line, `joins peak/s` on the `l560:` line |
| `HS2_L562_RAWUP` (rc15p18, l562 / l569) | **on** since rc15p18 (`=0` off) | both | no wire change: connections caught by a cut in the raw -> records upgrade live on. Iran: no answer to UPGRADE within 20 srtt of the raw sub's link (1-4 s, 1.5 s without a srtt) sends the same UPGRADE again on a fresh sub over a link heard lately, once more after twice that; a raw sub that ends first makes the reader wait for the answer (at most the upgsafe wait), and the connection goes on when every raw byte had arrived. Kharej: the raw first sub's death before UPACK ends the handshake, not the connection. Over two live subs the extra one (dark, cut, lowered, then newest) is closed after 10 s, past IDLEKEEP and CUTLOOP; only until the connection is first down to two after the handshake, later third subs (replacements) are left alone. Counters `l562 rawup on kept refused reply wait ask whole short early askno extra` in the `darkcall` log line |
| `HS2_L574_CALLFREEZE` (l574, l575) | off (`=1` on) | both | no wire change: a call whose links all die at once does not freeze until the outage ends. It may open again with up to 5 live subs (3 opens per silence, 1 s apart, ahead of the pick queue; a second one while the first is pending 1 s), a sub TCP_INFO shows dark counts as dark even when its link's buffer was full, and the chunks kept on silent or dark subs are resent on the sub that joins (Iran) or takes over (both sides). Five seconds after the last such open, with two good subs, the extra ones are closed. The receiver drops what it has by offset. Log: `mconn l574 callfreeze`. Off until heavy is measured with more pairs. |
| `HS2_L574_PARTS` (l575, lab only) | 15 | both | which halves of `HS2_L574_CALLFREEZE` run: 1 the opens, 2 the resend at a join, 4 the resend at a switch, 8 the close of extra subs |
| `HS2_L577_TOMBRECHECK` (l577) | **on** since rc15p18 (`=0` off) | Kharej (exit; no wire change) | the tombstone look of `HS2_L502_TOMB` is repeated under the lock that registers a new connection, so a late first/hedge/rescue sub whose connection was made, answered and removed after the first look no longer repeats the request at the destination. A first or hedge sub refused there is closed without an RST (the reply is on its way on the other sub). A connection that died without a byte either way does not refuse. Log, at 1, 2, 4, ... then each 256th: `l577 tombrecheck: late creating subs refused at reserve=..` |
| `HS2_L573_NEWRESCUE` (l573, l577, l578) | **on** since rc15p18 (`=0` off) | Iran (no wire change) | a raw connection that got no byte within 300 ms while its link is silent goes through RESCUE at once, rescues leave the whole Iran IP they come from, and a new first sub avoids a path that stalled just now. A sub on a cut path is kept while the good one brought nothing (l578: at most `HS2_L578_KEEPCUT_MS`, 1000; 0 = no bound) or while the good one's link is silent |
| `HS2_L576_OPENMOVE` (l576) | off (`=1` on) | Iran (no wire change) | a join that waits on a link gone silent is given up and opened on a link heard lately, at most twice |
| `HS2_L579_LIVEDIV` (l579) | off (`=1` on) | Iran (no wire change) | an open that wants a link heard lately does not leave out the Iran IPs of the connection's live subs when only those still answer; without it the open can hang on a dark link |
| `HS2_L578_UPGRESCUE` (l578) | off (`=1` on) | Iran (no wire change) | a raw connection with nothing received and a silent link takes RESCUE at its raw tick instead of the upgrade: the exit may never have heard of it, and then every join of the upgrade is reset after 5 s |
| `HS2_L580_CALLSOON`, `HS2_L580_MS` (l580) | **on** since rc15p18 (`=0` off) / 500 | Iran (no wire change) | a call whose upgrade the duplication budget refused rides one raw sub; it takes RESCUE when that sub's link read nothing for the larger of `HS2_L580_MS` and 3 x srtt (1.5 s at most) with a write of the call pending, while a link of another Iran IP was heard in the last 250 ms. Under the rate bound of `HS2_L573_NEWRESCUE`. Log: `l580 callsoon: calls watched ..` |
| `HS2_L585_RRGAP` (l585) | **on** since rc15p18 (`=0` off) | Iran (no wire change) | a darkcall rescue that is refused (an open is already on its way) is not tried again for 3 s, but no longer holds the switch to a sound sub for those 3 s: only a real switch or rescue does. Log: `l585 rrgap true refused .. freed switches ..` |
| `HS2_L578_SWITCHALL` (l578) | **on** since rc15p18 (`=0` off) | both (no wire change; the writing side of a call) | when a call moves off a dark sub, every chunk the old sub still holds is also put on the new sub. Without it the range to resend is worked out from the head of the queue, which earlier resends may have reordered: one chunk can stay behind and the call waits for it until the dark link dies (~20 s) |
| `HS2_L592_GOSIGNAL` (rc15p19, l592) | **on** since rc15p19 (`=0` off; only with `HS2_ZDU=1`) | both sides (kindInfo ext bit 21; an older peer skips it) | a new Kharej process says "held" on its links until GO; Iran keeps every new connection on the old process until then. Before, with most paths cut, a share of new connections went to a process that served nobody and gave up after 20 s. |
| `HS2_L592_CUTCHECK` (rc15p19, l592) | **on** since rc15p19 (`=0` off; only with `HS2_ZDU=1`) | either side, no wire change | a hand-off is refused at once (`handover refused: links: ...`, the old process serves) when over half of the Kharej path weight is cut or fewer usable links are alive than the new process needs. `HS2_L592_FORCE=1` in UNIT.next skips the check. `HS2_L592_HELD_MS` (3000): a new Kharej with an older Iran gives up when a user was held this long. |
| `HS2_L592_SURPLUS` (rc15p19, l592) | **on** since rc15p19 (`=0` off; only with `HS2_ZDU=1`) | either side, no wire change | an Iran hand-off right after the Kharej one: a Kharej that already holds more links than the boost asks for still dials the new Iran process (it got 0 links in 20 s before). |
| `HS2_L587_IDLECLOSE` (rc15p19, l587) | **on** since rc15p19 (`=0` off) | both sides (kindInfo ext bit 20, a flag in the stats record; an older peer sees neither) | the exit's LB rebalance asks Iran before it closes an idle link: Iran takes the link out of its picks and says yes, or no when a user is on it. Iran: a new raw connection (`HS2_L587_AGE_MS`, 2000) with nothing received whose link ended is sent again on another link at once. Log: `l587 idleclose: exit asked ..` |
| `HS2_L591_STALLFAST` (rc15p19, l591) | **on** since rc15p19 (`=0` off) | the side that places user connections (Iran; no wire change) | a path that `HS2_B399_STALLPICK` cleared within the last 60 s is marked again at once, not after 3 s of silence, when the evidence is wide: at least 6 links and 60 % of the path's links read until just now and have writes unanswered, or 8 links and 50 % on every path of the same Iran IP together. A few silent links still wait the 3 s, so loss does not make marks flap. Without it one short mark in the last minute made a real dark cost 3.4 s instead of 0.4 s. Log: `b399 stallpick: path .. stalled .. l591 fast N` |
| `HS2_L591_NEVERREAD` (rc15p19, l591) | **on** since rc15p19 (`=0` off) | Iran (no wire change; needs `HS2_L573_NEWRESCUE`) | a new connection does not start on a link that has read nothing yet while another link has. A link that joined just before its path went dark looked idle, took every new connection, and none of them could be rescued because the exit's info had not come over it. When only such links are left, it still leaves a stalled path. Log: `l573 newrescue: .. moved off a link that never read N` |
| `HS2_L590_JOINWAIT` (rc15p19, l590) | **on** since rc15p19 (`=0` off) | Iran (no wire change) | a join or hedge that waits on a silent link is given up after max(300 ms, 3 x srtt) and opened on a link heard lately (another Iran IP first), at most twice, under the rate bound of l576. A hedge is given up only before its header, so no destination is dialled twice. Log: `l590 joinwait true pre .. same .. linger ..` |
| `HS2_L590_ONEIP` (rc15p19, l590) | **on** since rc15p19 (`=0` off; `=2` lab: give up only) | Iran (no wire change) | with no live link of another Iran IP a rescue takes another link read within 200 ms (another exit IP first, else the same path); with none it is given up at once and the connection's next open is free. Log: `oneip .. placed .. exit-ip .. none ..` |
| `HS2_L589_CALLHEARD` (l589) | off (`=1` on) | Iran (no wire change) | `HS2_L580_CALLSOON` leaves a link alone while the kernel still gets packets on it (TCP_INFO last ack under 300 ms or 2 x srtt old): its reader waits for a lost segment, the link is not dark. After 1.5 s without a read the rescue goes anyway. Log: `l580 callsoon: .. held while packets still come ..` |
| `HS2_L584_CLOSEHOLE` (rc15p19, l584) | **on** since rc15p19 (`=0` off) | each side alone (no wire change) | a sub given up with CLOSE-REQ leaves no byte on one copy only: chunks only that sub had go on a live sub at the give-up, and the first sub that joins within 5 s gets, before anything else, the chunks that rode on a single sub since then (or whose every holder has been silent for 400 ms). Without it two give-ups in a row left a hole on a mute sub: a call was silent for 7.7 s on a healthy net (l583) |
| `HS2_L595_UPKEEP` (rc15p20, l595) | **on** since rc15p20 (`=0` off) | the sender of an upload (Iran; no wire change) | a light, non-call connection that sent more than 32 KB keeps what it wrote until the peer consumed it (at most 4 MB per connection; one budget for the process, `HS2_L595_BUDGET_MB`, unset: RAM/20 in 32-512 MB). A sub whose link is dark (nothing read for 1 s with a write waiting, and no TCP ACK for as long with segments in flight) gives those bytes to a live sub and is no longer the primary; with no live sub another one is opened. Without it a connection that opened with a hedge has no records ring, darkcall never looks at it, and its upload stands still after a path cut. Log, once a minute: `l595 upkeep` |
| `HS2_L596_IDLEDARK` (rc15p20, l596) | **on** since rc15p20 (`=0` off) | both sides, each its own sending direction; no wire change | the first message (or reply) after idle rides both subs again: l480's hold on the old sub was only looked at on a send, so it started anew after any idle time and left one copy on a sub that may be dark by then. A send that still leaves one copy puts the connection on a short watch list (at most 20000, 15 s); if that link reads nothing for max(300 ms, 3 x srtt), up to 16 KB go to a live sub too. Log: `l596 idledark .. stick N watch N visits N resent N` |
| `HS2_L599_JOINWATCH` (rc15p20, l599) | **on** since rc15p20 (`=0` off; needs `HS2_L596_IDLEDARK`) | both sides, each its own sending direction; no wire change | a sub that joins a light, non-call connection beside a link that has read nothing for 200 ms puts the connection on l596's watch list with every kept byte in scope. Without it a reply the exit wrote on two subs that both went dark was never sent again, although Iran had opened a live sub about 1 s later: the user waited 10 s and more after a cut of most paths. Bytes that `HS2_L595_UPKEEP` gave to a live sub are not sent twice. Log: `l599 joinwatch .. joins N` |
| `HS2_L598_SECONDSW` (rc15p20, l598) | **on** since rc15p20 (`=0` off) | both, each its own sending direction (no wire change) | a call whose last darkcall switch went to a sub that is itself dead (bytes in flight, no ack progress and nothing read for 1 s, whatever its RTO backoff) switches again to a sub read within 300 ms instead of waiting out the 3 s gap; at most 2 such switches per call in 10 s. Log: `l598 secondsw true sw .. nocand .. held ..` |
| `HS2_L612_CALLDARK` (rc15p23, l612) | on (`=0` off): lab, 5 cut pairs: calls silent for over 1 s 161 -> 45 of 300, over 2 s 1 -> 0; 2 healthy and 2 loss pairs unchanged | both sides, any mix of versions; no wire change | a call whose links all go dark at once. Iran: when a call has received nothing for `HS2_L612_MS` and the kernel shows, on every one of its links, bytes in flight and no ACK for as long, it opens a sub on a link that is being read now, without waiting for b449's 1 s; once more in the same silence if the new link is silent too. A paused user or a stopped process does not look like this. At the join Iran, like `HS2_RC15F_JOINRES` on the exit, puts the chunks of the silent subs on the new one (silence bar 250 ms on both sides). With three subs no chunk rides only on two unheard ones, and stranded chunks go to a sub that is being read (as `HS2_L608_FRESHTO`). Counters `l612 calldark .. looks/opens/second/held/busy/joins/chunks/pairs` on the darkcall log line |
| `HS2_L612_MS`, `HS2_L612_PER_SEC` (rc15p23, l612) | 350 / 500 | Iran | the silence that counts as dark, and the opens a second for the whole process (or one for each 20 open connections, if that is more); past it b449's open at 1 s stays |
| `HS2_L613_KEEPACK` (rc15p23, l613) | on (`=0` off): lab, 13 cut pairs, all l613 keys together: broken light connections 22 -> 4, idle messages without an answer 5 -> 0 | both sides, any mix of versions; no wire change; needs `HS2_MCONN_SUB_RESEND` | a kept chunk is dropped as delivered by the 1 s TCP look only up to what the link's last read can prove: while the kernel has bytes in flight, a chunk's age counts to that read, not to now (at least 500 ms). Before, a reply written 0.4 s after a cut was dropped 2 s later because the link's RTO, long after a delay jump, had not fired yet; the sub that joined then had nothing to carry. On a link that reads every few ms nothing changes. Counter `l613 keepack .. held N (B)` on the darkcall log line: looks at chunks the old rule would have dropped |
| `HS2_L613_WRPEND` (rc15p23, l613) | on (`=0` off): measured with `HS2_L613_KEEPACK` | both sides, any mix of versions; no wire change | a write that is stuck in a link (the dead link's socket buffer is full) counts as a write waiting for an answer, from its start or the link's last read. The link meter stamped a write only when it ended, so such a link looked idle and not silent, and no dark open (b449), path stall mark (b399), resend (l477, l596), idle move (l511) or rescue ever ran for its connections until the link died. The silence bars are the same |
| `HS2_L613_THIRD` (rc15p23, l613) | on (`=0` off): measured with `HS2_L613_KEEPACK` | both sides, any mix of versions; no wire change; needs `HS2_L596_IDLEDARK` | with three subs each chunk rides two of them. A sparse message (200 ms or more after the one before) puts the connection on l596's watch list, so that a message whose two subs both died goes to the third, once, under that list's rules and caps. A steady call is not touched. Counter `third .. watched N` |
| `HS2_L613_HCWATCH` (rc15p23, l613) | off (`=1` on): half-closed requests without an answer 96 -> 57 (8 cut pairs), but the p99 of answered requests was x1.66 and one healthy request at 4 % loss was broken by a needless rescue | Iran; no wire change; needs `HS2_L608_HCRESCUE` | the look at a half-closed raw request without an answer goes on for 5 s after its FIN (before, the first late read of the link or 1.5 s ended it), and an ack that came after the FIN no longer rules out a rescue once the link has bytes in flight and took no ack for 700 ms or 3 round trips. A request whose answer the exit had already written in full still ends with an RST. Counter `hcwatch .. looks N dark N` |
| `HS2_L620_KEEPANS` (rc15p24, l620) | off (`=1` on): with the three keys on and every light connection raw (second-copy budget closed), requests unanswered or broken in 5 cut pairs went 355 -> 7; connections that begin as records are not covered (first round: 124 -> 111). Off: with a healthy network the probe p99 was x1.09 (median of 4 blocks, limit x1.05; two runs with the keys off differ by x0.87 to x1.26). | exit; no wire change, no use without a rescue from Iran | when a half-closed raw connection ends cleanly, its whole answer (from byte 0, at most `HS2_L620_KEEP_KB`, default 64) stays next to the id's tombstone. A join for that id gets a stand-in connection that has no destination: it answers RESCUE with the kept bytes and a FIN, so the request never reaches the destination again. An answer goes after 3 s once the kernel took Iran's ack for it, after 10 s in any case, and oldest first over the total cap (`HS2_L620_KEEP_MB`, default RAM/128 within 16..128). Counters `l620 keepans .. kept/served/ghosts/proven/expired/evicted/big/idle/mem/peak` |
| `HS2_L620_SOFTHC` (rc15p24, l620) | off (`=1` on): measured together with `HS2_L620_KEEPANS` and `HS2_L613_HCWATCH` | Iran; no wire change; any exit version | a rescue of a half-closed raw request no longer cuts the raw stream first: RESCUE goes on a new join and the raw reader goes on until the answer comes. Refused or unanswered (asked again on another link after 0.7, 0.7 and 1.4 s; after at least 0.3 s when the join was closed without an answer; one round per connection): the request goes on as before instead of ending with a reset. While RESCUE is open, an end of the raw stream waits for its outcome. With `HS2_L613_HCWATCH` the link counts as dark after max(450 ms, 2 round trips) without a read or an ack while bytes are in flight. Counters `softhc .. start/done/refused/lost/heldend/early` |
| `HS2_L623_ONEMARK` (rc15p24, l623) | on (`=0` off): lab, 80 uploads opened right after a cold start of Iran and cut by their user's RST: seen by the target as a clean end 48 (rc15p23), 59 (rc15p24 candidate) -> 0 | both sides, both needed; no new frame (an empty data frame before the FIN, ignored by older versions) | a connection opened before the exit's first kindInfo answer rides one plain stream without half-close. Cut before either direction reached its end, it closed with a bare FIN. It now carries the "abandoned" mark, and the other side reads the mark in this mode too. Counter `l623: onemark=` on the mem line |
| `HS2_L623_ABORTRST` (rc15p24, l623) | on (`=0` off): lab, `systemctl stop` or `restart` of the exit during a drain, with the installer's `ExecStop=`: 20 uploads each time, clean ends 20 -> 0 | both sides, the old process of a ZDU hand-off; no wire change; needs `HS2_L618_DRAINRST` | when the new process dies during the drain the old one exits at once; unfinished streams now end with an RST |
| `HS2_L623_EXITFLUSH_MS` (rc15p24, l623) | 500 (`=0` off): lab, 240 users left at the exit's drain end, seen by the user as a clean end: rc15p23 199, rc15p24 candidate 27 and 41, with `HS2_L623_ONEMARK` alone 5, with both 0 of 480 | Kharej, the old process of a ZDU hand-off; no wire change; needs `HS2_L618_DRAINRST` | the old exit closed its links in the same moment as its last users, so their resets were sometimes never sent. It now waits this long once; the paced close starts that much earlier, the deadline is unchanged |
| `HS2_L618_RSTFLUSH` (rc15p24, l618) | on (`=0` off): lab, about 17 000 uploads cut by their user's RST under an A to A upgrade of both sides: seen by the target as a clean end 26 -> 0, connections the exit held for 25 s 236 -> 0 | Iran; no wire change | a user connection cut by an RST ends its tunnel connection with an RST record on each sub. Iran closed the subs' streams at the same moment, so the record was sometimes never written; the exit then saw bare stream ends, took them for dead links and kept the target's connection open for up to 25 s (`HS2_L597_HOLD_S`), and a target whose exit process was stopped in that time got a FIN. The streams with an RST under way are now left to their writer, which closes them after the record (at most 1 s). Counter `l618: rstkeep=` on the mem line |
| `HS2_L618_DRAINSOFT`, `HS2_L618_DRAINIDLE_S` (rc15p24, l618) | off (`=1` on), the clean ends of l618 (54 of 80) are fixed by `HS2_L623_ONEMARK` (30 of 60 -> 0 of 320); lab, 3 pairs with 6 980 users left at the deadline of an Iran hand-off: reconnects at the peak 5 722/5 618/4 398 -> 151/128/123 a second; p99 of calls on the new process in the last 15 s 107 and 122 -> 84 ms, after it 183 and 173 -> 84 ms (pairs 2 and 3); live heap at the end the same, the two processes together peak higher (942..1 328 -> 1 745..1 790 MB) because the new one fills before the old one leaves | Iran, the old process of a ZDU hand-off only; no wire change; needs `HS2_L603_STOPRST` | the drain deadline stays as it was, so do the memory of the two processes and the refusal of another hand-off meanwhile. In the last `DRAINIDLE_S` seconds before it (at most half of the drain) connections without a byte for 30 s close one by one, spread evenly, the longest idle first; one that moves a byte again is left alone. The rest closes spread over the last 15 s. Before, every user left at the deadline was cut in the same instant. Log line `l618 drainsoft: closed N idle connections before the end, M at the end` |
| `HS2_L618_DRAINRST` (rc15p24, l618) | on (`=0` off): lab, same pair: cut downloads handed to the user as a clean end 40 of 40 -> 0 | both sides, the old process of a ZDU hand-off only; no wire change; needs `HS2_L603_STOPRST` | the end of a drain follows the l603 stop rule: a user or target whose stream has not reached its real end gets an RST, not a FIN, so a cut transfer is not taken for a complete one. Log line `l618 drain end: l603 stop: ..` |
| `HS2_L619_UPHOLD` (rc15p24, l619) | on (`=0` off): lab, seven of eight addresses cut, 400 connections upgrading 0.4 to 0.95 s later, 4 pairs: broken 52 -> 0, new light connections broken beside them 38 -> 0, message p99 x0.97; start of a download and call, crowd and trickle p99 unchanged on a healthy network (3 pairs) and at 4 % loss (2 pairs) | Iran; no wire change; the rescue needs `HS2_L597_LONEDARK` and the exit's rescue | a raw connection is not upgraded over a link that may just have died. The UPGRADE boundary leaves every raw byte before it, both ways, on the first link, and RESCUE is refused from then on; an upgrade in the second after a cut, before the link counts as silent, so broke the connection. Now, if the kernel has bytes in flight on the link, the upgrade first waits for a fresh ACK (at once if one came in the last 20 ms; at most 150 to 400 ms). Without one it does not go: after 300 ms or 3 round trips without an ACK the connection is rescued instead (rate bound of `HS2_L573_NEWRESCUE`), else it stays raw and looks again every 100 ms, for 3 s at most. Counter `l619 uphold .. asked N waited N (N ms) held N rescued N expired N` |
| `HS2_L95_FALLFILL` (l95) | on (`=0` off); does nothing without `HS2_L95_DIRFALL` | both sides of a reverse tunnel, each for itself; no wire change | the links of a closed carrier hold their places in Kharej's pool for about 20 s (they may come back), and the spares dialed before the decision fill the rest of its cap with links in the dead direction: the other direction got no link, or one to three, until they timed out. Now Kharej dials one link beside each that stands, at most the path's share and 6 at a time, once the carrier has been closed for 4 s; these do not count for the cap, and nothing is closed for them. Iran lets them serve at once, tests the first one at once and lifts the path's "cut" with the clean result, not at its next look (each up to 2 s later) |
| `HS2_L95_WARMDIR` (l95) | off (`=1` on): measured with `dir` direct and a GRE carrier only | Kharej; no wire change | the warm plain link beside a carrier is dialed in the path's direction. Without it that link is always dialed in reverse; on a path set to direct both servers close it as one that runs the wrong way, and it is dialed again, every 2 s |
| `HS2_L97_HALFDEAD` (p97b) | on (`=0` off) | both sides, split links only (`hs2 lb dir ... split`); nothing else changes | a half of a split link can stop delivering for good. The side that sends on it sees it on its own socket: bytes out, two timeouts in a row, no ack at all for 1 s (4 round trips on a longer path), while another half of the path was heard. It then opens nothing new on the link, resends what was not acknowledged over other links, and tells the other side with a FIN on the connection it opened itself. That FIN goes on the other half, which still delivers. The link is replaced and closed 5 s later. Connections caught in the middle of their move from raw bytes to records are rescued too. A half that loses packets but still gets acks is never judged. Log: `one half of a link is dead`, counters `split halfdead` |
| `HS2_L102_UPGMOVE` (p102) | **off** (`=1` on) | both sides, every kind of link; announced in the extended capabilities | a connection whose link freezes while it passes from raw bytes to records (or is still raw) moves to another live link with what was not acknowledged, in about 1-2 s instead of ending 12-22 s later. Iran sees the frozen link on its own socket: bytes out, two timeouts in a row, no ack for 1 s or 4 round trips, while another link was heard. The link is not closed. A first link that dies at once (RST) in the upgrade is left the same way. An exit without it serves only the still-raw ones |
| `HS2_L103_HAND` (p103) | on (`=0` off) | each side for itself, paths on `dir` direct or split only | a zero-downtime upgrade with such a path. During the 45 s the new process is on trial the old Iran process kept connections parked, and a split link named on one of them never got its second half; the new Kharej process dialed the path in plain reverse until Iran parked there. Now the old process parks nothing once its listeners have moved (it goes on if the new one fails), and the new one reads the wishes of its predecessor (`*.dirs.json` in the run directory, at most 2 min old) and waits up to 15 s for Iran on those paths. Also after a restart of Kharej |
| `HS2_L103_FASTDIR` (p103) | on (`=0` off) | Kharej, paths on `dir` auto that run in plain reverse TCP | a reverse direction that dies is left after about 6 s. Data waits on the path's links and nothing was acknowledged on any of them for 2.5 s: then two transfers of 128 KB each way in reverse, at most 4 s, and one the other way when Iran takes it (`HS2_L95_DIRFALL=1`). The direction changes only if both failed and the links still stand. Before, only a failed dial changed it: 8 to 30 s. |
| `HS2_L109_RAWKEEP` (p109) | on (`=0` off); needs `HS2_L543_HEAVYKEEP` and `HS2_MCONN_RESCUE` | Kharej; no wire change | the ring of a raw download holds all that Iran has not read yet, so the download moves to another link when its own dies. Memory: at most 8 MB a connection and half of `HS2_L543_BUDGET_MB` in all; over that the last 128 KB as before. Counters `l109 rawkeep grown / refused` on the rescue line |
| `HS2_L105_TURNFILL` (p105) | on (`=0` off); needs `HS2_L95_FALLFILL` | each side for itself; no wire change | a path that is to run another way gets its links at once, beside those that are dead or busy. (1) `dir` auto that left a dead reverse direction: data comes over the new direction about 6 to 9 s after the cut; before, the dead links held the pool's places until about 23 s. (2) a path set to `split` while it is in use: Kharej dials its share of split links beside the busy ones within a few seconds, and Iran gives the old ones no new connection any more, one for each split link that arrived, all of them from four on. Nothing is closed: an old link ends with its users, so for a while the path has up to twice its links. Before, only an idle link was replaced, one every 2 s. On a tunnel with one path an old link that carries part of a striped download may still get new connections until that part ends. In the status on Iran `old_way` is the number of such links still taking new connections |
| split in an emergency (p105) | off, with `HS2_L95_DIRFALL` (`=1` on) | both sides; one optional field in the carrier block (`fall_split`) and one bit in the hello of Iran's parked connections, sent only to a Kharej that set the field: an older peer on either side is not affected | when no carrier is open and plain TCP gets through in neither direction, Kharej asks Iran to park for split on a connection that is already parked, and the path's new links are split ones. It ends with the carrier, or after three clean transfers in the set direction (at the earliest after 1 min; for a path set to `direct` with the carrier only). When no split link comes up in 30 s it is given up and tried again after 5 min |
| `HS2_L611_RECKEEP` (rc15p24, l611) | off (`=1` on): lab, 6 cut pairs: broken heavy downloads 52 -> 1, but call p99 +9 % on a healthy network, worse in 7 of 7 pairs, while downloads start | Kharej, the download's sender; no wire change; needs `HS2_L543_HEAVYKEEP` | a connection that opened hedged (records from byte 0, while the 5 % lite budget had room) never got the records ring that a raw-born one has, so a heavy download on it kept no copy of its bytes in flight and broke when its link was cut. With the key it gets the same ring, with the same per-connection cap and shared budget, once it has sent 256 KB and has more than 64 KB in flight; calls and light connections are left alone. Costs about 4.5 MB per such download. Log: `l611 reckeep .. kept N` |
| `HS2_L614_LATEKEEP`, `HS2_L614_LATE_MS` (rc15p24, l614) | on / 2000; no effect unless `HS2_L611_RECKEEP=1` | Kharej; no wire change | builds the `HS2_L611_RECKEEP` ring 2 to 4 s after the download became heavy and in one allocation. Lab: broken downloads 36 -> 0 in 4 cut pairs, but more broken light connections (18 -> 37), so RECKEEP stayed off. Again on rc15p23 (l619, `HS2_L613_*` on): broken downloads 43 -> 0 in 5 cut pairs, broken light connections 0 in both arms; but on a healthy network (5 rounds, two off arms) call p99 x1.07 and idle p99 x1.25 against a limit of x1.05. Pre-registered re-run with raw starts and 4000 idle connections (l619b, 8 blocks, two off arms): call x1.01, crowd x1.03, trickle x1.01, idle x1.00, but new-connection probe p99 x1.06 (limit x1.05), so it is still off (HOLD); broken downloads in 4 cut pairs 9 -> 0 |
| `HS2_L614_RSTWAIT` (rc15p24, l614) | off (`=1` on); unit tests only, no lab run | both sides; no wire change | the 3 s wait for a rescue-rst answer goes on, up to 8 s, for a connection that has sent over 256 KB while the asking link still gets ACKs |
| `HS2_L630_PPROFMARK` (rc15p25, l630) | on (`=0` off) | both | profiles without a restart: `touch /run/hs2/UNIT.pprof.on` (UNIT without `.service`) opens the `HS2_PPROF=unix` socket of the running process within 3 s, `rm` closes it; it closes by itself 15 min after the marker's mtime (touch again to renew; a first line such as `30m` sets another time, 1 h at most), so a forgotten marker never opens it again. Works after a ZDU hand-off, whose processes keep the environment they started with; during a drain the old and the new process each serve their own pid's socket. The marker must be a root-owned regular file, not group/other writable. Without it nothing is open: one lstat every 3 s. On every unix pprof socket `goroutine?debug=2` is refused (world stopped, 1.9 s in production), on this one `/debug/hs2heapdump` too. Not in the default table |
| `HS2_L627_KEEPREC` (rc15p25, l627) | on (`=0` off): in 4 cut blocks failed small requests went 164.5 (mean of two off runs) -> 90 of 18000, no limit broken with a healthy network (8 blocks) or 4 % loss (6 blocks) | exit; no wire change, any Iran version | a half-closed small request on a records connection: its whole answer (from byte 0, at most `HS2_L620_KEEP_KB`) stays in the `HS2_L620_KEEPANS` store (same cap and times) after the connection ended cleanly. A late first, hedge or join sub gets the kept answer and its FIN; the destination is not dialed again. Counters `l627 keeprec .. kept/served/sent/big/full/live` |
| `HS2_L627_ACKPROOF` (rc15p25, l627) | on (`=0`: every late sub gets the answer) | exit; only with `HS2_L627_KEEPREC` | the kept answer is sent again only when Iran is not known to have it: the kernel's acked bytes on the link that carried it have not reached the end of the answer and the link is closed, in repeated RTO, or 4 round trips (0.4 to 1 s) have passed since the connection ended; until then the late sub waits. Acked: the sub is closed as without the key. Counters `acked/waited/unmarked` |
| `HS2_L650_REPLYLIVE` (rc15p27, l650) | **on** (`=0` off) · exit; no wire change · before a reply goes out as a single copy, the primary sub moves from a link that has read nothing for 400 ms (with a write unanswered) to the sub the request came in on, if that link is alive. Before, an upload cut in the middle arrived whole and only its short reply was lost on the dead link. It stays put when earlier bytes may still be only on the dead link. Counters `l650 replylive looks/held/moves` |
| `HS2_L664_REPLYACK` (rc15p27, l664) | **on** (`=0` off) · exit; no wire change; needs `HS2_L650_REPLYLIVE` · the reply leaves a dark primary only when the kernel has every earlier byte of it acked (bytes written on the link since the sub's last write cover SIOCOUTQ), not when a second has passed. Counters `l664 replyack proven/guess-refused` |
| `HS2_L664_TXSTALL` (rc15p27, l664, l671, l683) | **on** since rc15p28 (`=0` off) · Iran; with `HS2_B399_STALLPICK` · a path is also stalled when at least two sampled links (up to 8 a path) have bytes unacked for 300 ms + srtt or in RTO and none of the sampled had ack progress for 300 ms, whatever the path still receives (Iran->Kharej dead, Kharej->Iran alive); since rc15p28 only when the path is dead one way (Iran keeps reading on it for srtt + 300 ms after a send and gets no ack), so a two-way or Kharej->Iran cut is left to the read-silence rules |
| `HS2_L664_TXMARK` (rc15p27, l664, l671, l683) | **on** since rc15p28 (`=0` off) · Iran; with `HS2_L664_TXSTALL=1` · the same verdict ages the links' last read for the per-connection guards (l596, l477, l478, cs226) |
| `HS2_L655_TXSTUCK` (rc15p27, l655) | **on** (`=0` off) · Iran (edge; no wire change) · after a cut heals some links hear again but send nothing for up to ~22 s (RTO ~22 s with backoff 0, taken from one late RTT sample); the receive-silence guards and `HS2_L488_FRESHBACK` count them healthy. One TCP_INFO read per link every 200 ms marks a link with unacked data, no ack progress and a long RTO. New placements rank it last, an open still at its SYN on it (the first sub too with `HS2_L627_FIRSTWAIT=1` or `HS2_L662_HEARDMARK=1`; since l662 this key no longer turns FIRSTWAIT on) is given up and repeated on a live link, and one that stays frozen for 2 s while it hears is replaced (at most 1/16 of the links at a time and per 10 s; no connection is closed). l659, 6 cut blocks: failed requests in the 10 s after the return 36 and 65 (two control arms) -> 3, probes 24 and 25 -> 0, but probes over 1 s during the cut x1.20, the reason for `HS2_L662_HEARDMARK`. A link back in service is not replaced again for 30 s (l671). Counters: `l655 txstuck` in the b458 log line |
| `HS2_L662_HEARDMARK` (rc15p27, l662) | **on** (`=0` off) · Iran (edge; no wire change); needs `HS2_L655_TXSTUCK` · the mark goes only to a link that has read something at least 300 ms after its acks stopped (the path is back, or only our direction is cut). During a cut reads and acks stop together and the receive-silence guards handle the link, so marking it only changed the placement of hundreds of opens. The first sub is moved off a marked link only, not off a merely silent one. Counter `heardmark … quiet N` in the l655 log part |
| `HS2_L663_PICKPRIO` (rc15p27, l663, l672) | **on** (`=0` off) · Iran (edge; no wire change) · during a cut (`HS2_L668_SIGN`) a rescue of a dark connection does not wait behind ordinary upgrades in the `HS2_B457_PICKCAP` queue: it has two slots of its own beside the shared ones, an ordinary upgrade does not join a queue of 64 or more (asked again every second, up to 256 for one refused before), and a queued upgrade whose connection goes dark leaves the queue so that the rescue can start. With a healthy network nothing changes. Counters `l663 pickprio lane/held/yield` |
| `HS2_L668_SIGN` (rc15p27, l668) | on (`=0`: `HS2_L663_PICKPRIO` and `HS2_L666_EARLYLANE` act all the time) · Iran (edge; no wire change) · the sign of a cut: at least 3 links and 1/20 of the live links without an answer for 400 ms with TCP in retransmit backoff (or marked by `HS2_L655_TXSTUCK`), looked at every 100 ms; it holds for 5 s after the last such look. Log: `l668: cut sign on/off` |
| `HS2_L666_EARLYLANE` (rc15p27, l666) | **on** (`=0` off) · Iran (edge; no wire change); needs `HS2_L663_PICKPRIO` · a rescue of a connection that has received nothing yet (l499, l501, l502; hedge role) no longer is dropped when both `HS2_B457_PICKCAP` slots are taken (`HS2_RC15_HEDGE_NOWAIT`): it takes a shared slot or PICKPRIO's rescue lane, whichever frees first, waiting at most 500 ms (at most 256 waiters; none while a ZDU drain runs). Ordinary hedges are still skipped. Counters: `l666 earlylane` in the b458 log line |
| `HS2_L669_EXITORPHAN`, `HS2_L669_HOLD_S` (rc15p27, l669, l670) | on (`=0` off) / 180 · exit; no wire change · a connection whose last sub closed cleanly while the other end never came back had no timer: it, its target socket and its goroutines could stay until the process ended. Now it waits `HS2_L669_HOLD_S` seconds for a join (longer than the latest join Iran can still make) and then ends with an error. Counters `l669 exitorphan armed/ended` |
| `HS2_L676_TXDARK` (rc15p27, l676) | on (`=0` off) · exit; no wire change · a link whose sending side alone is dead (unacked data, no progress in `bytes_acked`) still reads from Iran, so the exit took it for alive and kept replies on it for about 10 s. It now counts as dark at the exit too, so its connections are rescued on a live link. Lab, exit->Iran cut: broken light connections 403:425 -> 0 in 8 of 8 blocks; p99 of the crowd class rises about 14 % during such a cut |
| `HS2_L677_BADREC` (rc15p27, l677) | on (`=0` off) · Iran; no wire change · when the join of a records rescue went silent and its replacement was still opening (or had failed to open), a valid answer on the first join was taken for a protocol error and ended the connection ("mconn: bad record"; 45 idle connections in two seconds in one lab upgrade). Now the bytes the exit lacks are resent on that join at once, the replacement goes on, and if it fails the first join carries the connection. The same answer twice is ignored. An answer nobody asked for, an impossible range or a different second answer still ends the connection. Counters `l677 badrec taken/settled/ignored/short/bad` |
| `HS2_L637_HCWAKE` (rc15p26, l637) | off (`=1` on): lab, 8 cut pairs: half-closed small requests that timed out 98 -> 51 and all failed small requests 184 -> 133 of 36000; 4 healthy pairs without a broken limit. Off because the cut p99 of the light probe was x1.131 (limit x1.10; pairs x0.36 to x4.43) | Iran; no wire change, any exit version | a half-closed request on a light connection that has received nothing yet keeps looking for up to 8 s (every 300 ms, after 8 looks every second); before, its manager had no timer left and slept until the links died, about 20 s. When every sub's link is dark it opens one more under b449's and l478's own rules and caps; when only the sub that carries the request is silent the connection goes on l596's watch list and the bytes go once to the live sub beside it. The destination is not dialed again (first-or-join role, tombstone, kept answer). Counters `l637 hcwake .. conns/looks/opens/watch/over` |
| `HS2_L641_FIRSTJOIN` (rc15p26, l641) | off (`=1` on): lab, 8 cut blocks: requests of the kind it is for that were lost 4 and 6 (two control arms) -> 0, but all failed small requests 202 against a control mean of 180 of 36000, so held | Iran; no wire change; needs `HS2_ZDU=1` on both sides; turn it on only with `HS2_L641_TOMBLONG` on the exit | the replacement sub of l511 and l597 on a connection that has received nothing goes as first-or-join (l499) instead of a plain join, which an exit that never saw the connection reset after 5 s. Only when the connection is pinned to one exit instance, and only to an exit that has the l502 and l577 tombstones, so no order of arrival dials the destination twice. Counters `l641 firstjoin .. marked/known/unpinned/old` |
| `HS2_L641_TOMBLONG` (rc15p26, l641) | on (`=0` off): l652: with the way back squeezed to 300 kbit/s for 52 s, requests that reached the target twice 58 and 86 (rc15p25) -> 0; l642: no cost seen in one 365 s run (exit RSS 0.996, CPU 1.001) | Kharej (exit; needs `HS2_L502_TOMB`); no wire change | an ended connection's tombstone lives 170 to 340 s instead of 30 to 60 s. A dark link can live up to 160 s on the exit (two windows of the quiet-idle session watchdog), and a first or hedge sub that arrived over it after the tombstone was gone opened the destination again (l638: one probe of 130068 reached it twice). Cost: 47 to 76 bytes per ended connection; at most 2^20 ids per generation (two live), a full generation is dropped early but never before 30 s (`full` in the l641 log part) |
| `HS2_L607_LEND` (rc15p22, l607, l609) | on (`=0` off) | both sides, the receiving end of a link; no wire change | a link's full receive bucket (8 MB for all its streams) no longer stops the link and every light user on it: it borrows 4 MB at a time (at most 64 MB per link) from one budget, `HS2_L607_LEND_MB` (unset: RAM/20 in 32-512 MB), and gives it back when the users have read. While half of the budget (or of a link's share) is out, the wedge guard resets the users that took nothing for 6 s on links with a loan, as it does on a stopped link. Log: `l607 lend of N MB: loans N refused N now N MB, link waits N (N ms) peak N MB, guard looks N` |
| `HS2_L609_SLOWWIN` (rc15p22, l609) | on (`=0` off) | both sides, the receiving end of a link; no wire change; needs `HS2_SMUX_AUTOWIN` | once a link's bucket is half full, a stream with 256 KB or more unread gets a window of half a second of its user's reading (at least 256 KB) and not 2 MB; the window doubles back as soon as the user keeps up. A link whose users read is not touched. Log: `l609 slowwin .. caps N lifts N now N` |
| `HS2_L609_UPDKEEP` (rc15p22, l609) | on (`=0` off) | both sides, the receiving end; no wire change; needs `HS2_SMUX_AUTOWIN` | a window update that the read deadline cut (an upgrade or a rescue wakes the raw reader with a deadline in the past) goes out again with the newest state. Without it the peer may never learn that its bytes were read: the download stood until b449 ended its sub after 30 s. Log: `l609 updkeep .. N` |
| `HS2_L608_FRESHTO` (rc15p22, l608) | off (`=1` on): lab, 4 cut pairs: resends onto a dead sub 288 -> 2, but calls silent for over 1 s 129 -> 128 | both, each its own sending direction; no wire change | the live sub that takes a call's stranded chunks (`HS2_B270_TXRES`, `HS2_CS223_DARKRESEND`) must have been read in the last 300 ms when another sub was: a slow link that was cut carries no DARK flag until 3 x srtt of silence, and the chunks went there while a healthy sub waited (l600: 2.27 s of silence in a call). If no sub was read that recently, the choice is the old one. When the target changes in mid-outage, what only the old target had been given is offered to the new one too. Counters `l608 freshto .. moved/noalt/again` on the darkcall log line |
| `HS2_L608_HCRESCUE` (rc15p22, l608) | on (`=0` off): lab, 12 dark pairs: half-closed requests unanswered after 15 s 272 -> 38; trickle p99 in the last 8 pairs, median x0.92 | both (Iran also needs `HS2_L597_LONEDARK`); no wire change | a raw connection whose user has half-closed (a request ended with shutdown) may leave a dark link through RESCUE; it used to stay until the link came back or died (about 20 s). Iran sends the FIN again as a record after the resend; the exit serves a RESCUE that follows Iran's FIN. Only when the kernel heard no ACK on that link since the FIN and another Iran IP is heard: a request the exit has answered and closed is refused there, so the rescue ends it with a reset. Counters `hcrescue .. hc/fin/served/cutfin` |
| `HS2_L606_LATESUB` (rc15p22, l606) | on (`=0` off) | Kharej (exit; needs `HS2_L502_TOMB`); no wire change | a late sub of a small request no longer costs the user the answer. The tombstone of `HS2_L502_TOMB` answered every late first/hedge sub with an RST record, and Iran ends the whole connection on the first RST it reads. Now: the connection answered and closed cleanly: the late first, hedge or join sub is only closed for 3 s after that end (the RST could overtake the answer on the other sub; later the RST comes, so a user whose answer sits on a dark link does not wait for that link to die); it died without a byte either way (a hedge sub that came with its header only): the late first or hedge sub, which has the request, makes the connection anew (a first sub that meets the dead connection before it is removed waits for that, at most 2 s; one that meets it held for a rescue joins without the rescue question, which an older Iran could only answer with a reset). A reset by the destination, subs that died after data, and the rescue roles get the RST as before. Counters `l606 latesub .. quiet/join/old/again/wait/held` on the darkcall log line |
| `HS2_L606_HEDGEFIN` (rc15p22, l606) | on (`=0` off) | Iran; no wire change | a hedge sub whose opening ends after the user's half-close is no longer thrown away (the exit saw a header and a close, dialed the destination for nothing and refused the real request): it joins, gets the replay and, if that covers every byte, the FIN too, so the request also survives a loss on the first link. Counters `hedgefin .. fin/hole` |
| `HS2_L597_LINKDEAD` (rc15p21, l597) | on (`=0` off) | both sides; no wire change, an older peer keeps its old behaviour | the death of a connection's last link no longer ends it. Records connections without a ring (hedged first sub) build one from their unconsumed chunks at that moment and use the rr156 rescue; raw connections go through RESCUE; the exit holds up to 25 s (`HS2_L597_HOLD_S`, at most 20000 connections) because its link dies up to 20 s before Iran's; idle re-joins queue at 1000/s or 1/13 of the open connections. A smux stream ended by its session no longer reads as the peer's FIN |
| `HS2_L597_SESSERR` (rc15p21, l597) | on (value of `HS2_L597_LINKDEAD` unless set; `=0` off) | both sides; no wire change | a stream ended by its link's death (not by the peer's FIN) reads as an error, never as a clean end: user and destination get an RST, not a FIN, on partial data. A link's timeout or FIN is reported as a final link error, never as the reader's own deadline; the peer's "abandoned" mark on a raw first sub counts as a cut also while a rescue is switching it |
| `HS2_L597_HCWAIT` (rc15p21, l597) | on (`=0` off) | both sides, each its own half-close; no wire change | a user that ends its request (shutdown) while its connection is opening another sub (an upgrade or a rescue) no longer gets a clean end without the answer: the half-close waits for the opening, at most 10 s, then goes out as the raw stream's FIN or as a FIN record. Off: the relay closes both directions at once, the destination gets an RST (hc213; in rc15p20 too) |
| `HS2_L597_LONEDARK` (rc15p21, l597) | on (`=0` off) | Iran; no wire change | a message on a connection's only sub whose link is dark leaves on another link after `max(300 ms, 3 x srtt)` instead of 2 to 4 s or never: raw through RESCUE (also when the write itself blocks behind the dead link's full socket), records with a second sub; only while another Iran IP is heard and the kernel got no ACK on this link, under l573's rate bound |
| `HS2_L603_STOPRST` (rc15p21, l603) | on (`=0` off) | both sides, no wire change | on SIGTERM or SIGINT every user and target socket whose stream has not reached its real end is closed with an RST; before, the exiting process closed it with a FIN and a cut transfer looked complete. A socket that got its end keeps the FIN. Hand-off and drain end do not pass here. Log at the stop: `l603 stop: N sockets ... RST, N complete ones with FIN` |
| `HS2_L603_WATCHCAP` (rc15p21, l603) | RAM/64 KiB within 20000..200000 (`=N` sets it, `=0` the old 20000) | both sides | the most connections on l596's watch list (about 110 bytes each). Above 20000 members the list is walked beside the darkcall loop by up to 4 workers, every member still once a tick. Log: `l596 idledark .. (now N, cap N, full N, skip N)` |
| `HS2_L603_CUTFIRST` (rc15p21, l603) | on (`=0` off; only with `HS2_ZDU=1`) | either side | when the peer check fails while paths are cut, the refusal names the cut (`handover refused: links: ...`) and UNIT.peers gets ` cut: why`: hs2-zdu-upgrade.sh then refuses at once instead of waiting 15 s for peers. Without a cut the one 15 s wait is as before. |
| `HS2_L559_PROBE`, `HS2_L559_PROBE_MS`, `HS2_L559_RESPONDER` (l559, rel69r-rc15p14) | **on** / 2000 / **on** (`=0` off) | Iran / Iran / Kharej | log only, no frame change: Iran sends one tiny light connection every 2 s through the real user path (pick, open, hedge, exit dial) to a responder inside the exit hs2 (127.0.0.1, port tag 65535, only without an own route for it; the exit announces ext bit 19 `capExtL559Probe`, Iran probes only toward it); probes ride only links whose own peer has the bit; one line a minute `l559 probe 60s n ok fail skip nobit rej p50/p90/p99/max \| <200 <500 <1s <3s %` = the tunnel's own light-user latency, no app or target in it. The `l532 ttfb` line also gets `idle` (accept -> first app Write, the client's own wait) and `req<200/<500/<1s/<3s` shares |
| `HS2_L546_DUPRATE` (l546, rel69r-rc15p13) | **on** (`=0` off) | sender (both) | no wire change: a dup window that ends long counts as quiet (dup back on) only if the writer was really idle (its previous Write returned >= the heavy window before); a busy writer above the dup rate keeps dup off, so its chunks are not left on a single second sub; rc15p12 lab 8 pairs: heavy cuts 2 -> 0, latency / CPU equal, Iran RSS ~+83 MB; counter `held` |
| `HS2_L557_DIVSKIP` (l557, rel69r-rc15p13) | **on** (`=0` off) | Iran | no wire change: `l517Pick` skips a CALLDIV placement whose widened avoid list (counted under the same lock) covers every link of the pool (it could only return "no link"), so the chosen link is the same; 500-link pick 1.01 -> 0.24 ms; `mem:` line ` · l557 divskip both N iran N` |
| `HS2_L552_SRCSPREAD` (l552, rel69r-rc15p13) | **16** sources (`=0` off, `=1` = 16, `=N` 2-254) | Kharej (exit) | no wire change: a dial to a loopback IPv4 target (the panel on this server, 127.0.0.1:port) goes out from 127.0.0.1..127.0.0.N in turn, with IP_BIND_ADDRESS_NO_PORT (connect() picks the port by the 4-tuple); in a storm connect() no longer walks the ports held by ESTABLISHED / TIME_WAIT connections to the same target, and the cap per panel port becomes N x the ephemeral range; EADDRNOTAVAIL moves on to the next source; counter `obs_exit_spread`. Cost: the panel sees up to N source IPs (a per-user IP limit would count them); lab1 l552 16k storm with the production port range: connect 40 % -> 2 % of the exit's storm CPU, storm recovery p99 6.9 -> 2.5 s |
| `HS2_L493_DUPHOLD`, `HS2_L493_JOINFRESH`, `HS2_L493_JOINTGT`, `HS2_L493_SLOWPRI`, `HS2_L493_RXSTALL`, `HS2_L493_XS`, `HS2_L493_XS_DARK`, `HS2_L493_HARD_MS`, `HS2_L497_FRESHPICK` (l493 / l497, lab) | off / 0 | both | experiments kept in the tree, not release settings (DUPHOLD + SAFEMOVE: burst p90 +652 ms; FRESHPICK rejected) |
| `HS2_B340_CUTCLEAR` (b340, rel69p-rc2) | on (`=0` off) | both | the report carries a per-path OK bit (3 clean raw readings in a row while cut); the steering side keeps such a path lowered but no longer cut-marked, so rescue-cut stops dropping copies on a recovered path |
| `HS2_B405_CMSPREAD` (b405, lab) | off (`=1` on) | Iran (edge) | callmove target spread: a move picks among eligible paths within 0.05 % loss of the best (still `cmDelta` under the source and inside the b338 damper), fewest moves in the last 2 s first; a path that took 2 moves in 2 s is no target; none left: no move this tick (`spread-held` in the callmove log line). sk402: same-tick moves herded onto one path |
| `HS2_B336_CALLMOVE` lab hook `HS2_B338_CM_HOLD_MS` (lab) | unset | Iran (edge) | a move is not released before it is this old (lab only; not in the table) |
| `HS2_B331_SPAREPATH` (b331/b336, rel69p) | on (`=0` off) | both | the exit dials one spare (past its slot cap, never past max_links) for a recovered PATH that is >= 2 links under its share of the edge's serving links and whose Iran IP is also under the edge's target (1/path/30 s, 6/min, not for a path whose factor was < 0.95 in the last minute); the edge sends per-path serving counts and per-IP targets as an optional advert block (advert ver 3, block magic 0xB3 ver 2; old peers skip it, an old edge sends none and the exit keeps the old behaviour) and takes an arriving link as serving when its path is under its share. Logs `sparepath` |
| `HS2_B336_CALLMOVE` (b336, rel69p-rc3) | on (`=0` off) | Iran (edge) | a call whose lossiest copy rides a path >= 0.15 % (smoothed) worse than the best eligible path no other copy rides, for 10 s, opens one fresh sub there and gives the old copy up through the close handshake once the fresh sub read data (1/call/30 s, 20/min; never with a rescue pending). Logs `lb callmove:` |
| `HS2_CALLPATH_LOG` (cp331, lab) | off (`=1` on) | Iran (edge) | log a call's sub paths/links on each placement change (and CALLMOVE start/done/give-up lines); log only |
| `HS2_B335_FASTLOWER` (b335-b337, lab) | off (`=1` on) | both | fast lower of a lossy Iran IP for new connections from per-IP resend and stall evidence (edge: weight x 0.05; Kharej: the IP's uncut paths to the floor target); lifted after calm windows; flap guard after 2 lowers in 10 min. Not in the default table; `HS2_B336_FL_STALL=0` turns the stall evidence off, `HS2_B336_FL_DEBUG=1` logs evidence (lab) |
| `HS2_B337_FL_LOGONLY` (b337) | off (`=1` on) | both | runs the fast-lower detector alone and logs `lb fastlower: IP X WOULD be lowered (log only)` / would-be lift lines; nothing acts on it (wins over `HS2_B335_FASTLOWER=1`). Not in the default table |
| `HS2_B337_UNCUT_DEBUG` (b337, lab) | off (`=1` on) | Kharej (exit) | one `lb uncutdbg:` line per judge reading (at most every 4 s) for every path not cut: segs, raw resent %, ewma, target and why nothing happened. Not in the default table |
| `HS2_UL257_STUCK` (ul257, rel69j) | on (`=0` off) | Iran (edge) | a raw upload whose writer sat blocked in its first sub's Write for >= 60 % of a full 1 s sample, under 30 Mbit/s, after >= 1 MB, opens its second stripe sub at once instead of waiting for 4 good samples (a sample that moved nothing counts as an upload); app-limited flows never block, so light users never trigger it; logs "ul257 stuck raw upload" |
| `HS2_ALLOW_UNVERIFIED` (sec370, also install.sh) | off (`=1` on) | both | `hs2 tunnel renew --upgrade-from BIN` checks BIN's sha256 against `--sha256 HEX` or `BIN.sha256` beside it **before** anything runs (`BIN.sha256` counts only when BIN and it are root-owned regular files in a directory that is not group/world-writable; otherwise pass `--sha256`) (BIN itself is never executed; the verified copy is staged and runs `version`). A mismatch is always refused; with no expected hash the upgrade is refused unless this key is `1` (prints the full sha256). Not in the default table |
| `HS2_PPROF` (sec370 adds `unix`) | off | both | `unix` / `unix:/abs/path`: profiles on a 0600 root-only unix socket (default `/run/hs2/pprof-<pid>.sock`, dir created 0700; a stale socket is replaced, any other file is not); `127.0.0.1:PORT`: loopback TCP as before (labs). Anything else is refused. Not in the default table |
| `HS2_PPROF_CMDLINE` (sec370) | off (`=1` on) | both | puts `/debug/pprof/cmdline` back on the pprof listener (removed by default: it is not needed for profiling). Not in the default table |
| `HS2_HEAPDUMP_DIR` (sec370) | `/var/lib/hs2/heap` | both | where `/debug/hs2heapdump` (with `HS2_MEM_OBJS`) writes `hs2heap-<pid>-<ns>.dump/.labels`: on disk, not the `/run` tmpfs (a big heap could fill it); dir created 0700 (the default dir is re-tightened to 0700), partial files removed on error, refused when the filesystem has less free space than the heap, files 0600 with O_EXCL (was a fixed world-readable `/tmp/hs2heap-<pid>` path). The dump holds key material: delete it after use. Not in the default table |
| `HS2_RUN_SHARED` (sec370) | off (`=1` on) | both | keeps the old world-readable `/run/hs2` status files and 24 h stats file (0644 in a 0755 dir) for a local non-root reader; by default they are 0600 in a 0700 dir, like the configs. Set it for the tunnel units and the stats timer; a daemon or stats run with it leaves the marker `/run/hs2/run-shared`, and the installer / `hs2 doctor --perms` then leave `/run/hs2` and `/var/lib/hs2/stats-*.json` alone (so `--perms-fix` never fights the unit's setting). Not in the default table |
| `HS2_KEEP_PERMS` (sec370, install.sh) | off (`=1` on) | both | `bash install.sh upgrade` no longer tightens existing files (`fix_perms`: `/etc/hs2`, `/var/lib/hs2`, `/run/hs2` → dirs 0700, files owner-only; symlinks and the ACME webroot untouched). `hs2 doctor --perms` lists loose files, `--perms-fix` fixes them; the deep doctor offers it as a numbered fix. Not in the default table |

**New connections avoid a silent path (STALLPICK, rel69r, on).** When one
path (an Iran IP and Kharej IP pair) suddenly stops answering, the load
balancer needs a few seconds of evidence before it cuts it. Until rel69q, new
user connections opened in those seconds could still be placed on that path
and hang. Now, when no link of a path has read anything for 300 ms
(`HS2_B399_STALL_MS`) while at least two of its links wait for answers, and
another path is healthy, new connections use that path's links last. Nothing
is closed or moved, existing users are not touched, and if every path is
silent nothing changes. It only acts on a path that was up and reading in the
last 10 s (no marks at start-up). Lab: failed opens during a reconnect wave
fell by about 97 %, with call quality within the noise. `HS2_B399_STALLPICK=0`
turns it off. Log lines `b399 stallpick: path P stalled` / `clear after`.

**Rescue: what it covers and its limits.** `HS2_MCONN_RESCUE` saves a
*light* connection (web, API, IM, calls) whose path goes silent for 1.5 s
(`HS2_MCONN_RESCUE_MS`): the edge opens a rescue join on a good path and
both sides resend, from a bounded per-connection ring, what the other did not
get. Heavy striped streams are covered by `HS2_MCONN_STRIPE_KEEPSTALL`
instead. Two kinds: **raw** (a lite connection still in raw mode, ring
128 KB) and **records** (`HS2_MCONN_RESCUE_REC`, ring 32 KB up to 3 s of the
connection's rate, at most 1 MB). Limits, by design:
- **once per connection**: a connection is rescued at most once; a second
  outage on the same long-lived connection is not rescued (it ends as
  before);
- **one retry**: under `HS2_MCONN_RESCUE_RETRY` (edge) a rescue join lost
  before its answer is replaced **once** on another path; with
  `HS2_MCONN_RESCUE_IDEM` (rel67b) the exit answers the repeated RESCUE
  again instead of resetting, and the edge skips a raw retry no records ring
  could serve;
- **the ring must cover the gap**: when more was written since the cut than
  the ring holds (a fast writer, a long silence, or a budget at its cap), the
  rescue is answered NAK / `nocover` and the connection is reset — the user
  sees a reset, never wrong or missing bytes;
- **rare duplicate request**: when the exit had already finished and
  forgotten a connection whose answer the edge never saw, the rescue join
  opens it afresh (role 4) and the request bytes reach the target a second
  time (a repeated POST is possible: at-least-once in this corner case). It
  needs a path to die exactly between the target's answer and its arrival.

What to watch: the service log prints, whenever they change,
`mconn rescue:` (started / acked / served, `nocover`, `failed`, `lostjoin`,
`refused`, `nak`), `mconn rescue-rec:` (the same for records rings, plus
`big` / `call` KB, `bigno`, `shrunk`), `mconn rescue145:` (`retry`,
`retryfail`, `retrysilent`, ring caps) and `mconn rescue169:` (`repeat`,
`lateans`, `noring`, `overread`, `fresh`). Rising `nocover` / `failed` /
`refused` mean resets users saw; `big` near the cap with `bigno` growing
means the budget is too small (raise `HS2_MCONN_RESCUE_REC_BIGMB`).

**A cut connection ends with a reset, not a clean close (rel66b, rel67b).**
When the tunnel loses part of a connection's data (every sub died, a rescue
that could not cover, a relay error), the program at the other end now gets a
TCP reset (RST) instead of a FIN, so a truncated upload or download is never
taken as complete: the exit resets the target (fx168, rel66b), the edge
resets the user (fx170, rel67b), and a link's EOF in smux reads as `io.ErrUnexpectedEOF`, not as
the stream's end. The live status file (`/run/hs2/<config>.status.json`) counts
them since start (rel67b): `mconn_target_rst`
(exit targets of a multi-link connection), `mconn_user_rst` (edge users of
one) and `stream_rst` (either end of the one-stream path). A steady trickle
follows path outages; a jump without one is worth a look. Known gap: a
*target's* own reset on the one-stream path and on a raw lite connection
still reaches the user as a FIN (smux has no reset frame; needs a protocol
change).

`HS2_LB_CALL_LATE` (since 8.12): a call whose copy on one path runs >= 100 ms
and twice behind its copy on another (socket srtt, 1 s) gets a fresh sub off
that path and no more copies on the late one, which is then given up: call
p99 after a path degrades -29% (c) and -69% (k), never fired on equal/steady
paths; `=0` turns it off.

The queue controller (since qctl63): each side measures the queue its own
links build on the path (TCP_INFO, each tick) and, only while a heavy flow
keeps that queue big, caps this server's egress on that path a little under
the rate it gets (a tc shaper that exists only while the cap does), so light
users are not stuck behind the heavy one's queue. Lab (8 uploads, n=13 per
arm): call p99 -34%, game p99 -11%, crowd/call/game p50 -5/-20/-14%, heavy
-2%; no change in 1 upload, 1 or 8 downloads (where it does not cap) or idle
(`docs/reality-architecture.md` 11.16). It is local to the server (no wire
change), so it works against any peer version. Off: `HS2_QUEUE_CTL_UP=0`
(Iran) and/or `HS2_QUEUE_CTL=0` (kharej). Since rel69a `HS2_QUEUE_CTL_UP`,
`HS2_QUEUE_CTL_FAST` and `HS2_QUEUE_CTL_KEEP` are defaults too (CHANGELOG rel69a). Since rel69e
the shaper sits on the last mq child (`HS2_QUEUE_CTL_SHAPER=mqchild`, CHANGELOG rel69e-pre).

The start window (since 8.13, branch start42): after a start the kharej dials
its first pool through a start gate (`HS2_START_DIAL`, 32 at a time, 10-35 ms
apart, the first 4 s only, again after an outage at most once a minute), so
the pool is up ~2.5 s after the first link instead of ~10 s; on Iran a new
connection leaves the start hold after 300 ms for the link that moved the
fewest bytes under 2x the fair share (`HS2_REFILL_WAIT_MS=300`,
`HS2_REFILL_WAIT_BYTES=1`), and the hold stays on at least 5 s. Lab: crowd p99
of the first 5 s 1419 -> 157 ms, whole-run ping / call / heavy equal, busiest
link 72 -> 64. Off: `HS2_START_DIAL=0` (kharej), `HS2_REFILL_WAIT_MS=0` (Iran).

Not on by default: `HS2_MCONN_STRIPE_JUMP_MS` (no measurable gain), `HS2_LB_EVAC`
(light-user evacuation off cut paths: no measurable gain in the lab, see
`docs/reality-architecture.md` 8.5), `HS2_LB_FAST_VERDICT` (floor a path at
its first clearly bad reading: no measurable gain, the plain rule already does
it, 8.6), `HS2_LB_CALL_RESCUE` (a call whose subs are all on a lowered path gets a fresh sub off it and gives the lowered ones up: k call p99 529 -> 211 ms, but c not better, 204 vs 355, the path's verdict comes ~7 s after the cut, 8.10; with its stuck-call trigger `HS2_LB_CALL_STUCK`, on under it, a call all on one path whose sockets are in loss recovery or backlog for 500 ms moves at once: it ended the one stuck c run in ~2 s and fired 0 times on equal/steady paths, but c by median is still not better, 212 vs 196 ms, n=9, 8.11), `HS2_LB_RESCUE_RAW` (the rescue also for raw single-sub connections when the duplication budget binds, which the default budget did not in the lab; call p99 not yet proven unchanged, 8.8, 8.9) and every
key not in this table. The side is the config's `mode`: `dial` = Iran (edge),
`listen` = kharej (exit). Every default-on key works against an older peer
(new behaviour is announced by a capability bit or carried in a field older
builds already parse), so either server may be upgraded first.

### Optional DPI hardening keys (environment)

On reverse `l3mtcp`, `HS2_QUIET_IDLE`, `HS2_TLS_RESUME`, `HS2_AUTH_PAD` and
`HS2_COVER_NGINX` are **on by default** on both servers (see *Production
defaults* above); turn one off with `=0`. On other carriers they are off
unless set in the service's environment (e.g. a systemd drop-in with
`Environment=HS2_QUIET_IDLE=1`). With all of them off the tunnel's bytes on
the wire are exactly as before.

- `HS2_QUIET_IDLE=1` — idle links (no users) are nearly silent like a
  browser's idle connection: TCP keepalive 45 s, one control ping/pong every
  20–40 s, the rest only if nothing else went. Links with users keep today's
  cadence and dead-link detection. Goes quiet only towards a peer that runs it
  too.
- `HS2_TLS_RESUME=1` — links resume TLS sessions with single-use tickets (as
  Chrome does) instead of a full handshake each time. The tunnel auth stays
  bound to each connection, so a ticket or a recorded auth is useless on
  another connection.
- `HS2_AUTH_PAD=1` — the first exchange inside TLS is sized like an HTTP
  request and a response with a body. Wire compatible with older peers.
- `HS2_UTLS_HELLO=auto|133|131|120` — which Chrome ClientHello to send
  (default: the link carrier's Chrome 133, the newest in the bundled uTLS;
  the reality carrier's Chrome 120). Unset it to roll back.
- `HS2_COVER_NGINX=1` — see above.

### Throughput and load-balancing keys (environment)

These keys came out of a field-tuning round on a busy multi-IP tunnel
(reverse `l3mtcp`, ~12k users, ~80 ms RTT, 0.5–1.5 % path loss). Each was
A/B-tested in a production-like lab (≥ 6 interleaved runs with a crowd of
light users) and then measured in production; a key was kept only if light
users (web, calls, games, ping) got no slower. On reverse `l3mtcp` they are
**on by default** with the values and sides below (except
`HS2_MCONN_STRIPE_JUMP_MS`); turn one off with `=0`, or all of them with
`HS2_DEFAULTS=legacy`. On other carriers they stay off unless set.

**Window (smux) — single-connection speed.** The receive window of a stream
used to be a fixed 2 MiB, which caps one connection at ~200 Mbit/s at 80 ms.

- `HS2_SMUX_AUTOWIN=1`, `HS2_SMUX_AUTOWIN_REL=1`, `HS2_SMUX_AUTOWIN_SHARE_MB=32`
  — on **both** servers. The window of a heavy stream grows on the side that
  *receives* the data (kharej for uploads, Iran for downloads) while probes
  show no queue, and shrinks at once when a queue or a light user on the same
  link appears. All grown windows share a 32 MiB budget. Production: upload
  on one connection 155 → ~1300 Mbit/s, upload on 8 connections 1.2 → 2–3
  Gbit/s, light users unchanged.
- `HS2_STRIPE_AW_SOLO=1` — **Iran** only. A connection that striping has not
  spread over several links keeps the adaptive window (it used to be pinned at
  2 MiB). Production: download on one connection ~190 → ~550 Mbit/s.
- `HS2_STRIPE_AW_HEAVY=2` — **Iran** only. Every sub-stream of a stripeable
  connection (the primary and the stripes) keeps the adaptive window from the
  start, with the normal light-neighbour rule. Lab: download on one connection
  +43 % (16 runs, no light-user cost); production at peak hour: 126–174 →
  744–1090 Mbit/s. (`=1` adds a strict neighbour cap — rejected, no gain.)
- `HS2_MCONN_STRIPE_JUMP_MS=1500` — kharej. Harmless; no measurable gain in
  production. Kept for parity with the lab.
- `HS2_STRIPE_HEAVY_FLOOR_MB=4`, `HS2_STRIPE_HEAVY_FLOOR_GATE=2` — **Iran**
  only (dl79). Once a download proves heavy its sub windows never go under
  4 MiB, while its own probes show no queue; 2 queued probes in a row drop
  the floor (0.5–8 s hold). Lab: single download +53 %, d8 +51 %, crowd
  p99 within noise.

**How the adaptive window (autowin) behaves.** smux's window is the most a
sender may have unread at the receiver; at 80 ms a fixed 2 MiB caps one
connection at ~200 Mbit/s. With `HS2_SMUX_AUTOWIN` the *receiving* side
sizes each heavy stream's window on its own:
- **grows** while the stream's probes show no standing queue (the path is
  not yet full), in steps, up to what the budget allows;
- **shrinks at once** (`HS2_SMUX_AUTOWIN_REL`) when probes show a queue or a
  light user starts receiving on the same link, so a download never builds
  a queue that games, calls or web pages wait behind;
- **shares one budget**: all grown windows of the process together stay
  under `HS2_SMUX_AUTOWIN_SHARE_MB` (32 MiB); a stream past the base window
  takes from it and gives it back when it shrinks or ends. This bounds the
  memory heavy users can pin (the receiver must be able to buffer a whole
  window per stream); 16 trades single-download speed for less queueing,
  64 is the experimental `max-throughput` preset;
- the Iran-side keys (`HS2_STRIPE_AW_SOLO`, `HS2_STRIPE_AW_HEAVY`, the heavy
  floor) only choose *which* streams use it and how low it may fall.

Every window change goes to the sender as a window update (UPD). Since rel66
(aw163) the updates are numbered and sent in order, and the sender ignores an
update older than the last one it took: before, a shrink's update could
overtake a newer one, the sender's limit went backwards and a heavy stream
could stall for good with healthy links (no watchdog saw it). Each dropped
stale update is counted in the live status file
(`/run/hs2/<config>.status.json`, read by `hs2 status`) as `obs_smux_stale_upd`; a non-zero
value is a stream that would have hung before the fix, not an error.
rel66b (fx168) also lets a reader blocked on that update lock give up at its
deadline or close. Either half (receiver ordering, sender guard) alone
prevents the stall, so one rel66+ side already protects both directions;
the counter grows only on a rel66+ sender.

**Load balancing (lb auto2, several IPs).**

- `HS2_LB_FAST_RECOVER=1` — both servers. A path whose raw loss stays under
  the bar for 3 readings in a row has its smoothed loss reset, and its first
  recovery hold is 10 s instead of 30 s. Lab: links on a recovered IP 22 → 38.
- `HS2_LB_START_GRACE_S=20` — both servers. No whole-IP cut in the first 20 s
  after start (a restart's own loss is nobody's fault). A restart no longer
  cuts paths.
- `HS2_LB_FILL_PCT=25` and `HS2_LB_SPARE_PER_ROUND=3` — kharej (the side that
  dials). Retiring links on a path that lost its share no longer block new
  links on the healthy paths (slots may go up to target + 25 %), and a
  rebalance round may ask for up to 3 spares instead of 1. Lab: healthy paths
  reach 90 % of their target in ~150 s (before: never within the run);
  production: under-filled paths 14/20 → 19–20/20 in 10 min.
- `HS2_LB_REC_CONFIRM=1` — kharej. While a path is cut, one bad reading from a
  tiny sample (a cut path keeps only ~2 links) no longer restarts its recovery
  clock: that takes 2 bad readings in a row, or one with ≥ 5000 segments.
  A path that is really still bad stays cut. Production: a cut path that took
  45 min to come back now returns in 30–80 s once its loss is gone.
  (`HS2_LB_REC_DEBUG=1` logs every reading of a cut path.)
- `HS2_LB_REC_RAMP` — both sides, **on by default** (`0` = old rule). A cut
  path that recovers climbs back to full weight in steps all the way (+0.15 a
  reading, +0.30 when the reading is clean; a path cut 2+ times within
  `HS2_LB_FLAP_WIN_S` climbs ≥0.07 a reading, ~65 s to full). Before, the
  climb ended with a jump from ~0.55 to 1.00 the moment the path's verdict
  turned "ok".
- `HS2_LB_LOWER_EVID` — both sides, **on by default** (`0` = old rule). A
  healthy path is not lowered on noise: the judge counts loss above 0.3 % and
  queue above 20 ms only, and a path at "ok" is lowered on its second reading
  in a row under the bar (at once when the reading's loss is ≥ 2 %).
- `HS2_LB_CALL_STUCK_GAP_STRICT` — Iran, **on by default** since wj178 (`0` =
  old rule). A call's receive gap triggers the stuck-call move only with
  evidence on its path (a socket in loss recovery / backlog, or a lowered
  link): a pause between talk spurts no longer opens a fresh sub and gives up
  the call's subs.
- `HS2_LB_FLAP_PEN=1` — kharej (the side whose judge decides; on by default
  since build `rel29`). A *flapping* path — one local→remote IP pair that
  reads clean while cut and breaks again as soon as its users return — is
  kept out for a long time instead of being let back every few minutes. A
  pair with ≥ 4 **relative** cuts (lossy and clearly worse than the best
  path) within 60 min is penalized: it stays cut for 30 min, doubling on each
  repeat up to 2 h. Whole-IP verdicts, forced cuts and "every path is lossy"
  never count. Safeguards: at most ~1/3 of the paths are penalized at once
  (none with fewer than 3 paths), never leaving fewer than 2 healthy paths or
  under 60 % of the paths healthy; if the other paths degrade (half of them
  cut or lossy, the best one over the cut bar, all lossy) every penalty lifts
  at once. A penalized path keeps its probe links, so its loss is still read:
  clean for a third of its penalty, it returns early on probation (one more
  relative cut within 30 min → the next, doubled, penalty at once). Tuning
  keys (rarely needed): `HS2_LB_FLAP_N` (4), `HS2_LB_FLAP_WIN_S` (3600),
  `HS2_LB_FLAP_HOLD_S` (1800), `HS2_LB_FLAP_MAX_S` (7200),
  `HS2_LB_FLAP_PROB_S` (1800), `HS2_LB_FLAP_EARLY_DIV` (3). Lab (6
  interleaved A/B runs with a flapping path and a light-user crowd): cut
  cycles and seconds of users on a lossy path fell in 6/6 runs, crowd p99
  −12.7 ms, no light-user cost. In production on the reference tunnel's
  kharej since 2026-11-10.

The set running on the reference tunnel (on reverse `l3mtcp` the defaults
now apply it with no `Environment=` line; listed for other carriers and
older builds):

```
# Iran (edge)
HS2_SMUX_AUTOWIN=1 HS2_SMUX_AUTOWIN_REL=1 HS2_SMUX_AUTOWIN_SHARE_MB=32
HS2_STRIPE_AW_SOLO=1 HS2_STRIPE_AW_HEAVY=2
HS2_LB_FAST_RECOVER=1 HS2_LB_START_GRACE_S=20
# kharej (exit)
HS2_SMUX_AUTOWIN=1 HS2_SMUX_AUTOWIN_REL=1 HS2_SMUX_AUTOWIN_SHARE_MB=32
HS2_MCONN_STRIPE_JUMP_MS=1500
HS2_LB_FAST_RECOVER=1 HS2_LB_START_GRACE_S=20
HS2_LB_FILL_PCT=25 HS2_LB_SPARE_PER_ROUND=3 HS2_LB_REC_CONFIRM=1
HS2_LB_FLAP_PEN=1
```

Measured on that tunnel at peak hour (iperf3, 8 s each; raw = the same two
servers without the tunnel):

| test | tunnel | raw path |
|------|--------|----------|
| download, 8 connections | 1587 Mbit/s | 1973 Mbit/s |
| upload, 8 connections | 2727 Mbit/s | 7093 Mbit/s |
| upload, 1 connection | 948 Mbit/s | 1560 Mbit/s |

The raw path itself carries only ~2 Gbit/s down, so the tunnel's download is
at ~80 % of what the path allows.

**Tried and rejected** (the keys stay in the binary, off): a larger fixed
window for every stream or for stripes only (`HS2_STRIPE_SUB_WIN_MB`), finer
window updates (`HS2_STRIPE_SUB_DIV`), letting the window grow on probes that
saw loss, a looser stripe gate, extra spare links (`SPARE_FIX/SPARE_MAX`),
and a gradual ramp back for a recovered path. Each either gained nothing or
made light users slower (crowd p95 +2 to +15 ms, calls or ping p99 +7 to
+45 ms).

## Managing

```bash
hs2-menu           # 3 = tunnel manager, 4 = status/logs, 5 = upgrade, 8 = uninstall, 9 = server doctor
systemctl status hs2
journalctl -u hs2 -f
```

- **`hs2 doctor -c /etc/hs2/config.json`** — an on-box health check: config
  validity, whether the tunnel is running, endpoint reachability (the common
  "edge can't reach exit" failure), certificate expiry **and whether it will
  actually renew** (renewal method, the HTTP-01 port and any certbot pre-hook
  that frees it, an overdue renewal, the certbot timer or cron job), the tun device, kernel tuning vs. what is actually applied,
  and a clock reminder (link auth is minute-bound). Also in the tunnel manager
  as **Diagnose**. It only reads — safe to run any time (it never runs certbot).
- **`hs2 doctor --deep [-c config] [--lang fa]`** — the server doctor: in
  about 10 s it inspects the whole server and explains each finding in plain
  language (OK / WARN / BAD, what, why it matters, what to do; `--lang fa`
  for Persian): NIC queues and the core the NIC's rx softirq lands on (and
  whether hs2/xray still run there), CPU pressure (PSI) and the top
  processes, each path's plain ping next to the tunnel's own RTT/loss (a
  provider problem vs. one on the servers), network-wide congestion, a
  Reality inbound whose dest is a shared CDN (others can use your IP as a
  clean IP), x-ui user churn and node-sync errors, and hs2's own health
  (links, LB cuts, restarts, panics). Read-only; a missing tool is skipped
  with a note. In the menu: **9) Server doctor**, and **Diagnose** per tunnel.
- **`hs2 doctor --perms`** (sec370) lists hs2 files and dirs (`/etc/hs2`,
  `/var/lib/hs2`, `/run/hs2`) that other local users can read; `--perms-fix`
  makes them owner-only (dirs 0700, files 0600). `bash install.sh upgrade` does
  the same unless `HS2_KEEP_PERMS=1`; `/run/hs2` is left alone while a unit runs
  with `HS2_RUN_SHARED=1`.
- **Censorship detector** (rel69r, **Iran side only, log only**). The Iran
  server watches how its links fail (dial errors, handshake outcome, resets
  and their timing, per-path loss and silence, user opens) and every 5 s
  groups trouble per Iran IP into episodes, each labelled with a likely cause
  (9 kinds of censorship, such as injected resets or a blocked handshake, and
  7 ordinary ones, such as a provider outage) and a confidence. It **only
  reports**: lines `censor351: v1 ep=… class=… conf=…` in the journal (at most
  30 a minute), a `censor` block in the status file and
  `hs2 status --censor`. It never moves traffic, cuts a path or changes a dial.
  `HS2_CENSOR_DETECT=0` turns it off (no extra work at all). The Kharej side has
  it off by default (it is not accurate enough there yet); `=1` turns it on
  there for data collection only.
- **`hs2 ports -c /etc/hs2/config.json`** — the user ports and where each one
  goes, as this server knows it (see *per-port targets* above); with `add`,
  `remove`, `default` or `udp` it changes this server's half (also in the
  tunnel manager as **Ports**).
- **`hs2 version`** prints a build stamp (`… [build <rev> <date>]`); compare it
  on both servers to confirm they run the same build (the `hs2-menu` banner
  shows it too).

### Safe config changes: history, preview, trial apply, rollback

Every config change can go through a preview + trial + automatic-rollback
path (the tunnel manager's **Edit config** uses it when the binary supports
it; `hs2 apply --supported` prints `apply-v1`):

```
hs2 config history  -u hs2-de1                 # stored versions (last 50)
hs2 config show     -u hs2-de1 [--version N]
hs2 config diff     -u hs2-de1 --new new.json  # or --version N; marks [bilateral] fields
hs2 config validate -u hs2-de1 --new new.json  # hs2 check + host cross-checks
hs2 apply    -u hs2-de1 --new new.json [--confirm-within 5m] [--health-gate]
hs2 apply    --confirm -u hs2-de1              # keep it
hs2 apply    --status  -u hs2-de1
hs2 rollback -u hs2-de1 [--to N]
hs2 config lock | unlock | lock-status         # one admin at a time
```

- **History:** `/var/lib/hs2/history/<unit>/NNNN-<time>-<reason>.json` (+ a
  `.dropins.json` snapshot of `/etc/systemd/system/<unit>.service.d`).
- **Diff** is semantic (JSON keys, `Environment=` keys of drop-ins); secrets
  are never printed. Fields that must match the other server (`shared_key`,
  `carrier`, `encap`, `proto`, `sni`, `mtu`, `reverse`, `forward_ports`, the
  `addr` port, `lb`, noise keys) are marked **bilateral**, and `hs2 apply`
  says what the other server must change.
- **Validate** adds: port conflicts with the other tunnels in `/etc/hs2` and
  with services already listening, IPs that must exist on this server
  (`bind_local_ip`, `user_listen_ip`, a listening `addr`, own `lb` list),
  readable `cert_file`/`key_file`, `lb` weights summing to 100.
- **Apply:** snapshot → atomic write → restart in a transient systemd service
  (an SSH drop changes nothing) → health gate (unit active, no `panic:` in the
  log, steady for 8 s; with `--health-gate` also ≥ 1 serving link, all within
  60 s) → trial. Not confirmed in time, or unhealthy during the trial →
  automatic rollback to the snapshot + restart. A transient timer
  (`hs2-apply-expire-*`) is a second, independent guard. State:
  `/var/lib/hs2/apply/<unit>.json`.
- **Lock:** `/run/hs2/admin.lock` (owner, pid, tty, time); a lock whose
  process is gone or that is older than 2 h is stale and taken over;
  `--force` breaks a live one with a warning.
- **Audit log:** `/var/log/hs2-changes.log` (who, tty, unit, action, reason,
  changed keys, result).

### Classic menu (the default): tunnels and Paths

A bare `hs2-menu` (or `bash install.sh`) opens the classic menu. Its first
screen lists the tunnels with their live state: `t1`, `t2`, … open one, `l`
opens the live load-balancing view, the numbers do what they always did.

On a tunnel page **e) Paths** sets the protocol (TCP, UDP, GRE, auto) and the
direction (reverse, direct, auto) of each Iran address. The table shows what is
set and what runs now (`GRE → TCP` while GRE gets no answer) and the measured
loss of each way; `–` means not measured, never 0 %. A number opens one
address, `a` changes all of them one after another and stops at the first
failure. A choice that is not possible stays visible with its reason.

Every change shows what it will do, asks, and then runs eight steps, each with
what was really read: 1 check both servers, 2 back up the config, 3 validate
the new one, 4 apply it as a 5-minute trial (a reload: live connections stay),
5 the carrier service, 6 the carrier reaches Kharej, 7 new links use it, 8 save.
A failed step puts the old setting back at once; so does Ctrl-C. When GRE or UDP
gets no answer the screen says so, and you choose: back to the old way (Enter),
or keep it and run on TCP until the way opens.

In the live view (`l` on the first screen, or `hs2-menu lb`) `a` shows all columns and `p` the
paths with their reasons. Without UTF-8 all screens are ASCII; `NO_COLOR` turns
colour off.

### New menu and live dashboard

`n` in the classic menu (or `hs2-menu --new`) opens the redesigned menu. It
passed the M7 lab test (fresh install, both tunnel directions,
join, every section in fa/en, simple/advanced, 80 columns, no colour,
non-root, two admins, rollback, upgrade from the old release, uninstall —
checklist in `docs/menu-m7-checklist.md`). One run only:

```
hs2-menu --classic    # the classic menu  (or HS2_MENU=classic hs2-menu)
hs2-menu --new        # the new menu      (or HS2_MENU=new hs2-menu)
```

**Live load-balancing screen** (rel69m installer): new menu **3) Load balancing & IPs → l) Live view**, the classic
LB screen (9), or straight from a shell with `hs2-menu lb [tunnel] [--once] [--view V]` or the one-word wrapper
`hs2-menu-lb` (written to `/usr/local/bin/hs2-menu-lb` by install/upgrade, removed by uninstall). One row per Iran IP
sorted by traffic, with share, links live/target, down/up Mbit/s, streams, loss (the worse of down and up; `N↑` marks
upload loss), RTT, path MTU (lowest direction, red under 1280) and the automatic cuts of the last 24 h; cut or idle IPs
on one dim line, then the Kharej IPs and the LB verdicts. Keys: `p` per-path table, `m` matrix, `k` Kharej IPs, `h` help,
Enter back. It reads the same data as `hs2 lb show --status` and changes nothing.
Since rel69r-rc15p4 (binary and installer) the screen stays whole across a zero-downtime upgrade: while the old
process drains, its links, streams and traffic are counted in the rows and totals, a yellow line under the header
names it (`incl. draining old process (pid N): … until HH:MM`), a path only the old process still has reads
`old process only, draining`, and TOTAL D/U counts from the last cold start (kept across ZDU hand-overs; the
date is in the column head and the legend). The first hand-over from an older binary does not show the old process
yet (it does not publish its rows); from the next one on it does.

`c` in the new menu opens the classic one and `n` there comes back;
**9) Menu settings → hs2-menu opens** switches the default
(`default_menu=classic|new`). Order of precedence: the flag, then `HS2_MENU`,
then `menu.conf`, then the classic menu. On a fresh server **2) Tunnels** first
offers to install the binary, then runs the wizard. Every change made from a
screen ends with **"Keep the change? y = confirm"** right there (it waits for
the health check if needed); Enter leaves the automatic rollback running
(`hs2 apply --confirm -u U` from a shell still works). Colour off (setting or
`NO_COLOR`) is plain text everywhere, including separators and notes.

Header: `server · N tunnels · users · Mbit · health · active warnings`. Items:
1) Live dashboard 2) Tunnels 3) Load balancing & IPs 4) Security &
camouflage 5) Speed & performance 6) Monitoring & alerts 7) Server doctor
(`hs2 doctor --deep`) 8) Maintenance (upgrade, backup, restore, **change
history** = `hs2 config history`, **roll back the last change** =
`hs2 rollback`, status, uninstall) 9) Menu settings. Item 2 is the Tunnels
screen, 3 Load balancing & IPs and 5 Speed & performance have their own
screens (sections below), and 4 Security & camouflage too (M5). Screens that change a config hold the
admin lock (`hs2 config lock`) while they are open; another admin's lock is
shown with its owner and can be broken only after a question.

**Menu settings** (`/etc/hs2/menu.conf`, `key=value`): `lang=en|fa` (English
is the default; Persian needs a UTF-8 locale; otherwise English is used), `mode=simple|advanced`
(advanced shows a description under the items and the build stamp; later
milestones hide expert options in simple mode), `color=on|off`,
`default_menu=classic|new`, and the optional history sampler below.

**Live dashboard** (`hs2 dashboard`, read-only, never takes the lock):

```
hs2 dashboard [--lang fa] [--width N] [--color off] [--ascii]   # live, 3 s refresh
hs2 dashboard --once                                           # one frame
hs2 dashboard --header                                         # the header line only
hs2 dashboard --paths                                          # with vs without tunnel ping per LB IP
```

One block per tunnel (from `/etc/hs2/*.json`, `/run/hs2/*.status.json`,
`systemctl`): role, mode, carrier, dialing/listening side, state (running /
starting / stale / stopped / failed / unknown), users, Mbit (down/up per
direction when LB reports it), links serving/target, link RTT p50/p99, LB
paths ok/lowered/cut, restarts, active alerts (`/var/lib/hs2/alert-*.json`) and
a 24 h text sparkline of RTT and Mbit. Keys: `q`/Enter back, `l` logs,
`d` server doctor, `p` path check (pings each LB IP without the tunnel, ~3 s;
only on demand). Not a tty: one frame without escape codes. Below 60 columns
one value per line; without a UTF-8 locale ASCII and English.

**24 h history:** `hs2 stats sample` folds each running tunnel's status into
hourly aggregates (RTT p50 average, worst p99, Mbit average/peak, peak users)
kept for 7 days in `/var/lib/hs2/stats-<unit>.json` (a few KB). It is taken
by the alert check (`hs2 alert`, every 60 s when alerts are on) and,
optionally, by `hs2-stats.timer` (every 5 min, `Nice=19`; **9) Menu settings
→ 24 h history sampler**). `hs2 stats show -u <unit>` prints the hours.
Without either, the dashboard says "no data yet".

### Tunnels: wizard, connection code, edit, renew, clone (new menu → 2)

Every action of the Tunnels screen is an `hs2 tunnel` command (the screen only
renders its output; a binary without `hs2 tunnel` falls back to the classic
screens):

```
hs2 tunnel list [--json|--names] [--lang fa]     # state, role, direction, carrier, address, ports
hs2 tunnel create [--advanced] [--dry-run]       # interactive wizard
hs2 tunnel create --from-json spec.json --yes    # non-interactive (same checks)
hs2 tunnel join ['<code>' | - | --code-file F] [--user-ports P] [--expose A] [--cert self|PEM --key PEM] [--yes]
hs2 tunnel join --update '<code>'                # update an existing tunnel from a newer code (safe apply)
hs2 tunnel code  -u U [--show]                   # connection code for the other server
hs2 tunnel clone -u U --to-code                  # code that recreates THIS side on another server
hs2 tunnel edit  -u U [--section network|transport|security|performance|lb]
hs2 tunnel edit  -u U --set key=value [--set …] [--confirm-within 5m] [--dry-run]
hs2 tunnel renew -u U [--pick-ip] [--upgrade-from BIN [--sha256 HEX]] [--dry-run]   # backup, binary, rebuild, best IP, safe apply
hs2 tunnel start|stop|restart -u U [--yes]
hs2 tunnel logs  -u U [-n 80] [-f]
hs2 tunnel delete -u U                           # two-step confirm, backup first
hs2 tunnel preflight --from-json spec.json
```

**Wizard steps** (`q` cancels at any step; nothing is written before the
last one): 1) role of this server (Kharej / Iran) 2) direction (direct;
reverse = Kharej dials in — helps when outgoing connections from Iran are
filtered or Kharej is behind NAT) 3) carrier (mtcp, tun+mtcp; advanced mode
also dgtun over udp / icmp) 4) front (TLS; Reality is shown as "coming" and
not selectable yet) 5) addresses and ports (this server's public IP or the
peer's IP, tunnel port, user ports on Iran, default target + per-port targets
on Kharej, domain, certificate: a PEM path, the Let's Encrypt live directory,
or `self` = a self-signed certificate made at create) 6) "enable 24 h charts?
(cheap)". Then a summary, the new config as a diff, and **pre-flight
checks**: ports free (also against the other tunnels on this host), local
IPs exist, peer ping and a TCP connect to the peer's tunnel port when this
side dials, the domain's DNS points at this server (TLS listener),
certificate present, kernel tuning state. A `[FAIL]` stops without changes;
`[warn]` lines only inform (e.g. no domain: works with a self-signed cover
certificate; better a domain + ACME HTTP-01 / DNS-01, or the Reality front
later). Create writes the config (mode 600) and
`/etc/systemd/system/<name>.service`, starts it and waits 6 s: a unit that
does not stay up is removed again, so a failed or aborted create leaves
nothing behind. The first history version is saved
(`hs2 config history -u <name>`).

`--from-json` takes the same answers: `name`, `role`, `direction`,
`carrier` (`mtcp` | `l3mtcp`/`tun+mtcp` | `dgtun` + `encap` `udp`|`icmp`),
`front` (`tls`), `public_ip`, `peer`, `bind_ip`, `tunnel_port`, `domain`,
`cert`/`key`, `user_ports`, `expose`, `targets`, `subnet`, `iface`, `mtu`,
`udp`, `shared_key`, `stats`, `lb`. Name, `/30` subnet, interface and shared
key default to free / fresh values, so several tunnels on one host never
collide (`hs2`, then `hs2-t2`, …; `hs0`, `hs1`, …).

**Connection code** — `hs2://v2.<base64url JSON>`: version, tunnel name,
creator's role, direction, carrier/encap, front, the listener's `host:port`
(IPv6 as `[addr]:port`), SNI, shared key, MTU, `/30` subnet, UDP flag, the
creator's user ports or default target (informational), LB lists, and
`"secrets": ["shared_key"]` (treat the code like a password; `code --show`
prints it decoded with secrets masked). The wizard also prints a short check
line (`name role→role direction endpoint digest`) to compare both servers
over the phone — it is not enough to join. `hs2 tunnel join` takes the other
role with the same direction, so in reverse mode the Iran side is the
listener and holds the certificate. A code from a newer hs2 is refused with
"upgrade hs2 on this server"; a classic installer link (`hs2://…`, v1) is
still read (tcp/tun carriers). **Keep the code out of argv** (sec370): it holds the
shared key, and on the command line it lands in shell history and in
`/proc/<pid>/cmdline`, which every local user can read. Run `hs2 tunnel join`
with no code and paste it at the no-echo prompt (stdin is read when it is not
a terminal), or `hs2 tunnel join -` (stdin) or `--code-file FILE` (`-` =
stdin). `hs2-menu` hands it over on fd 3. The argv form still works and prints
a warning.

**Edit** shows a section (secrets masked, bilateral fields marked), and
`--set` goes through the semantic diff + `hs2 apply --confirm-within`
(health gate, automatic rollback unless `hs2 apply --confirm -u U`). A change
to a bilateral field prints what the other server must change and a ready
`hs2 tunnel join --update '<code>'` for it. Restart, stop, edit, renew and
delete warn when your SSH session arrives on one of the tunnel's user ports or
is routed through its interface.

**Renew / migrate** backs up the current config to the history, shows the
binary version (`--upgrade-from /path/to/new/hs2` installs a new binary first:
its sha256 must match `--sha256 HEX` or `/path/to/new/hs2.sha256` beside it before anything runs (sec370; `HS2_ALLOW_UNVERIFIED=1` for a binary with no hash), the verified copy must answer `version`, the old one is kept as `/usr/local/bin/hs2.prev`
and put back if the tunnel does not stay up after its restart), fills keys newer releases expect (`max_links` auto, a missing
`cover_seed`), with `--pick-ip` pings the peer from each local public IP and
picks the lowest RTT as `bind_local_ip` (the current one is kept within
1 ms), then applies safely. **Clone** prints a code with `"clone": true`:
joining it on another server recreates this side (same role, ports, targets);
point the peer at the new server afterwards.

**24 h charts:** the sampler timer stays **off by default** (the alert check
already samples when alerts are on); the wizard's last step offers it and
`hs2 stats timer on` writes and enables `hs2-stats.service` +
`hs2-stats.timer` itself (`off` disables and removes them, `status` prints
on/off), so it no longer depends on the installer having written them; the
menu setting uses the same command.

### Load balancing & IPs (new menu → 3)

Every action is an `hs2 lb` command (a binary without it falls back to the
classic LB screen). Changes go through the semantic diff + `hs2 apply
--confirm-within` (health gate, automatic rollback) under the admin lock:

```
hs2 lb show    -u U [--lang fa]          # config summary + live path table + cuts in the last 24 h
hs2 lb history -u U [--hours 24]         # cut / recovering / flapping events per path (journal)
hs2 lb suggest -u U [--peer IP]          # ping the peer from every local public IP, rank, suggest the primary
hs2 lb add-ip  -u U --ip X [--weight W] [--sni S] [--cert F --key F] [--front tls]
hs2 lb dir     -u U --ip X reverse|direct|auto|split [--host DOMAIN|IP[:PORT][,…]]   # Iran server: who dials this path
hs2 lb direct-listen -u U --cert F --key F [--port N] | off             # Kharej server: accept direct paths
hs2 lb direct-listen -u U --front reality --site HOST[:443] [--port N] [--new-key]   # the same without domain and certificate
hs2 lb direct-code -u U [CODE]                                          # only when no link comes up at all: Kharej prints, Iran takes
hs2 lb via     -u U --ip X|auto6 tcp|udp|auto|gre [--loss 5 --window 60 --better 0.5 --back-loss 2 --back-after 600 --hold 300]   # Iran server: what carries this path
hs2 lb udp-listen -u U [--port N[,N...]] [--ip UDP_IP|own] [--mtu N] [--gre] | off # Kharej server: the UDP port of those carriers, on each path's own Kharej address; --ip: one address for all paths (own: back to each its own); --gre: over GRE (IP protocol 47) too, for addresses Iran sets to gre or auto (services hs2-tougre@TUNNEL for IPv4, hs2-tougre6@TUNNEL for IPv6)
# several --port (8 at most): for networks that limit UDP by destination port. Each UDP path tests them and uses the one that loses least, both ways; `hs2 lb status` shows the port in use and the others' loss. The list can be changed at any time: no GRE carrier is touched, and no UDP carrier whose own port is still in it. To look for ports that pass, put candidates in the list, let traffic run (a limit shows only under load), read the status, and exchange the bad ones. Both firewalls must let them through. An older Iran side uses the first port
# auto: TCP while it is well; while it loses packets or does not get through, the healthier of UDP and GRE (GRE: with --gre on Kharej; else UDP), then back once data has crossed TCP well for --back-after seconds
hs2 lb status  -u U                                                     # paths with direction and carrier (same as show)
hs2 lb remove-ip -u U --ip X
hs2 lb weights -u U ip=w,ip=w,… | --equal   # every IP of this side, sum 100
hs2 lb mode    -u U fixed|auto
hs2 lb park    -u U --ip X --hours N     # weight 0 until then, restored by itself
hs2 lb unpark  -u U --ip X
hs2 lb parks                             # parked IPs of all tunnels
```

Common flags (before or after the positional value): `--confirm-within 5m`,
`--yes`, `--dry-run`, `--lang fa`.

- **Path table** (the live LB page as columns): path, configured share /
  effective share (auto), links live/target, users, Mbit down/up, loss
  down/up, RTT p50/p99, auto factor + reason, state (cooling, degraded,
  draining, primary, …) and the number of cuts of that path in the last
  24 h (from `journalctl -u <unit>`: the `lb auto2: path … cut` lines).
- **Suggest**: 5 pings from each local public IP to each peer IP (the peer's
  primary + its lb list, or `--peer`), ranked by loss (1 % steps) then RTT;
  the current primary stays first within 1 ms / 1 %. It only suggests.
- **Carrier per address: TCP, UDP or auto** (rc15p30, reverse tunnels): the
  same TLS or Reality TCP links of an Iran address may travel inside masked,
  authenticated UDP packets. `tcp` (default) = never; `udp` = in UDP, on plain
  TCP while UDP is dead; `auto` = on TCP, in UDP while TCP loses 5 % or more
  for 60 s and UDP is clearly better, back after TCP was healthy for 600 s.
  Since rc15p31 the comparison weighs download and upload loss by what the
  users move each way. Do not set every address to `auto`: a loss on the whole
  route would send them all to one UDP port at once.
  Open the port on Kharej (`hs2 lb udp-listen --port N`), then choose on Iran
  (`hs2 lb via`), or press `e` in the live load-balancing view: direction and
  protocol of every address on one screen. Applies on reload; no user
  connection is closed. A service `hs2-tou@…` carries the packets. UDP helps
  only where the loss hits TCP and not UDP: when the route itself drops
  packets both lose the same. Long, heavy UDP flows stand out more than TLS
  over TCP; keep healthy addresses on TCP.
- **Carrier over GRE** (rc15p33): `gre` is a fourth choice beside `tcp`, `udp`
  and `auto`. The same TLS or Reality TCP links travel in encrypted packets
  behind a 4-byte GRE header (IP protocol 47, no port). It is for a route that
  drops both TCP and UDP but lets GRE through; on a healthy route stay on TCP.
  While GRE is dead the address uses plain TCP, and returns when GRE is back.
  Both servers (tunnel and CLI) need rc15p33, and both firewalls must let IP
  protocol 47 in from the other server. Kharej first, then each Iran address:

  ```bash
  hs2 lb udp-listen -u U --gre              # Kharej
  hs2 apply --confirm -u U
  hs2 lb via -u U --ip IP gre               # Iran, for each address
  hs2 apply --confirm -u U                  # without it the change is undone after 5 minutes
  hs2 lb show -u U                          # carrier: GRE, or "GRE (TCP)" while GRE does not get through
  hs2 lb via -u U --ip IP tcp               # back: Iran first ...
  hs2 lb udp-listen -u U --gre=false        # ... then Kharej
  ```

  In the menu: Iran key `e`, then `7`; Kharej key `o`. Limits:
  - GRE on an IPv6 address needs rc15p34 on both servers and runs as its own service,
    `hs2-tougre6@NAME`.
  - `auto` chooses GRE too since rc15p34, when Kharej has `--gre`.
  - CPU per bit is about twice that of the UDP carrier (1.7 to 2 times in the lab).
  - The content is encrypted, but GRE is not hidden: anyone on the route sees
    IP protocol 47, its fixed header and the size and timing of the packets.
  - A kernel with the `ip_gre` module loaded answers these packets with ICMP
    unreachable. The carrier ignores that, but it is visible on the route:
    unload the module on a server that does not use it (`lsmod | grep gre`,
    `modprobe -r ip_gre`). Leave it if the server has GRE tunnels of its own.
  - The service is `hs2-tougre@NAME`, its file `/etc/hs2/tou/NAME.gre.json`
    (it holds the tunnel's key; NAME is the config file's name). The
    menu's uninstall removes both.
- **Direction per address** (l689, reverse tunnels): each Iran address —
  IPv4, IPv6 or `auto6` — is `reverse` (default: Kharej dials it), `direct`
  (Iran dials the Kharej domain from it) or `auto` (reverse first; since
  rc15p31 a cut path tries the other direction with 2 links, compares the
  loss of both and changes only when the other one is clearly better). direct
  and auto need a domain (`direct_host`; A record for IPv4, AAAA for IPv6)
  and the listener on Kharej with that domain's certificate. Both apply on
  reload: idle links turn one by one, a busy one stops taking new
  connections and is replaced; no user connection is closed. The TLS
  session and the shared-key proof on it are the same in both directions.
  When Iran's connections do not arrive for 30 s the path is dialed in
  reverse again, so a wrong domain never takes a path down. Direction only
  changes who opens the connection: on many paths the loss of the Kharej→Iran data stays; measure each one.
  Before going back to a binary without it set every address to reverse: with
  all of them direct the old binary gets no links and the hand-over is refused
  (nothing is cut).
- **The direct listener without a domain** (p99): `--front reality --site HOST`
  gives it the REALITY front the other direction has (docs of `hs2 reality`),
  for `direct`, `auto` and `split` alike. A stranger is connected to the real
  site. The site is checked like a target of `hs2 reality front`, as one of a
  Kharej listener (a foreign site). Kharej makes the key pair; the private half
  stays in its config. The public key, short id, server name, port and Kharej's
  addresses reach Iran in the lb exchange, over links both servers have
  authenticated, and are kept in `<config>.direct-front.json` (0600), so a
  restart of Iran needs no reverse link first. `--host` is then not needed (all
  addresses of Kharej's paths, 8 at most per Iran address) or may be an IP.
  A Kharej behind NAT must be given as `--host`. Only where no link ever came
  up: `hs2 lb direct-code`. Certificate and REALITY are exchanged by a reload
  without closing a link; Iran's parked connections are replaced within about
  15 s. Before going back to an older hs2: on Kharej `direct-listen` with a
  certificate or `off`, on Iran `reverse` or a domain in `--host`; an older hs2
  refuses such a config.
- **`split`** (p97, off unless an address is set to it): for a network that
  drops what the side that *opened* a TCP connection sends after its first few
  data packets, where neither reverse nor direct works. One link is two TCP
  connections, one opened by each server, and each server sends only on the one
  the other opened. On its own it sends the handshake (Kharej 4 data packets,
  Iran 5) and then nothing but the kernel's acks. Needs what `direct` needs
  (`hs2 lb direct-listen` on Kharej; with a certificate there also `direct_host`) and both ports open. The
  halves find each other by a one-time id inside TLS; both prove the shared
  key. The link ends when either half does. With an older Kharej the path stays
  reverse and `hs2 lb status` says why. After a restart of Kharej the first
  links are plain reverse ones and are replaced within about 20 s. Plain TCP
  only: a path inside a UDP or GRE carrier is not touched. Set it on both
  servers' new version first; go back to `reverse` before going back to an
  older binary on Iran.
- **auto6** (b333): `--ip auto6` (or `auto6:eth0`) — or `{"ip": "auto6"}`
  in this side's lb list — stands for this server's current global IPv6
  (not link-local / ULA / deprecated / temporary; the default-route
  interface first). For hosts that get a new IPv6 at every boot (Hetzner
  cloud-init). hs2 re-resolves it every 10 s and at once when a dial fails
  with `cannot assign requested address`; on a change it moves the v6 path
  to the new address (closes the links still bound to the old one,
  re-listens and re-announces on a listening side) without a restart. No
  global IPv6: no v6 path and no dials (one log line). `hs2 check` prints
  what it resolves to. A literal source IP that is not on the server is
  cooled at its first failed dial (15 s doubling to 5 min, one log line a
  minute) instead of being redialed in a loop.
  rel69r: auto6 takes only an address of the interface that holds the
  **default IPv6 route** (or the one you name with `auto6:IFACE`). A VPN or
  WARP interface (`wg…`, a /128 that changes at each reconnect) is never taken,
  even when its address sorts first. If the default route disappears for a
  while, the current address is kept (one log line) instead of moving the path
  to another interface; with no default route and no current address there is
  no v6 path.
- **Add IP**: the IP must exist on an interface of this server; on the first
  add the primary joins the list explicitly (a wildcard listener: its first
  public IP) and the weights are split equally (or `--weight W`, the others
  scaled to the rest). Per-IP `--sni` / `--cert` / `--key` (TLS) are the lb
  stage-3 fields; `--front` accepts `tls`; switch the IP to reality / both afterwards with
  `hs2 reality front` (screen 4, Security & camouflage, M5). This works on a
  wildcard listener (`addr 0.0.0.0:P`, the `hs2 tunnel create` default) too:
  it announces its explicit lb list. `hs2 reality front … tls` keeps the
  reality key, so a later switch back needs no new key.
- **Reality target by listener side**: the censor sees the SNI and the IP
  that answers it, so the target depends on which server is the TLS listener
  (any carrier: mtcp, l3mtcp, tls). **Reverse** mode: the Iran server listens;
  pick an **Iranian** site hosted on Iranian IPs (the splice to it leaves from
  Iran too). **Direct** mode: the kharej server listens; pick a **foreign**
  site, best on the same provider / ASN (e.g. Hetzner for a Hetzner server).
  `hs2 reality targets -u U` reads the side from the tunnel's config (or
  `--side iran|kharej`), checks that side's vetted list and shows per row the
  country / ASN and why it was accepted or rejected; `hs2 reality check-target
  HOST -u U` and `hs2 reality front` reject a target whose IPs are in the
  wrong country (MISMATCH) and any site on a multi-tenant CDN: Cloudflare,
  Fastly, Akamai, CloudFront and the Iranian ArvanCloud, Sotoon CDN and Derak
  (by IP range / ASN, response headers or a shared certificate). Country / ASN
  come from a built-in table plus, when reachable, the Team Cymru DNS whois
  (1.5 s timeout; `--offline` turns it off); when neither knows the IP, a TCP
  connect under 10 ms from the listener counts as "same region". The doctor's
  front category warns when a configured target does not match the side.
  Vetted lists and evidence: `docs/reality-architecture.md` §9.1.
- **Pure `reality` and a restarting dialer**: the dialing server learns
  each IP's reality key from the announcement and keeps it on disk
  (`<config>.peer-fronts.json`, 0600), so after a restart it dials the
  remembered key (as `both`) until the announcement arrives. For a dialer
  that never heard it (new install, or down during a key change), run
  `hs2 reality pin-code -u U` on the listening server and paste the printed
  `hs2 reality pin -u U hs2rp1.…` on the dialing one (menu screen 4, `p`).
  `hs2 reality front … reality` refuses to make the last tls-capable IP pure
  reality until the dialer has shown it has the key (or `--dialer-has-key`);
  the doctor's `reality cold start` check covers both sides.
- **The other server is never throttled by the front** (rel69q, fixed in
  rel69r). Before a client sends its TLS hello, the reality front allows at
  most 64 waiting connections per /24, to slow down scanners. The other hs2
  server is exempt (it may open hundreds of links at once after a restart).
  rel69q exempted the IPs listed in the config and the IPs that logged in during
  the last 24 h, but after a restart the second list was empty, and the
  listening side's config usually does not list the dialing server's own
  source IPs; so right after a restart the other server could hit the cap
  (`prehello_cap_peer` rejects). rel69r **saves** the IPs that logged in to
  `<config>.peer-ips` (owner-only, kept 7 days, at most 256) and loads them at
  the next start, and exempts an IPv6 peer by its /64, so an `auto6` address
  that moves inside it stays exempt. Probe answers are unchanged; counters in
  the status file under `reality.peer_exempt`. Deleting the tunnel or
  uninstalling removes the file. `HS2_B388_PEEREXEMPT=0` turns the exemption off.
- **`both` and resets** (rel50): only a refusal that the key or the
  listener explains (the certificate did not prove the key; our listener
  closed because its target is down) moves a path to tls for 10 minutes; a
  reset or timeout of the reality handshake counts as a path failure for the
  LB instead, so a censor resetting Reality cannot push the tunnel onto tls.
  The classic installer now writes the tunnel's name (`sni`) on the
  listening side too. The old `"carrier": "reality"` is still accepted but
  warned about in the tunnel list, on upgrade and in `hs2 doctor`.
- **Weights** must name every IP of this side and sum to 100 (`--equal`
  splits evenly, the remainder to the first).
- **Park** sets the IP's weight to 0 and gives its share to the others in
  proportion; never the only active IP. The park is stored in
  `/var/lib/hs2/lb-park-<unit>.json` and `hs2-lb-park.timer` (a real unit,
  every minute, so it survives a reboot) runs `hs2 lb park --sweep`: an
  expired park is restored through the safe apply (the exact weights from
  before the park when the set of IPs did not change, else an equal share),
  the next run confirms the restore once its trial is healthy and only then
  drops the park; after three restores that rolled back it gives up and
  `hs2 lb show` says to run `hs2 lb unpark` by hand. The timer removes itself
  when nothing is parked.
- **Bilateral**: the lb lists live on both servers; after a change the
  screen prints which fields the other server must change and a ready
  `hs2 tunnel join --update '<code>'` for it.

Before M4 the validator took the wrong "own lb list" on the kharej side of a
reverse tunnel (it treated the side that *dials* as the Iran side), so a
`join --update` that carried an lb section failed there with "… is not an
address of this server"; fixed (Iran is mode `dial` in both directions).

### Speed & performance (new menu → 5)

Every action is an `hs2 perf` command (a binary without it: the classic
kernel-tuning / live-monitor / ports items, which stay reachable as item 6).

```
hs2 perf show    -u U [--advanced]           # effective keys: set (which drop-in) / default / off
hs2 perf presets                             # what each preset trades
hs2 perf preset  -u U production|low-cpu|max-throughput|min-latency
hs2 perf set     -u U KEY=VALUE [KEY=VALUE…] # documented keys only
hs2 perf unset   -u U KEY [KEY…]
hs2 perf nic                                 # queues, rx-IRQ core, softirq/idle per core (~2 s)
hs2 perf cores   -u U --keep N | --clear     # CPUAffinity for an hs2 unit (never x-ui / xray)
hs2 perf kernel  [--budget 600 [--measure 10s]] [--revert-budget]
hs2 perf speedtest --port P [--secs 5] [--gap 3s]
```

- **Presets and toggles** are `Environment=` lines in one drop-in,
  `/etc/systemd/system/<unit>.service.d/50-hs2-perf.conf`, applied with the
  safe apply: the drop-ins are part of the diff and of the history snapshot,
  and a rollback (not confirmed, unhealthy) restores the previous drop-ins.
  Only the keys that act on this side are written (an Iran-only key never
  lands on kharej).

  | preset | keys | trade |
  |--------|------|-------|
  | `production` (recommended) | none — the code defaults (table above) | the A/B-tested set; removes `50-hs2-perf.conf` |
  | `low-cpu` | `HS2_MCONN_STRIPE=0 HS2_SMUX_AUTOWIN=0 HS2_STRIPE_AW_SOLO=0 HS2_STRIPE_AW_HEAVY=0 HS2_L3_DUP=0` | less CPU per Mbit; one connection tops out near ~200 Mbit/s at 80 ms, no call duplication |
  | `max-throughput` | `HS2_SMUX_AUTOWIN_SHARE_MB=64`, kharej `HS2_MCONN_STRIPE_JUMP_MS=1500` | **experimental, not recommended** (labelled so in the menu): more window memory; light users may queue a little more under very heavy load — not lab-proven beyond the defaults |
  | `min-latency` | `HS2_SMUX_AUTOWIN_SHARE_MB=16 HS2_MCONN_STRIPE=4 HS2_STRIPE_AW_HEAVY=0` | big downloads slower, less queueing for calls / games |

  `show` lists each documented key with a one-line explanation and where its
  value comes from (`set: <drop-in>` — the last drop-in in name order wins —,
  `default` when the production defaults apply to this carrier/side and
  `HS2_DEFAULTS=legacy` is not set, else `off`). Simple mode hides the keys
  without a plain explanation; `--advanced` shows all.
- **Cores & NIC** reuses the server doctor's detection (sysfs queues, the
  current `Combined:` of `ethtool -l`, two `/proc/interrupts` and
  `/proc/stat` samples). With one rx queue (or ≥ 90 % of the rx interrupts
  on one core) it offers to keep that core free for the hs2 units:
  `60-hs2-cpu.conf` with `CPUAffinity=<all other cores>`, previewed as a diff
  and applied with the safe apply (auto-rollback). Only units named `hs2…`
  are accepted; x-ui / xray are **never** changed — the screen only repeats
  the optional, manual `taskset` advice for a panel's xray.
- **Kernel** shows congestion control, qdisc, buffers, `netdev_budget`,
  `netdev_budget_usecs`, `netdev_max_backlog`, and offers
  `net.core.netdev_budget=600`: it measures the rx core's softirq/idle for
  `--measure` (10 s), writes `/etc/sysctl.d/90-hs2-netdev-budget.conf`
  (with the previous value as a comment) + `sysctl -w`, measures again and
  reverts by itself if idle dropped or softirq grew by more than 3 points.
  `--revert-budget` removes the file and restores the previous value. RFS is
  **not** offered (tested and rejected, see "Single-queue virtio NIC").
- **Speed test** through the tunnel: prerequisites — `iperf3` on both
  servers, `iperf3 -s -B 127.0.0.1 -D` on kharej, and a user port on Iran
  whose target is `127.0.0.1:5201` on kharej (e.g. `hs2 tunnel join …
  --expose 127.0.0.1:5201` on kharej, or a per-port target). Then
  `hs2 perf speedtest --port P` runs down1 / down8 / up1 / up8
  (`iperf3 -c 127.0.0.1 -p P [-R] [-P 8]`, 5 s each, 3 s apart). It only
  ever connects to `127.0.0.1:P`, i.e. through the tunnel — never a raw
  multi-Gbit test to another host.
  A user's own speedtest (speedtest.net, fast.com) through the tunnel shows
  a "loaded ping" (ping during the download/upload) that mostly measures
  the client's access link — an LTE modem or home router queueing its own
  traffic (bufferbloat) — not the tunnel: the tunnel serves light flows
  ahead of downloads. Compare with a ping from the Iran server to kharej at
  the same moment; if that one is flat, the extra delay is client-side.

### Alerts (Telegram, optional)

`hs2 alert -c /etc/hs2/config.json` checks one tunnel and sends short alerts.
Turn it on from the tunnel manager: **a) Alerts (Telegram)** installs a
systemd timer (`hs2-alert-<unit>.timer`, one check every 60 s); the same menu
sets the bot token, chat id, proxy, language and summary time, sends a test
message and shows the last alerts. It only reads (status file, `systemctl`,
`journalctl`, `/proc/pressure/cpu`, the cert file); it writes only its own
state (`/var/lib/hs2/alert-<unit>.json`, one per tunnel) and log.

Every alert goes to the journal (`journalctl -t hs2-alert`) and to
`/var/log/hs2-alert.log`; to Telegram as well when `/etc/hs2/alert.conf`
(mode 600 — it holds the token, which is never logged) has a token and chat
id. Iran servers usually cannot reach `api.telegram.org`: set a `proxy`
(`http://…` or `socks5://…`) or configure the token on the Kharej server only.

| Rule | Fires when | Guards against false alarms |
|---|---|---|
| service down | unit `failed`/`inactive` | `activating` (a restart in progress) must last 2 checks |
| restarted / panic | MainPID or NRestarts changed; `panic:`/`fatal error:` in the journal | a panic line is reported once; no separate restart line when an outage just resolved |
| no serving link | users connected and 0 serving links | — (immediate, critical) |
| links low | serving < 50 % of the autopilot's **current** target, 3 checks | ignored for target ≤ 4, in the 3 min after a (re)start, and while the pool is scaling/probing/shrinking; retiring links do not count |
| IP fully cut | every LB path using an IP (v4 or v6) is cut, 3 checks | a single cut path of an IP that still has another path, and draining paths, are quiet |
| path flapping | ≥ 4 cuts of one path within an hour | cuts during the 3 min after a restart are not counted |
| RTT high | p50 > max(1.6 × baseline, baseline + 30 ms) for 5 checks | baseline = the tunnel's own median for that hour of day (after 2 days), else its 24 h median; needs an hour of history; all paths up together → **one** "network-wide" message |
| CPU pressure | `some avg60` > 25 %, 3 checks | — |
| certificate | cert_file expires in < 10 days | a side without a cert file (the dialing side) is "unknown", never an alert |

A missing or stale status file (the daemon restarting) is *unknown*: active
alerts are neither resolved nor raised. Each alert is sent once, repeated at
most every 30 min while it lasts, and followed by one "resolved" message.
A daily summary (default 09:00) lists peak users, peak Mbit/s, the worst RTT
hour, cuts per IP and restarts.

`/etc/hs2/alert.conf` (key=value):

```
bot_token=123456:ABC…      # from @BotFather
chat_id=123456789
proxy=socks5://127.0.0.1:1080   # optional
lang=fa                    # fa | en
summary_time=09:00         # HH:MM | off
resend_min=30
rtt_factor=1.6
rtt_min_add_ms=30
cpu_pressure_pct=25
cert_days=10
flap_cuts=4
probe=off                  # off | tcp | tls: connect to the tunnel's own listen port
```

### Monitoring & alerts and Server doctor (new menu → 6 / 7)

**Screen 6** renders `hs2 alert conf show` (the token only as "set (hidden)")
and the alert timer state of every tunnel (`hs2-alert-<unit>.timer`, one per
tunnel; alerts are per tunnel, the settings are shared). Items: bot token
(read with hidden input and handed to hs2 **on stdin** — never on a command
line, never echoed, never logged), chat id, proxy, language, Telegram
reachability check + test message, alerts on/off per tunnel, one alert kind
on/off, thresholds, quiet hours, daily summary time and content, the last 7
days of alerts, and "send the summary now". Behind it:

```
hs2 alert conf show | set KEY=VALUE … | token      # validated, atomic, mode 600; bot_token only via `token` (stdin)
hs2 alert rule NAME on|off                         # unit restart panic dead links ipcut flap rtt psi cert probe
hs2 alert history [--days 7] [-u UNIT]             # from /var/log/hs2-alert.log, with a per-day count
hs2 alert summary-now [-u UNIT]                    # the day so far, every watched tunnel (does not reset the day)
hs2 alert telegram-check                           # api host reachable directly? the proxy? (Iran: explains the proxy)
```

New `alert.conf` keys (an invalid value is refused with its line number and
nothing is written):

```
disable=rtt,psi                 # alert kinds never sent
quiet_hours=23:30-07:00         # may cross midnight; off = none
summary_items=users,mbit,rtt,cuts,restarts,alerts   # what the daily summary shows (default: all)
```

In quiet hours only **critical** alerts (and the "resolved" of a critical
one, the daily summary at the chosen time, a test) reach Telegram; the others
are still written to the journal and the log, marked `[quiet hours: not
sent]`. An Iran server that cannot reach `api.telegram.org` is detected by
the reachability check, which says to set a `proxy` (socks5/http, e.g. a
local xray socks inbound). Without root the screen says so and changes
nothing (`alert.conf` and the timers belong to root).

**Watchdog rules (b352, rel69q; `hs2 watch` = `hs2 alert`).** The same 60 s
alert check (never inside the tunnel process) also reads the status file age,
the user count, per-path loss, the journal and `/proc`. Each rule needs N bad
checks in a row, sends one message per incident and one "resolved". They run
wherever alerts are on for a tunnel; `disable=NAME` or `hs2 alert rule NAME off`
silences one, and a numeric threshold `=0` turns its rule off.

| rule | `alert.conf` key (default) | fires when |
|---|---|---|
| `stale` | `stale_s` (90) | the status file is older than this while the unit is up |
| `loss` | `loss_pct` (5) | a path's down or up loss is above this for 3 checks |
| `dark` | `dark_loss_pct` (50) | a path that carried links in the last 24 h is drained to 0 links / target 0 **and** its loss is >= this (or it is cut) for 3 checks; critical; once active it resolves only below 20 % loss; a path that never had links is not judged |
| `disk` / `mem` | `disk_pct` (90, crit at +5) / `mem_pct` (92) | `/` or `/var/log` used, RAM used (1 - MemAvailable/MemTotal) |
| `cpuidle` | `cpu_idle_pct` (10) | host CPU idle below this for 10 checks (upgrade hint) |
| `usersdrop` | `users_drop_pct` (50), `users_min` (50), `users_drop_skip` (`00-06`) | users fell by more than this % within 3 min from at least `users_min`; the minutes in `users_drop_skip` of each hour are not judged (the hourly xray restart) |
| `subdied` | `sub_died_min` (30) | "every sub died" lines per check >= this and 5x the usual |
| `newerr` | `new_errors` (on) | an error kind never seen before (after a 1 h learning time) |
| `tprobe`, `tprobeslow`, `tprobex3` | `probe_target` (off), `probe_factor` (2), `probe_loss_pct` (20) | TCP connects through the tunnel: p90 above baseline x factor (+20 ms), failures above the %, p90 >= 3x baseline |
| `peer` | `peer_probe` (off) | the other side's tunnel port does not accept a TCP connect |
| `rollback` | `rollback` (`off` \| `dry` \| `on`), `rollback_hours` (6), `rollback_dropin` | a severe alert within `rollback_hours` of a release puts the previous ExecStart drop-in back once (default off) |

The tunnel manager's Monitoring screen has these under **Alerts -> w**.

**Screen 7** runs `hs2 doctor --deep --fixes` for all checks or one category:

```
hs2 doctor --deep [--only network|cpu|tunnel|reality|panel] [--fixes] [--report FILE]
hs2 doctor --fix N [--yes] [--hours H] [--confirm-within 5m]    # fix N of the last --fixes run (≤ 30 min old)
```

Categories: network (NIC/softirq, path quality without the tunnel), cpu
(pressure, `netdev_budget` vs. `time_squeeze`), tunnel (health, restarts and
panics, monitoring, certificate expiry), reality (xray dest), panel (x-ui).
A finding gets a numbered **fix** only when a safe automatic one exists, and
every fix shows a preview and runs an hs2 command that has its own safety net:

| Finding | Fix | Safety |
|---|---|---|
| single rx core full, hs2 on it | `hs2 perf cores -u U --keep N --yes` per tunnel | safe apply, auto-rollback unless `hs2 apply --confirm` |
| `netdev_budget` < 600 and `time_squeeze` grew | `hs2 perf kernel --budget 600 --yes` | measured before/after, reverted when not better |
| 24 h sampler off | `hs2 stats timer on` | harmless; off again in menu 9 |
| alerts off for a tunnel | opens screen 6 | — |
| an LB IP bad even without the tunnel | `hs2 lb park -u U --ip IP --hours H` (the menu asks H) | restored by `hs2-lb-park.timer`, also after a reboot |
| certificate expires in < 21 days | `certbot renew --dry-run` + the renewal command | dry run changes nothing |
| x-ui / xray / Reality / panel | none — advice text only | never changed |

A fix whose tunnel no longer exists is skipped ("does not exist on this
server any more"); a fix of a run older than 30 min is refused (run the
doctor again); non-root is refused with an explanation. **r)** saves the
report to `/root/hs2-doctor-<date>.txt` (non-root: `$HOME`) for support;
findings carry no keys or passwords.

Only real tunnel units are counted in the doctor's "restarts / panics"
lines: a unit whose `ExecStart` is `hs2 run -c /etc/hs2/<name>.json`.
`hs2-coreguard`, `hs2-alert-*`, `hs2-stats`, `hs2-lb-park` are not tunnels.
A stale status file that belongs to no config in `/etc/hs2` (a deleted tunnel,
a test run) is reported as INFO with the `rm` command, not as a stopped tunnel.

## The three ports (they are different things)

| where | what | example |
|-------|------|---------|
| Iran | user port(s) clients connect to (`forward_ports`) | 8443, 2053 |
| Kharej | panel inbound the tunnel delivers to (`expose`, the default) | 127.0.0.1:8443 |
| Kharej | a user port's own panel inbound (`port_map`, optional) | 2053 → 127.0.0.1:2053 |
| Kharej | tunnel port Iran dials (clients never see it) | 2096 |

The Iran user port and the kharej panel port may share a number (different
servers); the tunnel port must differ from the panel port on the kharej server.

## Notes

- The installer applies BBR/fq kernel tuning system-wide
  (`/etc/sysctl.d/99-hs2.conf`); hs2 also sets BBR on its own sockets.
- `net.ipv4.tcp_mtu_probing=1` is required on both servers (see "Automatic
  kernel tuning"); `hs2 doctor` warns otherwise.
- Building from source, the architecture, and the test lab: `hs2-src/BUILD.md`.

### Single-queue virtio NIC (one rx interrupt core)

Many VPSes have a virtio NIC with a single rx/tx queue: every received packet
raises its interrupt (and its softirq work) on **one** CPU core. At peak that
core can run out long before the others do, and the tunnel's own threads
landing on it make it worse. These are **optional manual steps** — hs2 and
the installer apply none of them (its automatic tuning covers sysctls sized
from RAM/cores only, not IRQ or CPU placement).

How to see it:

- `ethtool -l eth0` — `Combined: 1` under *Current hardware settings* means
  one queue.
- `grep -E 'virtio|eth0' /proc/interrupts` — the `input.0` (rx) counter grows
  on one CPU column only; that is the rx-IRQ core.
- `mpstat -P ALL 1` at peak — that core shows a high `%soft` and little
  `%idle` while the others have room.

What helped on the reference kharej server (say the rx-IRQ core is CPU 0 of
4; adjust to yours):

```
# 1. keep the rx-IRQ core free for the NIC: run the hs2 units on the others
#    (a drop-in per tunnel unit, e.g. /etc/systemd/system/hs2.service.d/cpu.conf)
[Service]
CPUAffinity=1 2 3
#    then: systemctl daemon-reload && systemctl restart hs2
#    optionally keep other heavy processes off it too, e.g. a panel's xray:
#    taskset -a -cp 1-3 $(pidof xray)

# 2. a larger softirq budget per poll
sysctl -w net.core.netdev_budget=600
```

Result there: the rx-IRQ core's idle at peak went from ~22 % to ~45 %. To
keep the sysctl across reboots put it in a file of your own under
`/etc/sysctl.d/` (not `99-hs2.conf`, which hs2 rewrites). With several queues
(`Combined:` > 1) none of this is needed.

Tried and **not** kept: RFS (`net.core.rps_sock_flow_entries` +
`rx-0/rps_flow_cnt`). On the reference server single-stream upload got
worse with it (one connection 20–90 Mbit/s with RFS vs 177–590 without;
eight connections mixed), so it was turned back off.
