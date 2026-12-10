# hs2 rel69r-rc15p9 — release notes

- Binary `hs2-linux-amd64`, sha256
  `3ec136bebb39b7f6390187c9f261b886bdb0fc5491bc8f2130ffc4fba7214509`, `hs2 version` shows `[build rel69r-rc15p9]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name; a second build
  from the release commit gave the same sha256).
- **The binary is built with cgo and is dynamically linked** against the system glibc (`libc.so.6`,
  `/lib64/ld-linux-x86-64.so.2`), the same as the rel69r-rc15p6..rc15p8 binaries. It needs a glibc-based Linux (it
  does not run on musl / Alpine). A `CGO_ENABLED=0` rebuild as in `hs2-src/BUILD.md` gives a static binary from the
  same source, with a different sha256.
- Previous GitHub release: **rel69r-rc15p8** (tag `v-rel69r15p8`, binary sha256 `fb8bc3ac…`, `[build rel69r-rc15p8]`).
- `install.sh`: **unchanged** (the rel69r-rc15p4 installer, sha256
  `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7` in `install.sh.sha256`).
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p9 side next to a rel69r-rc15p8 side
  works either way round (lab: no panic, connections fine in both mixes).

## For the owner, in short

- **A destination reset now reaches the user as a reset** (l528 RSTFLUSH, Kharej). Before, the exit's
  end-of-connection sweep often closed the subs before the RST record went out, and Iran saw `every sub died`
  instead. Lab (a destination resetting ~20 connections/s): Iran `every sub died` 690 -> 0, `reset by peer`
  493 -> 1178; what the user gets is unchanged (a reset either way), the logs are now right.
- **Light requests start a little sooner** (Kharej): the exit waits 8 ms instead of 20 ms for a hedged connection's
  first sub. Lab, equal paths: light probe p99 99.8 -> 88.1 ms; unequal paths unchanged.
- **A retiring link can no longer be held forever** (l530): RETIRESAFE's wait for unsent / unacknowledged socket
  bytes is capped at 30 s.
- **Better diagnostics** (log / status only): why connections end with an RST (`l527 rstcause`), a census of calls
  with no rescue candidate (l522 nocand), configured vs actual per-Iran-address LB share (`v6share`), CALLDIV totals,
  and upgrade deaths where the exit had no connection (`l523_seen`).
- Several lab features ship **off**: LITEFAST and SLOWH8 (better mean, slightly worse p99 in the lab), SPARECAP,
  UPGFAST and the l525 trace.

## What changed since rel69r-rc15p8

Source = branch rel69r-rc15p9, code `3b96ab5a` (= rel69r-rc15p8 `0c9e68b1` + p9pre `c1b5f572` (l522, l523, l530) +
merge l528 `4c9db051` (l527 counters, l528 RSTFLUSH, `tun_finrace`) + merge l529 `a2685ced` (l525 TRACE, l526
LITEFAST, HEDGE8_MS 8, l529 SLOWH8) + gofmt `63992806` + README `dded7dc7` + test allow-list `7d6cfc13`; the other
commits add only lab notes). envdef unchanged. `TestRC15p1Defaults` checks every new default.

| change | key (default) | side | off |
|---|---|---|---|
| l528 **RSTFLUSH**: RST-pending subs close only after their writer sent the RST record (at most 1 s) | `HS2_L528_RSTFLUSH` (on) | Kharej (exit) | `=0` |
| exit hedge wait 20 -> 8 ms | `HS2_LITE_HEDGE8_MS` (8) | Kharej (exit) | `=20` |
| l530 bound on the RETIRESAFE inflight hold | `HS2_L508_RETIRESAFE_MAX_MS` (30000) | both | `=0` (no bound) |
| l527 rst-cause counters (`l527 rstcause` line, `tun_finrace`) | always on | both | — |
| l523 v6share status block and log line; `l517_calldiv` totals; `l523_seen` / `l523_noconn` | `HS2_L523_V6LOG` (on) | both (LB only) | `=0` |
| l522 SPARECAP: no sparepath spare dial while the pool is above the edge's target | `HS2_L522_SPARECAP` (off), `HS2_L522_SPARECAP_PCT` (0) | Kharej (exit) | default off |
| l523 UPGFAST: end a connection at the first refused raw-upgrade handshake sub | `HS2_L523_UPGFAST` (off) | Iran (edge) | default off |
| l526 LITEFAST / l529 SLOWH8 / l525 TRACE (lab) | `HS2_L526_LITEFAST`, `HS2_L529_SLOWH8` (`_MS` 2), `HS2_L525_TRACE` (all off) | Iran / Kharej / both | default off |

Everything listed in `RELEASE-rel69r15p8.md` stays as it was. The smux fork gains a read-only `Stream.PeerFin()`.

What to look for in the log: Kharej `rstkeep=N` on the `b322:` mem line, `l527 rstcause ..`, `b466 hedge8: .. waits
8ms`, ` · l522 nocand alone .. sameip ..` on the darkcall line, `capped=` on the `l508g retiresafe` line; Iran
`l508h retiresafe pool .. capped=..`, `l523 upgfast ..` (only when it happens); both sides `l523 v6share ..` (LB only,
when the figures change).

## Lab results

Lab tests only (no real-WAN lab). A = rel69r-rc15p8 `fb8bc3ac`, B = rel69r-rc15p9 `3ec136be`, both with no extra env.
Everyday-fault harness: netem 37 ms ±1.5, 0.2 % loss, crowd 300, 8 calls, 4 heavy x 2.5 MB/s, bursts, probes; every
15 s a quarter of the links blackholed 5 s and another quarter policed to 16 kb/s; 300 s per run.

- **Release gate, 7 same-build runs + 4 mixed runs:** probe p50 77.7..77.9 ms in every run; probe p99 A 252 / 451 /
  254 / 223, B 441 / 296 / 398 (paired: worse, better, worse; Mann-Whitney one-sided p ~0.2, inside the single-run
  noise of 229..455 ms seen for rc15p8 before); call p99 A 3407 / 2304 / 4124 / 4336, B 4047 / 2118 / 3052 (not
  worse); calls over 1 s, burst failures and call stall / reconnect (0) equal; heavy EOF / open failure 0 everywhere.
  Heavy stall events (distinct): A 4 / 0 / 2 / 3, B 6 / 6 / 5 — the only figure slightly higher on B (~+3 events in
  300 s under blackholes), no EOF, no effect on calls or probes; watched after deploy.
- **Mixed versions:** Iran rc15p8 + Kharej rc15p9 and Iran rc15p9 + Kharej rc15p8: no panic, connections and links
  fine (143 links), inside the range above.
- **1-hour soak** (p9pre against rc15p8, same faults): no panic / fatal, links 143 / 143, probe p99 408.6 vs 431.4,
  call p99 3196 vs 3135, crowd p99 172.0 vs 169.3, burst failures 84 vs 81, heavy stall 9 vs 5, CPU and RSS
  trend alike.
- **Per feature, before the merge:** RSTFLUSH (destination resetting ~20 connections/s): Iran `every sub died` 690 -> 0,
  `reset by peer` 493 -> 1178, user outcome unchanged, mixed versions fine; HEDGE8_MS 8 (equal paths): light probe p99
  99.8 -> 88.1 ms, made-by-hedge unchanged; LITEFAST: calls mean 107 -> 77 ms but probe p99 +5..+7 ms, so off;
  LITEFAST + SLOWH8: probe p99 128.6 -> 126.8, mean -9 ms, but p99.9 +23 ms, so off.
- **Tests:** gofmt clean (except two untouched upstream `third_party/utls` files), `go vet ./engine ./cmd/hs2` clean,
  `go test ./cmd/hs2` ok, `third_party/smux` ok, full `go test ./engine` passed after one test-only fix (a static
  test flagged the lab-only l525 trace's intended wall-clock timestamps; `l525_trace.go` was added to its allow-list,
  the binary is unchanged), targeted `-race` runs on `./engine` (every new key) and `./cmd/hs2`: no data race.

Release binary: built from the release code with
`go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p9" ./cmd/hs2` (go1.27.3, GOOS=linux GOARCH=amd64,
`CGO_ENABLED=1`, GOAMD64=v1, the same build settings as the rel69r-rc15p8 binary per `go version -m`),
**dynamically linked** against glibc like that one, 19316999 bytes. The public Go source differs from that commit
only in redacted addresses (tests and comments), the published installer and `BUILD.md`, and the left-out
`hs2-src/lab/` files (only `lab/netsim` is kept).

## Rollback

Per key (`Environment=` drop-in, then restart or ZDU): `HS2_L528_RSTFLUSH=0` and `HS2_LITE_HEDGE8_MS=20` on Kharej,
`HS2_L508_RETIRESAFE_MAX_MS=0` on both sides, `HS2_L523_V6LOG=0` on both sides. Each key can be turned off on its
own.

Or run the rel69r-rc15p8 binary (sha256 fb8bc3ac…): Iran first, then Kharej (the mixed state is safe either way).
With ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable). The installer is the same for both.
