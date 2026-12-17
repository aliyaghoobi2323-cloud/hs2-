# hs2 rel69r-rc15p12 — release notes

- Binary `hs2-linux-amd64`, sha256
  `59d92c48d427c531c6b92128832c131a1080769fadc0a0f1e430c52215e0c50d`, `hs2 version` shows `[build rel69r-rc15p12]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- **The binary is built with cgo and is dynamically linked** against the system glibc (`libc.so.6`,
  `/lib64/ld-linux-x86-64.so.2`), the same as the rel69r-rc15p6..rc15p9 binaries. It needs a glibc-based Linux (it
  does not run on musl / Alpine). A `CGO_ENABLED=0` rebuild as in `hs2-src/BUILD.md` gives a static binary from the
  same source, with a different sha256.
- Previous GitHub release: **rel69r-rc15p9** (tag `v-rel69r15p9`, binary sha256 `3ec136be…`, `[build rel69r-rc15p9]`).
  This release covers three release candidates that ran in production in between: rel69r-rc15p10, rel69r-rc15p11
  and rel69r-rc15p12 (plus the small rel69r-rc15p9a default change).
- `install.sh`: the rel69r-rc15p4 installer with **comments only** changed (the auto link ceiling is now described
  as one link per 32 MB of RAM, at most 500); no code change. sha256
  `3e0db8b72f85ee691f92be7c550337402f3db454cb3830929319bcb90e899995` in `install.sh.sha256`.
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*). A config with
  `"max_links": 0` (auto) gets the higher ceiling on its next start; a fixed number stays as it is.
- **No wire change**: no new record type, header or capability bit. Mixed pairs work either way round (lab:
  rc15p10/rc15p11 and rc15p11/rc15p12 both ways; production: rel69r-rc15p9 next to rel69r-rc15p12 during the ZDU
  handover of tunnel 2). With a mixed pair the link ceiling is the lower of the two sides.

## For the owner, in short

- **Heavy downloads survive a stuck or cut path much better** (rc15p11, rc15p12). A heavy connection keeps its last
  outside sub alive and is never left with zero live subs (lab: stuck b449 primaries 146 -> 42, stuck-to-the-end
  1 -> 0); the sender keeps recent heavy bytes in a bounded rescue ring and moves a stuck primary's queued chunks to
  a fresh sub on another link instead of resetting the connection (lab: heavy cuts 6 -> 0, the two remaining cut
  kinds 2 -> 0 and 5 -> 0). Light users and calls: no measurable change.
- **Bigger servers can open more links** (rc15p10): the auto ceiling is one link per 32 MB of RAM, at most 500
  (was 48 MB, at most 300). A connection storm with 500 links used to make link picks nearly quadratic; the avoid
  list is now indexed in a map (lab storm: pick queue 21 s -> 69 ms, light probe p99 941 -> 175 ms).
- **Less lock contention under load** (rc15p11): link skip-picks run under a read lock, a smux session error wakes
  each stream on its own, and queued smux frames go out in one write (lab 16k connections: Iran lock wait several
  times lower, write syscalls Iran -14 %, Kharej -24 %, storm recovery p99 4.5-4.7 s vs 4.9-5.8 s).
- **Light requests**: LITEFAST (first sub on the fastest path) and SLOWH8 (short exit hedge wait on a clearly slow
  path) are now on (rc15p9a). A new log line `l532 ttfb` (Iran, once a minute) shows light-user time to first byte.
- Kharej: the b331 sparepath spare is no longer dialed while the pool is more than 25 % over the edge's target.
- Memory: Iran RSS a little higher under heavy load (bounded ring; lab ~+89 MB, production stable).

## What changed since rel69r-rc15p9

Source = branch rel69r-rc15p12, code `a9cf9228` (HEAD `2247b4f9` adds only lab notes):

- **rc15p9a** `a86d1cdc` / `ec62d63f`: `HS2_L526_LITEFAST` and `HS2_L529_SLOWH8` on by default.
- **rc15p10**: l534 `1696f182` (`HS2_L522_SPARECAP` on, `_PCT` 25), l531 `432bf94c` (auto ceiling 500,
  `LinkRAMPerLinkMB` 32), l532 `1c931edf` (`HS2_L532_TTFB`), l536 `17a49c55` (`HS2_L536_AVOIDSET`), tests and README
  `539b5550` / `6a7a7f30`.
- **rc15p11**: `7dd60397` (heavy-rescue keys of l537..l550, all off), `ef5b277a` (`HS2_L539_SKIPFAST`,
  `HS2_L542_SESSWAKE`, `HS2_SMUX_SENDBATCH=1` on), `91281e9d` (`HS2_L537_IDLEHOLD`, `HS2_L549_LIVEOPEN`,
  `HS2_L537_LASTSUB` with `HS2_L540_LASTOPEN`, `HS2_L550_HSPOOL` on), `c145a787` (line endings of one test).
- **rc15p12**: l553 `8bc43647` (`HS2_L553_KEEPADAPT`), l554 `d0444716` / `bb48ebf2` / `b7e302b2` / `e848c3c6`
  (`HS2_L554_MOVEQ`), `a9cf9228` (`HS2_L543_HEAVYKEEP`, `HS2_L553_KEEPADAPT`, `HS2_L554_MOVEQ` on;
  `HS2_L546_DUPRATE` stays off).

envdef unchanged. `TestRC15p1Defaults` checks every new default.

| change | key (default) | side | off |
|---|---|---|---|
| lite fast path / exit slow-hedge cut | `HS2_L526_LITEFAST` (on), `HS2_L529_SLOWH8` (on, `_MS` 2) | Iran / Kharej | `=0` |
| auto link ceiling 500, one link per 32 MB of RAM | `max_links: 0` | both | a fixed `max_links` |
| spare cap with 25 % slack | `HS2_L522_SPARECAP` (on), `HS2_L522_SPARECAP_PCT` (25) | Kharej (exit) | `=0` |
| light-user TTFB histograms, `l532 ttfb 60s` line (log only) | `HS2_L532_TTFB` (on) | Iran | `=0` |
| map-indexed avoid / skip list (same pick) | `HS2_L536_AVOIDSET` (on) | both | `=0` |
| `pickSkip` under the read lock | `HS2_L539_SKIPFAST` (on) | Iran | `=0` |
| per-stream smux session wake | `HS2_L542_SESSWAKE` (on) | both | `=0` |
| smux send batching | `HS2_SMUX_SENDBATCH` (1) | both | `=0` |
| heavy last-sub rescue | `HS2_L537_IDLEHOLD`, `HS2_L549_LIVEOPEN`, `HS2_L537_LASTSUB` + `HS2_L540_LASTOPEN`, `HS2_L550_HSPOOL` (on) | Iran | `=0` each |
| heavy rescue ring (6 MB per connection, global budget RAM/10) | `HS2_L543_HEAVYKEEP` (on), `HS2_L543_KEEP_MB` (6), `HS2_L543_BUDGET_MB` | sender (both) | `=0` |
| adaptive ring cap (up to 16 MB while under half the budget is spent) | `HS2_L553_KEEPADAPT` (on), `HS2_L553_KEEP_MAX_MB` (16) | sender (both) | `=0` |
| queued-chunk move on a b449 hard move | `HS2_L554_MOVEQ` (on) | sender (both) | `=0` |
| in the build, off | `HS2_L540_DUPPRIM`, `HS2_L546_DUPRATE`, `HS2_L550_IDLELAST`, `HS2_L550_ZEROLIVE` | — | default off |

Everything listed in `RELEASE-rel69r15p9.md` stays as it was, except that LITEFAST, SLOWH8 and SPARECAP (off there)
are now on. The smux fork gains the per-stream session wake and send batching.

What to look for in the log: Iran `l532 ttfb 60s ..` (once a minute), `l537 lastsub: idle second sub N kept ..`,
`l539: fast= retry= fallback=` on the status line; both sides `l543 on true ..`, `moveq on true`, `l553 adapt on ..`
and `l554 moveq ..` on the `rescue-rec` line; Kharej `l522 sparecap pct 25 refused N` on the darkcall line.

## Lab results

Lab tests only (no real-WAN lab). Everyday-fault harness: netem 37 ms ±1.5, 0.2 % loss, crowd 300, 8 calls,
4 heavy x 2.5 MB/s, bursts, probes 22/s; every 15 s a quarter of the links blackholed 5 s and another quarter
policed to 16 kb/s; 240-300 s per run; ABBA order on two slots; exact two-sided Mann-Whitney per figure.

- **rc15p10 gate** (A = rc15p9a, B = rc15p10 before l536, 6 vs 6): no regression in probe, heavy, `every sub died`,
  CPU or RSS (all p > 0.15); calls better on B (call p90 390 -> 178 ms, p = 0.026), not attributed to the release
  (none of its changes acts on calls in this harness). **Second gate** with l536 (final rc15p10, 4 vs 4): probe p90
  90.1 -> 86.9 ms (p = 0.029), everything else equal; heavy stall 2 vs 4.5 events (p = 0.26, equal in the first
  gate), watched in production. Storm repeat on lab1 (rc15p9a with ceiling 300 vs rc15p10 with 500): light probe
  p99 184-577 -> 173-218 ms, capwait 0.57-1.64 s -> 66-155 ms, global stalls 0 / 7 / 7 -> 0.
- **rc15p11 gate** (A = rc15p10, B = rc15p11), three rounds: 12 vs 12 ABBA, no call figure significantly different;
  heavy stall lower on B (p = 0.032). Two call failures in 12 B runs (0 in 12 A runs, Fisher p = 0.48) were traced:
  an arm with every rc15p11 key off failed 2 of 4 runs too, so the failure kind is in the base code, not in the new
  keys; turning the heavy-rescue keys off made the call tail worse (call p99 p = 0.010 vs A). Mixed pairs
  rc15p10/rc15p11 both ways: no panic, no failed call. Per feature before the merge: l545 16k connections
  (SKIPFAST + SESSWAKE): Iran lock wait 1494-2495 -> 442-598 s, capwait max ~710 -> 122-314 ms; l548 SENDBATCH:
  write syscalls Iran -14 %, Kharej -24 %, steady probe p99 / p999 better; rc15p11 8-pair series: b449 stuck
  146 -> 42 (p = 0.002), stuck-to-the-end 1 -> 0.
- **rc15p12 gate** (A = rc15p11, B = rc15p12, 6 vs 6, TT 240): no figure significantly worse (all p >= 0.17): probe
  p50 / p90 77.7 / 84.3 vs 77.7 / 84.7 ms, call p99 3503 vs 3873 ms (p = 0.59), call p99.9 6353 vs 6182, call
  failures 0 / 6 vs 0 / 6, heavy reset 0 vs 0, CPU equal, Iran RSS 817 vs 1005 MB (p = 0.39, bounded). Mixed ZDU
  pairs rc15p11/rc15p12 both ways: 143 links start to end, no failed call, no heavy reset, no panic. Per feature:
  HEAVYKEEP heavy cuts 4 -> 0 (10 pairs) and 6 -> 0 over two series, KEEPADAPT ring-cap kind 2 -> 0 (9 pairs),
  MOVEQ r12B kind 5 -> 0 (10 runs); latency and CPU equal.
- **Tests:** full `go test ./...` green for rc15p10 and rc15p11 (engine ~1230 s each), targeted `-race` runs on
  every new key (`./engine`, `./envdef`, `./tune`, `./cmd/hs2`, `third_party/smux`): no data race; rc15p12
  `go test`, `go vet` and `-race` green; gofmt clean except two untouched upstream `third_party/utls` files.

## Production

Tunnel 1: rel69r-rc15p10 from 2026-12-15 (Kharej 21:11, Iran 22:13 UTC), rel69r-rc15p11 from 2026-12-16 (12:11 /
13:13 UTC), rel69r-rc15p12 from 2026-12-16 21:23 / 21:27 UTC. Tunnel 2: rel69r-rc15p9 -> rel69r-rc15p12 on
2026-12-16 22:11 / 22:15 UTC. Since then all four services run these exact bytes (`59d92c48`) with no panic;
HEAVYKEEP / MOVEQ report `on true` in the Kharej log; Kharej RSS falls back at night (no leak).

## Release binary

Built for production from the release code with
`go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p12" ./cmd/hs2` (go1.27.3, GOOS=linux GOARCH=amd64,
`CGO_ENABLED=1`, GOAMD64=v1, the same build settings as the rel69r-rc15p9 binary per `go version -m`),
**dynamically linked** against glibc, 19378439 bytes.

A rebuild from the published `hs2-src` with the same command and toolchain gives a binary that differs **only in
the Go build ID and the GNU build-id note** (60 bytes in the ELF notes; `go version -m` identical; every other byte
the same). The published source has production addresses redacted, and two of those redactions are in comments of
package main (`cmd/hs2/lbauto6.go`, `cmd/hs2/lbmenu.go`); the Go build ID hashes the main package's source files,
comments included. With the unredacted comments the same command gives exactly `59d92c48`. The public Go source
differs from the production commit only in redacted addresses (tests and comments), the published installer and
`BUILD.md`, and the left-out `hs2-src/lab/` files (only `lab/netsim` is kept).

## Rollback

Per key (`Environment=` drop-in, then restart or ZDU): `HS2_L543_HEAVYKEEP=0`, `HS2_L553_KEEPADAPT=0`,
`HS2_L554_MOVEQ=0` (both sides) restore rel69r-rc15p11; `HS2_L539_SKIPFAST=0` (Iran), `HS2_L542_SESSWAKE=0`,
`HS2_SMUX_SENDBATCH=0` (both), `HS2_L537_IDLEHOLD=0`, `HS2_L549_LIVEOPEN=0`, `HS2_L537_LASTSUB=0`,
`HS2_L550_HSPOOL=0` (Iran) restore rel69r-rc15p10; `HS2_L522_SPARECAP=0` (Kharej), `HS2_L532_TTFB=0` (Iran),
`HS2_L536_AVOIDSET=0` (both) and a fixed `max_links` undo rc15p10; `HS2_L526_LITEFAST=0` (Iran) and
`HS2_L529_SLOWH8=0` (Kharej) undo rc15p9a. Each key can be turned off on its own.

Or run the rel69r-rc15p9 binary (sha256 3ec136be…): Iran first, then Kharej (the mixed state is safe either way).
With ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable). The installer differs only in
comments.
