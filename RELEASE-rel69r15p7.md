# hs2 rel69r-rc15p7 — release notes

- Binary `hs2-linux-amd64`, sha256
  `0958f8d1e7055dd8c85d6846f277e9045bfd362d91c65a661b86111ec13d7f15`, `hs2 version` shows `[build rel69r-rc15p7]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- Previous GitHub release: **rel69r-rc15p6** (tag `v-rel69r15p6`, binary sha256 `97511450…`, `[build rel69r-rc15p6]`).
- `install.sh`: **unchanged** (the rel69r-rc15p4 installer, sha256
  `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7` in `install.sh.sha256`).
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p7 side next to a rel69r-rc15p6 side
  works either way round (lab: both mixes inside the A / B range, no panic). Three keys act on Iran only, V6SHARE
  only on the side that dials (the LB config with `"mode":"dial"`, Kharej).

## For the owner, in short

- **Idle connections survive a short Iran IP cut.** Before, when an Iran IP was cut by the LB for a few seconds,
  idle connections whose only sub sat on that IP were reclaimed or died with it (the user's app had to reconnect).
  Now the reclaim waits 30 s (l509 CUTIDLE) and an idle connection stuck on a silent link moves to a live one
  (l511 IDLEMOVE). Lab, full load, one of three Iran IPs cut for 30 s: idle connections lost 17.5 -> 0 a run,
  "every sub died" 17.2 -> 0, with no cost for light probes, crowd, calls or CPU.
- **Calls on a bad Iran IP get a second sub on another IP** (l507 HEDGE) when every live sub of the call rides that
  IP and it looks bad. Lab: crowd p99 unchanged (-0.0 [-5,+5] ms, 10 pairs).
- **IPv6 gets its configured share.** The LB path weight is now computed per Iran address (l508 V6SHARE): a v6-only
  Iran address with one v6 Kharej partner no longer gets half the share of an IPv4 address with two partners
  (production config: IPv6 path share ~6 % -> ~12 %). A lossy v6 path is still cut by auto2.
- The minute `mem:` line now also shows the process memory (`rt rss= heapinuse= heapidle_unrel= goroutines=`).

## What changed since rel69r-rc15p6

Source = branch rel69r-rc15p7 `7055c5b9` (= rel69r-rc15p6 `119da614` + merge p7pre `719e8889` (l507 HEDGE; l505
JRNARROW stays off) + V6SHARE only from l508 (`2cb920ad`; RTTQ and STEERPATH, still under test, are not in) + merge
l511 `b975335a` (includes l509 `62a45487`), defaults on in `7055c5b9`); `5e78de8a` pins two LB tests that check the
old local % x remote % weights to `HS2_L508_V6SHARE=0`; later commits add only lab notes. envdef unchanged.

| change | key (default) | side | off |
|---|---|---|---|
| l507 **HEDGE**: one hedge sub on another Iran IP for a call whose live subs all ride one suspicious Iran IP | `HS2_L507_HEDGE` (on), `HS2_L507_EVERY_MS` (1000) | Iran (edge) | `=0` |
| l508 **V6SHARE**: LB path weights per Iran address | `HS2_L508_V6SHARE` (on) | dialing side (Kharej) | `=0` |
| l509 **CUTIDLE**: 30 s grace before idle connections on an LB-cut link are reclaimed; process memory in `mem:` | `HS2_L509_CUTIDLE_S` (30; 1..600) | Iran (edge) | `=0` |
| l511 **IDLEMOVE**: an idle lite connection on links silent >= 3 s gets a fresh primary sub on a live link | `HS2_L511_IDLEMOVE` (on), `HS2_L511_PER_SEC` (500), `HS2_L511_SIL_MS` (3000) | Iran (edge) | `=0` |

`HS2_L505_JRNARROW` (exit; join resend narrowed to possibly lost chunks) is in the tree but off: lab resent chunks
-72 %, but light probe p99 +132 ms in 6 / 6 pairs. Everything listed in `RELEASE-rel69r15p6.md` stays as it was.

What to look for in the log (Iran, minute line): `l507 hedge same .. sus .. opened ..`, `l509 cutidle 30s held ..`,
`l511 idlemove sil 3s opens .. done .. failed .. refused ..`, and in the `mem:` line
`rt rss=..MB heapinuse=..MB heapidle_unrel=..MB goroutines=..`.

## Lab results

Paired runs, 95 % confidence intervals, `*` = proven; "n.s." = not proven either way. Lab tests only (no real-WAN
lab). A light probe failure counts as 5000 ms. A = rel69r-rc15p6, B = rel69r-rc15p7 with no env (production env files
without extra keys).

- **Per feature, before the merge:**
  - l507 HEDGE (call-on-one-IP series, 12 pairs): call max -181 ms *, calls over 1 s -17.7 (borderline); crowd p99
    over 10 dedicated pairs -0.0 [-5.0,+4.9] ms, calls and probes n.s.
  - l508 V6SHARE (v6 path better, 6 pairs): v6 share 16 -> 29 %, crowd p50 116 -> 79 ms in every pair; a broken v6
    path is still cut.
  - l509 CUTIDLE (full load, 12 s IP cut): idle connections lost 26.8 -> 0, nothing worse; on a 45 s cut the key does
    not engage (that case is l511's).
  - l511 IDLEMOVE (7 pairs, 30 s cut): idle connections lost 16.8 -> 0.14; 1500 idle connections: 515 -> 0, no
    refused opens, CPU +0.14 core during the burst; probes, crowd and calls unchanged.
- **Release gate, IP cut** (3 Iran IPs x 2 Kharej, full load: heavy, 8 calls, crowd 300, probes 5/s, 150 idle
  connections; one Iran IP cut for 30 s; 4 ABBA pairs): idle connections lost 17.5 -> 0 (B 0 in all 4 runs), every
  sub died 17.2 -> 0; probe p50 -0.1 [-0.6,+0.4], p99 -0.9 [-24,+22], p99.9 -485 [-1354,+384], crowd p99 -5 [-49,+39],
  calls p99 +0.7 [-7,+9], CPU Iran -2.0 [-9.5,+5.5] points (all n.s.).
- **Release gate, everyday faults** (netem 37 ms, 0.2 % loss, full load, every 15 s a quarter of the links
  blackholed 5 s and another quarter policed to 16 kb/s; 14 ABBA pairs in two harnesses): no difference proven in
  either direction (10 pairs: p50 -0.0, p99 -29 [-109,+52], p99.9 +548 [-499,+1595], failures +0.3 [-0.2,+0.8],
  crowd p99 +0.8 [-8,+10], calls over 1 s -99 [-731,+534], CPU Iran -1.3 [-4.3,+1.7], RSS n.s.; 4 pairs: p99 -49,
  p99.9 -565, crowd p99 -6.1 [-12.1,+0.0], CPU Iran +1.9 [-1.4,+5.2], n.s.). The new keys barely engage here (hedge
  0..1, idle moves 0..1 a run), as expected: they cost nothing in everyday faults and help on an IP cut.
- **Mixed versions** (one run each): Iran rc15p6 / Kharej rc15p7 and Iran rc15p7 / Kharej rc15p6 both inside the
  A / B range, no panic.
- **ZDU**: rel69r-rc15p6 -> rel69r-rc15p7 hand-over OK in 1.3-1.4 s (with Kharej on rc15p7 and on rc15p6); a user
  connection kept moving data through the whole drain; the LB drain view showed both processes.
- No panic, fatal or data race in any of the 38 load runs.
- Release gate: gofmt clean, `go vet ./...` clean, `go test ./...` passed (engine 1154 s), `-race` of `./engine`
  (1896 s) and `./cmd/hs2` with no data race, `third_party/smux` (its own module) passed `-race` in its folder,
  `install/tests/lb_menu_test.sh` with no FAIL. `TestRC15p1Defaults` and `TestRC15p7V6ShareDefault` check the new
  defaults and that `=0` turns each key off.

Release binary: built from `7055c5b9` with
`go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p7" ./cmd/hs2` (go1.27.3, GOOS=linux GOARCH=amd64,
cgo as for the rel69r-rc15p6 production binary, so it is dynamically linked against the system glibc like that
one), 19206407 bytes. The public Go source differs from that commit only in redacted addresses (tests and comments),
the published installer and `BUILD.md`, and the left-out `hs2-src/lab/` files (only `lab/netsim` is kept).

## Rollback

Per key (`Environment=` drop-in, then restart or ZDU): `HS2_L507_HEDGE=0 HS2_L509_CUTIDLE_S=0 HS2_L511_IDLEMOVE=0`
on Iran, `HS2_L508_V6SHARE=0` on the dialing side (Kharej). Each key can be turned off on its own.

Or run the rel69r-rc15p6 binary (sha256 97511450…): Iran first, then Kharej (the mixed state is safe either way).
With ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable). The installer is the same for both.
