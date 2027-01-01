# Building hs2 from source

Requires the **Go 1.27 toolchain** (`go.mod` says `go 1.27`; the release
binaries since rel62k2 were built with go1.27.x). Two dependencies are forks
kept in the tree and wired in with `replace` in `go.mod`:
`third_party/smux` (window/autowin, ownership and reset fixes; its own
`go.mod`, `go 1.24`) and `third_party/utls`.

Release build (run in `hs2-src/` on the lab build host, Linux amd64 with gcc
and glibc; this is the exact command the production binaries from
rel69r-rc15p6 on were built with, e.g. rc15p33 `108a9d60`):
```bash
export GOPROXY=off GOFLAGS=-mod=mod      # offline, see below
CGO_ENABLED=1 go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p33gre" ./cmd/hs2
# the published rc15p33 carries the stamp rel69r-rc15p33gre: rc15p33 with the GRE carrier
# writes ./hs2 (go1.27.3); -o hs2-linux-amd64 for the published name
```
Comments in the published source have IP addresses replaced, which changes the
inputs of the Go build ID: a rebuild of rc15p33 from this tree has the same size
and code and differs from the published file only in the build ID notes (about 60 bytes).

`go version -m hs2` of such a binary shows `-buildmode=exe`, `-trimpath=true`,
`CGO_ENABLED=1`, `GOAMD64=v1`, `DefaultGODEBUG=multipathtcp=0`; compare it with
the previous release's before deploying. Build release binaries from a clean
tree (e.g. a `git archive` of the release commit unpacked elsewhere, as
rel65..rel69r-rc15p33 were) so the result does not depend on local edits. Make
the archive with LF line endings (`git -c core.autocrlf=false archive …`, or on
Linux): an archive made on Windows with autocrlf has CRLF sources — Go ignores
the CR, so the binary is the same, but `gofmt -l` then lists every file.

**Offline build (no Go proxy).** The lab and the release hosts build without
network access, from the module cache (`GOPROXY=off GOFLAGS=-mod=mod`, as
above). `GOPROXY=off` makes a missing module a hard error instead of a download;
`-mod=mod` lets the go command use `go.mod`/`go.sum` as they are (and the
`replace` forks) without a vendor directory. Fill the cache once on a host
with network (`go mod download` in `hs2-src/` and in `third_party/smux/`)
and copy `$(go env GOMODCACHE)` if needed. `go mod tidy` needs the network
and should not be run for a release.

**cgo: dynamic (current) vs static.** Since rel69r-rc15p6 the production
binaries are built with `CGO_ENABLED=1`: dynamically linked against glibc
(`ldd hs2`: `libc.so.6` and `/lib64/ld-linux-x86-64.so.2`), so the target
server needs a glibc at least as new as the build host's (the production
servers do). Keep `CGO_ENABLED=1` for a release so the binary matches the
proven ones (resolver and link behaviour, `go version -m` settings); check
`ldd` and `go version -m` against the previous release. Up to rel69r-rc15p5
the binaries were static (`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build
-trimpath -ldflags="-s -w ..." ./cmd/hs2`, about 45 KB smaller); that build
still works and is the one to use for a server with an old or no glibc
(old CentOS 7, musl Alpine), where a cgo binary fails with
`GLIBC_2.xx not found`. Pin the variable either way: without it Go picks cgo
whenever a C compiler is present.

After building, regenerate the published hash so the installer's fail-closed
verification keeps working, and keep the two copies of the installer identical:
```bash
sha256sum hs2-linux-amd64 | cut -d' ' -f1 > hs2-linux-amd64.sha256
cmp install.sh install/install.sh   # must be byte-identical (release test checks this)
```

### Version stamp

`hs2 version` prints the capability line followed by a build stamp, e.g.
`… mutual)  [build 3ca1c2d19894 2026-10-01]`. The stamp is read at runtime from
the binary's embedded Git metadata (`vcs.revision` / `vcs.time` / `vcs.modified`
— Go records these automatically when building inside the checkout, and
`-trimpath` keeps them), so **no extra build flag is needed** to carry it. Build
from a clean, committed tree for a clean stamp; a dirty tree is marked with a
trailing `+`. A build from a `git archive` tarball has no Git metadata, so its
stamp is empty unless `-X main.buildTag=…` is set (rel69j: `[build rel69j]`);
identify such a binary by its sha256 (CHANGELOG lists each release's). An optional human label can be added with
`-ldflags "-X main.buildTag=v3.1"`. The stamp is metadata only: two binaries
with different stamps are fully wire-compatible, so it never gates a connection —
it only lets an operator confirm both ends of a tunnel (and the server vs. the
published build) run the same code.

### Tests

Run from `hs2-src/` (offline: with `GOPROXY=off GOFLAGS=-mod=mod` as above).
The race detector needs cgo, so run it with the default `CGO_ENABLED=1`, the same as
the release build. The release checklist (`lab/rel67/tests67.sh`, same as
rel66b's plus the rescue/truncation race runs):
```bash
gofmt -l .                       # must print nothing
go vet ./...
go test ./... -timeout 30m       # full suite
go test -race ./engine -timeout 40m
# the smux fork is its own module: test it in place
(cd third_party/smux && gofmt -l . && go vet ./... && go test ./... -count=1)
(cd third_party/smux && go test -race -run 'AutoWin|UPD|Stale|Deadline' -count=3 ./...)
# close / truncation paths (fn164, fx168, fx170, ul173) and rescue (rs169)
go test ./engine -run 'CloseRightAfterTail|CloseSlowTail' -count=5 -v -timeout 10m
go test -race -run 'Rescue|RS169|Close|SlowTail|Trunc|Download' -count=3 ./engine -timeout 30m
# installer and release files
bash install/tests/release_files_test.sh       # before every push of the root
for t in install/tests/*_test.sh; do bash "$t" || echo "FAIL $t"; done
```
Opt-in stress: `HS2_RC134_STRESS=1 go test ./engine -run 'RawSwitchChecksumStress|RawReaderNeverReadsPastLimit|SmuxWriteGiveUp' -count=10`
(smux buffer ownership and raw boundary, rel61h2). A few timing tests
(`TestCPUMeter`, `TestMeteredConnBlockedTime`, `TestDgDialsInFlightCount`, …)
can fail on a loaded host; rerun them alone on an idle one before calling a
failure real.

## Layout
- `core/`       — crypto core (Noise IKpsk2 handshake, frame format, replay window)
- `tlscarrier/` — TLS carrier: real cert, channel-bound mutual auth, probe resistance, socket tuning
- `engine/`     — stream core (link pool, TCP/UDP forwarding, hs0 side channel), legacy engine for noise/reality
- `reality/`    — experimental Reality-style carrier (not used by default)
- `fec/`        — adaptive interleaved Reed-Solomon FEC (standalone; see `fec/README.md`)
- `obfs/`       — traffic shaping (length/timing), used by the noise/reality carriers
- `tun/`        — Linux TUN device
- `tune/`       — RAM/CPU-aware kernel tuning applied at every start (`hs2 tune`)
- `cmd/hs2/`    — the binary (run, keygen, version, check, status, tune, config)
- `install/`    — installer script
- `lab/`        — network emulator and benchmark harness (see below)

## Commands

- `hs2 run -c cfg`        — run the tunnel
- `hs2 check -c cfg`      — validate a config (used by the tunnel manager on edit)
- `hs2 status -c cfg [--watch]` — live dashboard: link pattern, throughput, cert
- `hs2 tune -c cfg [--apply]`   — show (and optionally apply) the kernel tuning plan
- `hs2 config -c cfg set|get|unset <key> [val]` — safe JSON-aware config edits
- `hs2 keygen`, `hs2 version`

The daemon also reacts to signals: SIGHUP hot-reloads the TLS certificate
(`systemctl reload hs2`, the certbot deploy-hook) with no dropped connections.

## Adaptive link pool (autopilot)

`engine/autopilot.go` is a pure controller (no locks, sockets or clock) that
decides how many links should be **serving** — taking new connections —
between `min_links` and the ceiling — `max_links`, or with `max_links: 0`
(new installs) an auto ceiling from the server's RAM/cores: one link per 48 MB
of RAM up to 300, never below the 32 / 48 / 64 profile value (1 core: the
profile value; 2–3 cores: at most 128; every carrier alike), see
`tune.RecommendedMaxLinks`; absent = the historical 32. Links beyond that
are **retiring**: no new connections, closed once empty. Each 2 s health tick
`LinkManager.sampleHealth` feeds it per-link throughput, active flows (a
per-stream rate EWMA; idle connections never count) and pressure (the link's
sender blocked by the network: the edge's own writer + TCP_INFO for uploads,
the exit's for downloads, reported over the optional `kindStats` stream).

- **Floor:** `ceil(active flows / per_link)`.
- **Grow:** only when pressed links leave no free link for new flows; a probe
  adds ~25% (50% while probes keep succeeding), arms once the links exist, and
  is kept only if the new links' traffic *added* to the total. A full path
  fails the probe (exponential backoff, capped at 8 min); a probe that no new
  flow reached keeps its links as spares.
- **Full path:** once growth was found not to help, a later gain must last a
  minute before it is kept, and a path found full again at more links with
  no more throughput goes back to the smaller size — on a full path every
  link reads as pressed, so nothing else would take back links a lucky
  probe added (tested for 8 h with ±20% cross-traffic noise).
- **Shrink:** after 60 s below target, step down every 30 s toward what the
  last minute needed (active flows, pressure, peak throughput at 70% of the
  measured per-link capacity), capped by the links the active flows can use.
  A shrink that immediately leaves links short is undone by un-retiring
  (no dials) and held (10 min, doubling). Nothing that holds the size up is
  latched, so an idle pool always returns to `min_links`.

`engine/linkmanager.go` is the actuator: un-retire before dialing, retire the
links that will empty soonest, close empty retiring links (asynchronously, 2
per tick), and close connections idle for `drain_idle_sec` on retiring links.
A link that has received nothing for 12 s (not even the other side's
keepalive or a control reply) is suspect: no new users and not counted as
serving, so a replacement is used at once.

In reverse, only the exit dials, so the edge publishes its serving target down
a pool-control stream (`kindPool`); the exit dials only while it has fewer
slots than the target and retires a slot whose link the edge closed while it
holds more (`exit_pool.go`). A link that arrives while the edge already has its
target is born retiring (and kept 30 s first: it may be replacing a link that
died on the exit's side before this side noticed). Close guards keep an exit that has not yet learned a
lower target, redials what is retired (its `min_links` above the edge's
target) or predates pool control from churning links. All additions are
backward compatible: an older peer closes the unknown streams and the pool
falls back to what that peer supports.

Tests: a flow-level simulator of the whole loop (`engine/autopilot_sim_test.go`,
scenarios in `engine/autopilot_test.go`), actuator and wire unit tests
(`engine/pool_v2_test.go`, `engine/stats_test.go`), and real-TLS integration
tests including mixed versions (`engine/stream_reverse_test.go`,
`engine/stream_v2_test.go`).

## Kernel tuning (`tune/`)

`hs2 tune` detects RAM and cores, picks a low/medium/high profile (buffers,
backlogs, somaxconn), a congestion control (default bbr) and a qdisc (default
fq_codel, with fallback), plus fixed BBR-/multi-IP-friendly sysctls. It is
applied on every `hs2 run` (single source of truth — no static sysctl file) and
overridable via the config `"tuning"` section (`mode` auto|manual|off). Unit
tests in `tune/tune_test.go`. Set `HS2_NO_TUNE=1` to skip applying (the lab does
this so experiments control tuning via `HS2_TUNE_*`).

## Carriers (config `"carrier"`)

All three TLS carriers share one data path, the **stream core**
(`engine/stream*.go`): a user's TCP connection ends on the Iran server and its
bytes ride an smux stream over a pool of TLS links; the kharej server opens
its own connection to the panel. There is no TCP-inside-TCP anywhere.

| carrier  | links                          | hs0 (10.77.0.1/2)      |
|----------|--------------------------------|------------------------|
| `mtcp`   | adaptive pool `min_links`..`max_links` (autopilot) | no |
| `l3mtcp` | adaptive pool                  | yes, as a side channel |
| `tls`    | exactly 1                      | yes, as a side channel |

`"udp": true` (Iran config) also forwards UDP on `forward_ports`; each client
address gets its own stream. The side channel carries hs0 packets (ping,
non-TCP traffic) on one stream per link with a 60 ms queue-time limit.

`noise` and `reality` are older experimental carriers on the packet engine
(`engine/engine.go`) and are not offered by the installer.

## Wire compatibility

v3 is **not** compatible with v2: links authenticate with a channel-bound,
mutual scheme (`tlscarrier/auth.go`) and streams carry a kind byte. Upgrade
both servers. A v3 kharej logs a clear message when a v2 Iran server
connects; a v3 Iran server reports that the kharej server is too old.

## Security model (TLS carriers)

- TLS 1.3 with a real certificate; the client uses a Chrome fingerprint (uTLS).
- The client does **not** validate the certificate chain. Instead both sides
  prove the shared key bound to the TLS exporter of *this* session:
  client tag = HMAC-BLAKE2s(key, nonce, minute, EKM), server tag =
  HMAC-BLAKE2s(key, nonce, EKM). An interceptor has a different EKM on each
  side, so it can neither obtain a link nor impersonate the server; the
  client sends nothing until the server's tag verifies. See `TestMITMRejected`.
- Auth records are padded to HTTP-request/response sizes. The server reads
  only the first TLS record, so a probe gets the cover website at once.
- Link sockets use BBR, `TCP_NOTSENT_LOWAT` and `TCP_USER_TIMEOUT`
  (`tlscarrier/tune_linux.go`), independent of the system defaults.

The Noise core is not layered inside TLS: once TLS is channel-bound and
mutually authenticated, a second AEAD layer adds CPU cost and no security.

## Lab

`lab/` reproduces a long-haul, lossy, throttled path on one Linux machine
(root, iproute2, ethtool, openssl), since stock kernels in containers often
lack `sch_netem`:

- `lab/netem`: userspace L2 bridge between two network namespaces with
  rate, bounded queue, delay, loss and a per-connection policer (DPI-style
  throttling of each single flow).
- `lab/probe`: plays the panel, and on the user side measures bulk
  throughput together with echo latency, new-connection time and UDP echo.
- `lab/run.sh`: one experiment (real hs2 binaries on both sides), one JSON line.
- `lab/sweep.py` / `lab/analyze.py`: run a plan of experiments in parallel
  and summarise medians.

```bash
go build -o /tmp/hs2 ./cmd/hs2
BIN=/tmp/hs2 MODE=mtcp RATE=50mbit DELAY=40ms LOSS=0.005 FLOWRATE=10mbit lab/run.sh
```

Data-path tuning can be overridden for experiments with `HS2_TUNE_NOTSENT`,
`HS2_TUNE_SMUX_FRAME`, `HS2_TUNE_SMUX_STREAMBUF`, `HS2_TUNE_SMUX_SESSBUF` and
`HS2_TUNE_CC`; the defaults in the code are the ones the sweeps chose.
