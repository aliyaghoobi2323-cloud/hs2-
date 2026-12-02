# hs2 rel69r-rc15p4 — release notes

- Binary `hs2-linux-amd64`, sha256
  `0df46f8ebb647cf0d84cfc1d7b3d257ba2ede9d90fac67cad6d082c48609ef0a`, `hs2 version` shows `[build rel69r-rc15p4]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- Previous GitHub release: **rel69r-rc15p3** (tag `v-rel69r15p3`, binary sha256 `e67e050a…`, `[build rel69r-rc15p3]`).
- `install.sh`: **updated** (the l494 LB drain view; see below). sha256 `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7`
  in `install.sh.sha256`. The live LB screen (`hs2-menu lb`, `hs2-menu-lb`, menu 3 → l) comes from the installer,
  so update both the binary and `hs2-menu` to see the drain view.
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, Kharej first, then Iran), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p4 side next to a rel69r-rc15p3 /
  rc15p1 side (either way round) works.

## For the owner, in short

- **Nothing breaks when one Iran IP goes dark** (l491 KEEP + HEDGE): data written just before an Iran IP went dark
  could be dropped from the resend store, and a light connection's backup (hedge) sub could ride the same Iran IP
  as its main one. Now the data stays resendable and the backup sits on another Iran IP. Lab, one Iran IP
  blackholed 35 s out of every 45 s: broken crowd connections 9.0 -> 0 a run and missing bytes 8.8 -> 0 a run
  (both proven), "every sub died" on Iran 1.5 -> 0.
- **Fewer wasted reopens for calls** (l495 B274LOOP): a call waiting out its open backoff no longer spins a ~20 ms
  reopen loop. Lab: those log lines 5050 -> 34 a run; no light or call metric worse.
- **The LB screen stays right during a zero-downtime upgrade** (l494): during the drain it used to show only the new
  process (about a third of the real load) and TOTAL restarted at 0. Now the old process is counted and named, and
  TOTAL counts from the last cold start.
- Cost: none proven. CPU n.s. in both lab modes; the only trend was light p99 +21.6 ms n.s. with an IP cut (12-pair
  recheck: +0.9 ms n.s.; with ordinary faults the same metric was -16.2 ms).

## What changed since rel69r-rc15p3

Source = branch rel69r-rc15p4 `3e468670` (= rel69r-rc15p3 `5a481ff2` + l491 `37c0b675` + l494 `480ff107` + the
B274LOOP / ACKSKIP part of l495 + defaults commit `dbbba27f`; later commits add only lab notes). envdef unchanged.

| change | key (default) | side | off |
|---|---|---|---|
| l491 **KEEP** (KEEPPROOF): the 1 s sweeper's TCP look no longer drops a sub's kept chunks while its link still has unacked bytes and read nothing for the keep age | `HS2_L491_KEEP` (on) | Iran (edge) | `=0`, or `HS2_L491=0` |
| l491 **HEDGE** (APART): a light connection's hedge sub is placed on an Iran IP none of its other live subs ride (none usable = pick unchanged) | `HS2_L491_HEDGE` (on) | Iran (edge) | `=0`, or `HS2_L491=0` |
| l491 APART for call subs (lab) | `HS2_L491_CALL` (off) | Iran (edge) | - |
| l495 **B274LOOP**: a one-sub call in its open backoff no longer asks b274 for its second sub and passes the call budget on every manager wake | `HS2_L495_B274LOOP` (on) | both | `=0` |
| l495 ACKSKIP: the cs223 give-up resend leaves out chunks acked on any sub (lab, still under test) | `HS2_L495_ACKSKIP` (off) | both | - |
| l494 **LB view across a ZDU drain** (status + installer): old process's rows in `/run/hs2/<cfg>.status.draining.json`, summed into `lb_paths_all` / `lb_total_all` / `lb_drain`; byte totals of finished processes in `/run/hs2/<cfg>.lbcarry.json` since `lb_since` | - | both | - |

Unchanged from rel69r-rc15p3 and still on: CALLDETECT, FRESHBACK, the HS2_L480 family (STICK, LIVEPICK, NEWPICK,
FASTOPEN, TAILRES, PAIRSK), CALLOPEN, the light-user hedge, PACEFIX, PICKCAP=2 + CAPLAT, DRAINFAST, DRAINSMOOTH,
UPGSAFE and the other b449 fixes.

### Installer

`install.sh` (root file == `hs2-src/install/install.sh`) = the published rel69r-rc15p3 installer (`60404d42…`) + the
l494 delta. The source branch's installer does not have the published live-screen rework (main / paths / matrix /
Kharej views), so the l494 hunks were ported onto the published screen by hand:

- the screen uses `lb_paths_all` / `lb_total_all` when the status has them (old + new process), else `lb_paths` /
  `lb_total` as before;
- every view prints a yellow line under the header while an old process drains:
  `incl. draining old process (pid N): L links, U users, ↓ D  ↑ U Mbit/s, until HH:MM`;
- a path only the old process still has reads `old process only, draining` (`old process` in the main table);
- LINKS live/target is checked against the new process's links alone (the target is the new process's);
- TOTAL D/U counts from `lb_since` (the last cold start): the date is in the column head and the legend;
- uninstall also removes `/run/hs2/*.status.draining.json` and `/run/hs2/*.lbcarry.json`.

Without a drain the screen is unchanged. The first ZDU hand-over from rel69r-rc15p3 or older does not show the old
process (that binary does not write the draining file); from the next hand-over on it does. `hs2 status` /
`hs2 lb show --status` (binary side) show the same summary line.

## Lab results

Paired ABBA runs (4 pairs per mode, both modes at once on separate CPUs), 95 % confidence intervals, `*` = proven;
"n.s." = not proven either way. Lab tests only (no real-WAN lab). A = rel69r-rc15p3 `e67e050a`, B = rel69r-rc15p4.

- **One Iran IP cut** (one Iran IP blackholed 35 s out of every 45 s): crowd broken 9.0 -> 0.0 (-9.0 [-11.9,-6.1] *),
  missing bytes 8.8 -> 0 *, every-sub-died Iran 1.5 -> 0, Kharej 2.2 -> 0.8; light p50 +0.1 n.s., p99 +21.6
  [-2.5,+45.6] n.s., p99.9 -6.2 n.s., probe failures 1.2 -> 0; crowd p50/p99/p99.9 n.s.; calls n.s., no stalls or
  reconnects; CPU n.s. KEEP held chunks 181 a run and HEDGE moved 568 a run (both engaged; A: 0).
- **Ordinary faults** (a quarter of the links dark 5 s out of every 15 s): crowd broken 0 / 0, late 13 -> 9 n.s.;
  light p99 -16.2 n.s., p99.9 2199 -> 504 n.s.; call p99 2845 -> 1472 n.s.; no stalls; CPU n.s.
- **B274LOOP** (lab3, l495): `b274 reopen` / `upgrade to dual` lines 5050 -> 34 a run *, no light or call metric worse.
- **ZDU** (lab2, loopback, one user held at ~200 KB/s, 75 s drain): rel69r-rc15p3 -> rel69r-rc15p4 hand-over OK in
  1.8 s; rel69r-rc15p4 -> rel69r-rc15p4: within 5 s of the hand-over the status showed all links 12 = own 8 + old 4,
  the old process's user and drain end; after the old process left, its bytes were folded once and the totals kept.
- Release gate on `dbbba27f`: gofmt clean, `go vet` clean, `go test ./...` passed (engine with a 40 min timeout;
  three `TestQShaper*OnKernel` needed `tc` in PATH and passed with it), one combined `-race` run of `./engine` and
  `./cmd/hs2` passed with no data race; `lb_menu_test.sh` (38 PASS), `zdu_scripts_test.sh` and
  `lb_perf_menu_test.sh` passed on the branch installer. `TestRC15p1Defaults` checks the new defaults.

Release binary: built from `dbbba27f` with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p4" ./cmd/hs2`
(go1.27.3), static, 19038368 bytes. The public Go source differs from that commit only in redacted addresses (tests
and comments), the published installer and `BUILD.md`, and the left-out `hs2-src/lab/` files (only `lab/netsim` is
kept).

Rollback to rel69r-rc15p3 behaviour: `HS2_L491_KEEP=0 HS2_L491_HEDGE=0 HS2_L495_B274LOOP=0` (both sides; either side
alone is safe), or run the rel69r-rc15p3 binary (sha256 e67e050a…). If ZDU is on, hand over to the older binary
with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable). The rel69r-rc15p3 installer (`60404d42…`) works with
either binary; the new one shows the drain view only with a rel69r-rc15p4 binary.
