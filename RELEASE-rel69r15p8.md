# hs2 rel69r-rc15p8 — release notes

- Binary `hs2-linux-amd64`, sha256
  `fb8bc3accf8d67bbd1b36c72cc155757c01e4794acdf1b806e96776011220219`, `hs2 version` shows `[build rel69r-rc15p8]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- **The binary is built with cgo and is dynamically linked** against the system glibc (`libc.so.6`,
  `/lib64/ld-linux-x86-64.so.2`), the same as the rel69r-rc15p6 and rel69r-rc15p7 binaries (the rel69r-rc15p6 notes
  call that binary static; it is not). It needs a glibc-based Linux (it does not run on musl / Alpine). A
  `CGO_ENABLED=0` rebuild as in `hs2-src/BUILD.md` gives a static binary from the same source, with a different sha256.
- Previous GitHub release: **rel69r-rc15p7** (tag `v-rel69r15p7`, binary sha256 `0958f8d1…`, `[build rel69r-rc15p7]`).
- `install.sh`: **unchanged** (the rel69r-rc15p4 installer, sha256
  `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7` in `install.sh.sha256`).
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p8 side next to a rel69r-rc15p7 side
  works either way round (lab: both mixes inside the A / B range, no panic, no connection or link lost).

## For the owner, in short

- **Calls no longer stall ~1.2 s when one Iran IP is cut** (l517 CALLDIV). Before, a call's second sub (and hedges,
  raw upgrades, rescues) could land on the same Iran IP as its first one, so cutting that IP stalled the call until
  a new sub was up. Now the extra subs go first to a link on another Iran IP and another Kharej IP. Lab, one of
  three Iran IPs cut for 30 s under full load, 12 pairs: runs with a call stalled > 1 s 5/12 -> 0/12; in ordinary
  multi-IP faults nothing got worse.
- **A call can switch to a live sub on the same path** (l512 SAMEPATH) when only one link of that path is dark.
- **A retiring link is closed only when it is really idle** (l508 RETIRESAFE): the last bytes of a just-ended sub are
  no longer cut off when the LB rebalances (Kharej) or a pool link is retired (Iran).
- **Light connections' hedge sub goes to the fastest path** (l508 HEDGEFAST, Iran) and the exit waits for it in
  proportion to the RTT gap (l514 H8ADAPT, Kharej). Lab with unequal paths: light probe mean -8..-14 ms, p50
  122 -> 100 ms; equal paths: unchanged.
- **Better diagnostics** of refused handshake-sub deaths during an upgrade (l513 UPGDIAG; log / counters only).

## What changed since rel69r-rc15p7

Source = branch rel69r-rc15p8, code `c449720c` (= rel69r-rc15p7 `7055c5b9` + its test pin `5e78de8a`, already in
the rc15p7 release + p8pre `b2c7d44e` (l512 SAMEPATH; ALLDARK / LIVEOPEN off; l513 UPGDIAG) + RETIRESAFE only from
l508 (`82fd7b7e`) + p8b `0fa0e970` (HEDGEFAST from l508f without PICKLIST / RTTQ / STEERPATH / TRACE; H8ADAPT from
l514) + l517 CALLDIV merged in `a38439b2`; defaults on). Older tests that check the previous rules are pinned to the
new key off (`TestDarkcallEvidenceGates` -> `HS2_L512_SAMEPATH=0`; five pool-close tests and
`TestReverseChurnGuard` -> RETIRESAFE off). README note `3e1b61bb`; later commits add only lab notes. envdef unchanged.

| change | key (default) | side | off |
|---|---|---|---|
| l517 **CALLDIV**: extra light subs of a connection go first to a link on an Iran IP and a Kharej IP no live sub of the connection rides | `HS2_L517_CALLDIV` (on) | Iran (edge) | `=0` |
| l512 **SAMEPATH**: darkcall / b342 / xs261 may switch a call to a demonstrably live sub on its dark primary's path | `HS2_L512_SAMEPATH` (on), `HS2_L512_FRESH_MS` (300) | both | `=0` |
| l508g/h **RETIRESAFE**: retiring links close only >= 3 s after their last user sub ended, with nothing unsent / unacked | `HS2_L508_RETIRESAFE` (on), `HS2_L508_RETIRESAFE_MS` (3000) | both | `=0` |
| l508f **HEDGEFAST**: a light connection's hedge sub on the lowest-base-RTT path when its first path is clearly slower | `HS2_L508_HEDGEFAST` (on) | Iran (edge) | `=0` |
| l514 **H8ADAPT**: exit HEDGE8 wait = 20 ms + RTT gap to the hedge's path, at most 40 ms | `HS2_L514_H8ADAPT` (on), `HS2_L514_H8ADAPT_MAX_MS` (40) | Kharej (exit) | `=0` |
| l513 **UPGDIAG**: counters and a bounded log for refused handshake-sub deaths | `HS2_L513_UPGDIAG` (on) | both | `=0` |

`HS2_L512_ALLDARK` and `HS2_L512_LIVEOPEN` (lab) are in the tree but off (no gain in the lab). Everything listed in
`RELEASE-rel69r15p7.md` stays as it was.

What to look for in the log: Iran `l512 samepath ok .. skip ..` (in the `mconn rescue` line), `l508f hedgefast ..`,
`l508h retiresafe pool ..`, `l517 div marks .. both .. iran .. fall ..` (in the `mconn call` line, printed when a
call copy / upgrade happens), `l513 upgdiag ..` and new names in the `b449j_upgsafe` status block; Kharej
`l514 h8adapt ..` and `l508g retiresafe ..`.

## Lab results

Paired runs, 95 % confidence intervals, `*` = proven; "n.s." = not proven either way. Lab tests only (no real-WAN
lab). A light probe failure counts as 5000 ms. A = the previous build, B = the new one, both with no extra env.

- **First five keys together (p8b, against rel69r-rc15p7):** everyday faults (netem 37 ms, 0.2 % loss, full load:
  heavy, 8 calls, crowd 300, probes; every 15 s a quarter of the links blackholed 5 s and another quarter policed to
  16 kb/s), 7 ABBA pairs: probe p50 -0.1 [-0.3,+0.2], p99 +35 [-76,+147], p99.9 -289 [-1088,+510], failures -1.6
  [-3.2,+0.0] (B fewer in 6/7), crowd p99 +3.4 [-3.0,+9.8], calls n.s., CPU Iran -5.0 [-13,+3], RSS Iran -42 MB
  [-80,-3] *. Turning one key off at a time showed no key behind the crowd p99 noise. One Iran IP cut, 3 pairs:
  failures 0, idle connections lost 0, no panic.
- **CALLDIV (l517 + p8c, against p8b):** one Iran IP cut for 30 s under full load (3 Iran IPv4 + 1 IPv6, 2 Kharej
  IPv4 + 1 IPv6), 12 pairs: runs with a call stalled > 1 s A 5/12, B 0/12; 4 pairs of the last series: calls over
  1 s -3.8 (B > A 0/4), call max -465 ms, crowd p99 -5.6, failures 0, idle lost 0, probe p99 +14.2 [-13.4,+41.9]
  (n.s.; -6.1 [-19.6,+7.5] in the earlier 8 pairs, so no consistent direction), CPU n.s. ~97 % of the placements
  landed on another Iran and Kharej IP, fallback 0. Everyday multi-IP faults (6 pairs, two conditions): probe p99
  +0.9 [-2.2,+4.0] / +0.6, crowd p99 -7.9 [-22.2,+6.3] / +0.1, calls and failures unchanged, CPU n.s.
- **Per feature, before the merge:** SAMEPATH 20 pairs: crowd p99 +0.3 ms, no regression; RETIRESAFE 6 vs 6 runs: no
  measurable cost; HEDGEFAST unequal paths: probe mean -8..-14 ms, p50 122 -> 100 ms; H8ADAPT: unequal paths keep
  HEDGEFAST's gain with made / swaps 454 -> 30, equal paths p99 98.3 vs 99.0 ms.
- **Release gate on the final binary `fb8bc3ac`** (A = rel69r-rc15p7 `0958f8d1`, production env files):
  - **ZDU**: rel69r-rc15p7 -> rel69r-rc15p8 hand-over OK in 1.48 s with Kharej already on rc15p8 (the recommended
    order), probation OK, nothing refused / failed / reverted; a user connection kept moving data through the drain
    (2.2 -> 17.7 MB); the LB drain view showed both processes.
  - **Mixed versions** (everyday-fault harness, one run each): Iran rc15p7 / Kharej rc15p8 and Iran rc15p8 / Kharej
    rc15p7 both inside the single-run range of the p8b gate, no panic, no connection or link lost.
  - **300 s everyday-fault run** next to an rc15p7 reference run: p99 +90 ms in that single pair (inside the
    single-run noise: 229..455 ms for both builds in the p8b gate), p99.9, crowd p99, call p99 and dead streams in
    favour of B. All new keys engaged as expected for that harness.
  - No panic, fatal or data race in any load or ZDU run.
- **Tests:** gofmt clean (except two untouched upstream `third_party/utls` files), `go vet ./engine ./cmd/hs2` clean,
  `go test ./engine` (1209 s) and `./cmd/hs2` passed on the release code, targeted `-race` runs for every new key
  passed. Full `go test -race ./engine ./cmd/hs2` on the release code: `./cmd/hs2` ok, `./engine` 1812 s with
  **no data race**, but four tests failed: three `tc` tests because that host's test PATH lacked `/usr/sbin`, and one
  timing test (`TestStatsRoundTripSlowVsFastReader/fast_reader`). Rerun with `/usr/sbin` on the PATH they passed on
  both rc15p8 (`-race` 3/3, plain 1/1) and rc15p7; rc15p8 does not touch that code, so no regression.
  `TestRC15p1Defaults` checks the new defaults and that `=0` turns each key off.

Release binary: built from the release code (README commit `3e1b61bb`) with
`go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p8" ./cmd/hs2` (go1.27.3, GOOS=linux GOARCH=amd64,
`CGO_ENABLED=1`, GOAMD64=v1, the same build settings as the rel69r-rc15p7 production binary per `go version -m`),
**dynamically linked** against glibc like that one, 19255559 bytes. The public Go source differs from that commit
only in redacted addresses (tests and comments), the published installer and `BUILD.md`, and the left-out
`hs2-src/lab/` files (only `lab/netsim` is kept).

## Rollback

Per key (`Environment=` drop-in, then restart or ZDU): `HS2_L508_HEDGEFAST=0 HS2_L517_CALLDIV=0` on Iran,
`HS2_L514_H8ADAPT=0` on Kharej, `HS2_L512_SAMEPATH=0 HS2_L508_RETIRESAFE=0 HS2_L513_UPGDIAG=0` on both sides. Each
key can be turned off on its own.

Or run the rel69r-rc15p7 binary (sha256 0958f8d1…): Iran first, then Kharej (the mixed state is safe either way).
With ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable). The installer is the same for both.
