# hs2 rel69r-rc15p5 — release notes

- Binary `hs2-linux-amd64`, sha256
  `ac76a976279381030a444f57b6c6f8ccb7e0e53dc51a9c3d6c2530d1dc443086`, `hs2 version` shows `[build rel69r-rc15p5]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- Previous GitHub release: **rel69r-rc15p4** (tag `v-rel69r15p4`, binary sha256 `0df46f8e…`, `[build rel69r-rc15p4]`).
- `install.sh`: **unchanged** (the rel69r-rc15p4 installer, sha256
  `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7` in `install.sh.sha256`).
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p5 side next to a rel69r-rc15p4 /
  rc15p3 side (either way round) works.

## For the owner, in short

- **Light users stop seeing 5 s hangs when links go dark** (l499 FIRSTRESCUE + WAITMS): a new connection whose first
  sub went into a dark link is now created from its rescue sub, and new light / call subs avoid links whose control
  ping has waited a second. Lab, a quarter of the links dark 5 s out of every 15 s: light probe failures and samples
  over 2 s 1.5 / 1.7 -> 0 a run, light p99.9 (failures counted as 5 s) 5000 -> 1099 ms (all proven).
- **Calls recover faster** (l495 ACKSKIP + l496 UPDCALL + l498 DARKLIVE): the give-up resend of a call no longer
  resends what the other side already has (resend volume -95 %, proven), and a call's new sub avoids the dead links.
  Same lab mode: runs with a long call stall 4 of 6 -> 1 of 6, call p99 2356 -> 719 ms (n.s.: stalls are all or
  nothing per run).
- **A dead Iran IP is cut twice as fast** (l500 PINGSIL): 20.8 -> 9.2 s (8 pairs, proven); light and crowd not worse.
- **No more repeated requests to the destination** (l502 TOMB, Kharej): since rel69r-rc15p4 a late "creating" sub of
  a connection that had already ended could make the exit dial the destination again and send the request a second
  time (~3 % of light lab probes). Now the exit answers such a sub with a reset. Lab: duplicates 210 -> 0.
- **Rollback switches work**: `HS2_L499_WAITMS=0` / `HS2_L496_UPDCALL=0` used to keep the default; now they turn
  the key off.
- Cost: CPU +1..2.4 % n.s. One counter went up with an Iran IP cut: "every sub died" on Iran 0.5 -> 1.5 per 100 s
  run (proven, small). The lab traced it to an old hedge-drop race (b459 hedge3) that the faster cut (PINGSIL)
  triggers a bit more often on heavy downloads; broken crowd connections, probe failures and calls were not worse
  (n.s.). It is watched in production.

## What changed since rel69r-rc15p4

Source = branch rel69r-rc15p5 `eccb5c9c` (= rel69r-rc15p4 `3e468670` + merges of l499 (l495 ACKSKIP, l496 UPDTIME /
UPDCALL, l499 WAITMS, l499b FIRSTRESCUE), l500 (l497 FRESHPICK off, l498 DARKLIVE, l500 PINGSIL) and l493 (SAFEMOVE
plus experiments, off), the defaults commit, the `envIntDefZero` fix `f1b5c344` and the TOMB part of l502; later
commits add only lab notes). envdef unchanged.

| change | key (default) | side | off |
|---|---|---|---|
| l495 **ACKSKIP**: the cs223 give-up resend leaves out chunks acked on any sub | `HS2_L495_ACKSKIP` (on) | both | `=0` |
| l496 **UPDCALL**: smux time window update every 250 ms of consumed bytes on a call's subs | `HS2_L496_UPDCALL` (250) | both | `=0` |
| l499 **WAITMS**: no light / call sub on a link whose oldest control ping has waited >= 1 s while another link exists | `HS2_L499_WAITMS` (1000) | Iran (edge) | `=0`, never alone |
| l499 **FIRSTRESCUE**: b449's dark open of a connection that has received nothing yet goes as first-or-join | `HS2_L499_FIRSTRESCUE` (on) | Iran (edge) | `=0` |
| l498 **DARKLIVE**: b449 dark / no-sub / target-wait opens carry the LIVEPICK + NEWPICK marks | `HS2_L498_DARKLIVE` (on) | Iran (edge) | `=0` with PINGSIL |
| l500 **PINGSIL**: a path whose answered links all have a control ping unanswered >= 1.5 s with no read since is cut at once (>= 2 other paths answering) | `HS2_L500_PINGSIL` (on), `HS2_L500_PINGSIL_MS` (1500) | Iran (edge) | `=0` with DARKLIVE |
| l493 **SAFEMOVE**: a hard b449 move without a kept copy is held up to 30 s | `HS2_L493_SAFEMOVE` (on), `HS2_L493_SAFEMOVE_MS` (30000) | both | `=0` |
| l502 **TOMB**: tombstone of an ended connection id for 30-60 s; a late creating sub gets an RST | `HS2_L502_TOMB` (on) | Kharej (exit) | `=0` |
| `=0` really turns `HS2_L499_WAITMS` / `HS2_L496_UPDCALL` off (`envIntDefZero`) | - | both | - |

Off and not release settings: `HS2_L496_UPDTIME` (+12 % CPU), `HS2_L497_FRESHPICK`, `HS2_L493_DUPHOLD` / `JOINFRESH` /
`JOINTGT` / `SLOWPRI` / `RXSTALL` / `XS` / `XS_DARK` / `HARD_MS`, `HS2_L502_TOMBCOUNT`, `HS2_L491_CALL`.
`HS2_L500_PINGSIL_MS=0` and `HS2_L493_SAFEMOVE_MS=0` keep their defaults; switch those features with the on/off key.
Still on from rel69r-rc15p4: KEEP, HEDGE, B274LOOP, and everything listed in `RELEASE-rel69r15p4.md`.

What to look for in the log: `l499 waitskip (HS2_L499_WAITMS=1000): first moved=.. · plane .. · firstrescue=..`,
`l498 darklive true opens ..`, `Iran IP .. cut together` (PINGSIL), `safemove held N capped M` and bp / net in the
b449 line, `cs223 gaveup .. KB`, `l502 tomb (HS2_L502_TOMB=true): kept=.. late-creating-subs=.. refused=..`.

## Lab results

Paired ABBA runs, 95 % confidence intervals, `*` = proven; "n.s." = not proven either way. Lab tests only (no
real-WAN lab). A = rel69r-rc15p4 `0df46f8e`, B = rel69r-rc15p5 (all keys of the gate build; TOMB and the `=0`
fix were added after the gate and checked separately). Light = probe 5/s, crowd = 300 light users, calls = 8.
A probe failure counts as 5000 ms in the light tail.

- **Ordinary faults** (6 pairs, a quarter of the links dark 5 s out of every 15 s): light probe failures 1.5 -> 0 *,
  samples > 2 s 1.7 -> 0 *, p99.9 incl. failures 5000 -> 1099 (-3901 [-4415,-3388] *), p50 77.5 / 77.5; calls
  > 3 s 227 -> 49 n.s., p99 2356 -> 719 ms, max 5164 -> 2665 ms; crowd p50 / p99 / p99.9 n.s., broken 0 / 0; burst
  failures 3.5 -> 0 *; give-up resend Iran 297 -> 12 KB *, Kharej 162 -> 0 *; CPU +1.0 / +1.6 % n.s.
- **One Iran IP cut** (8 pairs, one Iran IP blackholed 35 s out of every 45 s): path cut 20.8 -> 9.2 s
  (-11.6 [-14.5,-8.8] *); light p50 / p99 / p99.9 n.s. (-0.0 / -5.9 / -35.2), no failures; crowd p99 -8.2, p99.9
  -4.0 n.s.; calls p99 +21.3 [-5.7,+48.2] n.s., > 3 s 0 / 0; give-up resend Iran 186 -> 12 KB *; CPU +2.4 / +2.0 % n.s.
  The one proven regression: "every sub died" on Iran 0.5 -> 1.5 a run (+1.0 [+0.2,+1.8] *); crowd broken 0.2 -> 0.5
  n.s., missing bytes 0 -> 0.1 n.s.
- **Which key** (ablation, same IP-cut mode): only DARKLIVE + PINGSIL off brings that counter down (-1.0 *, at the
  price of path cut +7.5 s *); FIRSTRESCUE and SAFEMOVE never engaged in this mode. A trace showed a heavy download
  whose Kharej side sent one copy on the hedge sub just before Iran retired it (b459 hedge3 race), not a sub left on
  the dead IP. With **WAITMS off alone**, calls stuck ~20 s in 3 of 8 runs (0 of 8 on rel69r-rc15p4): never turn
  WAITMS off by itself.
- **TOMB** (l502, 6 pairs): light probes that reached the destination twice 210 -> 0; light and calls n.s.
  On the release binary: `l502 tomb … refused=17 / 18` a run, no panic, broken 0, probe failures 0.
- **`=0` fix**: with `HS2_L499_WAITMS=0 HS2_L496_UPDCALL=0` on both sides the log shows `l499 waitskip
  (HS2_L499_WAITMS=0): first moved=0 · plane moved=0` and `l496 updtime 0 upd 0 call false marked 0`.
- **ZDU**: rel69r-rc15p4 -> rel69r-rc15p5 hand-over OK in 1.3 s; the LB drain view showed both processes (links
  14 = own 8 + old 6) and folded the old process's bytes once after it left.
- Release gate: gofmt clean, `go vet` clean, `go test ./...` passed (engine 1147 s on the release commit), one
  `-race` run of `./engine` and `./cmd/hs2` with no data race (`third_party/smux` is its own module and passed
  `-race` in its folder); `lb_menu_test.sh` (38 PASS), `zdu_scripts_test.sh` (95 PASS), `lb_perf_menu_test.sh`
  (23 PASS). `TestRC15p1Defaults` checks every new default; `TestP5ablEnvZeroOff` the `=0` fix.

Release binary: built from `eccb5c9c` with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p5" ./cmd/hs2`
(go1.27.3), static, 19108000 bytes. The public Go source differs from that commit only in redacted addresses (tests
and comments), the published installer and `BUILD.md`, and the left-out `hs2-src/lab/` files (only `lab/netsim` is
kept).

## Rollback

Best: run the rel69r-rc15p4 binary (sha256 0df46f8e…); with ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual
(both are ZDU-capable). The installer is the same for both.

Without a new binary (`Environment=`, both sides), **all together**:
`HS2_L495_ACKSKIP=0 HS2_L496_UPDCALL=0 HS2_L499_WAITMS=0 HS2_L499_FIRSTRESCUE=0 HS2_L493_SAFEMOVE=0
HS2_L498_DARKLIVE=0 HS2_L500_PINGSIL=0`, and on Kharej `HS2_L502_TOMB=0` (independent of the rest). Never turn
`HS2_L499_WAITMS` off alone, and DARKLIVE / PINGSIL only together. To go back to rel69r-rc15p3 behaviour add
`HS2_L491_KEEP=0 HS2_L491_HEDGE=0 HS2_L495_B274LOOP=0`.
