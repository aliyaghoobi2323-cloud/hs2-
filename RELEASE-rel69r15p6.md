# hs2 rel69r-rc15p6 — release notes

- Binary `hs2-linux-amd64`, sha256
  `97511450e15b939e2926c55119d4faa85d67fa8cf92c6a469896a0ff1f9dd0a7`, `hs2 version` shows `[build rel69r-rc15p6]`
  (the exact production bytes, published unchanged, so the stamp keeps the release-candidate name).
- Previous GitHub release: **rel69r-rc15p5** (tag `v-rel69r15p5`, binary sha256 `ac76a976…`, `[build rel69r-rc15p5]`).
- `install.sh`: **unchanged** (the rel69r-rc15p4 installer, sha256
  `14a1175b4f18706047675f8bafbcf1a68c378b05edd2bbbf63c79ff5210599b7` in `install.sh.sha256`).
- **Config files: no change needed.** Upgrade as usual (`bash install.sh upgrade`, **Kharej first, then Iran**), or
  with a zero-downtime handover if you turned ZDU on (README → *Zero-downtime upgrade*).
- **No wire change**: no new record type, header or capability bit. A rel69r-rc15p6 side next to a rel69r-rc15p5 side
  (either way round) works; the full gain needs both sides on rel69r-rc15p6, because Kharej keeps the 800 ms replay
  window the rescue sub uses.

## For the owner, in short

- **Light users stop waiting seconds for the first byte when a link goes dark or slow.** A new light connection
  (a page, an API call, a message) that gets no answer is now rescued early on another link, and the rescue carries
  the request again from byte 0:
  - l502 EARLY: after 350 ms, when every link the connection rides is read-silent and in TCP retransmit (a
    blackholed link);
  - l501 FIRSTBYTE: after 400 ms without a response byte, on a link without unanswered writes (a slow or policed
    link that shows no sign of being dark).
  At most one rescue per connection.
- Lab (a quarter of the links blackholed, another quarter policed to 16 kb/s, full load, 10 ABBA pairs): light p99.9
  (failures counted as 5 s) -2556 ms, max -2710 ms, light samples over 1 s -4.8 a run (all proven); light p50 / p90 /
  p99, calls, crowd and CPU unchanged (n.s.).
- Cost: about 12 extra sub opens a run against ~1040 light probes and hundreds of crowd connections; CPU n.s.
  (Iran -2.0, Kharej -1.3 points of ~117 %).

## What changed since rel69r-rc15p5

Source = branch rel69r-rc15p6 `119da614` (= rel69r-rc15p5 `eccb5c9c` + l502 EARLY / REPLAY `407c011c` (TOMB as in
rel69r-rc15p5) + l501 FIRSTBYTE `f25fdd80`, defaults on in `119da614`) + README note `7af69fde`; later commits add
only lab notes. envdef unchanged.

| change | key (default) | side | off |
|---|---|---|---|
| l502 **EARLY**: early hedge-role sub for a new light connection with nothing received 350 ms after its newest sub opened, all its links read-silent 250 ms and in retransmit | `HS2_L502_EARLY` (on), `HS2_L502_EARLY_MS` (350), `HS2_L502_RD_MS` (250) | Iran (edge) | `=0` |
| l502 **REPLAY**: the early buffer is kept up to 1.5 s past its window while nothing was received | `HS2_L502_REPLAY` (on) | Iran (edge) | `=0` |
| l501 **FIRSTBYTE**: one hedge-role rescue sub after 400 ms without a response byte, on a link without unanswered writes; early (replay) window 800 ms on both sides | `HS2_L501_FIRSTBYTE` (on), `HS2_L501_MS` (400), `HS2_L501_WIN_MS` (800) | both | `=0` (or `HS2_L501_MS=0` / `HS2_L501_WIN_MS=0`) |

Both need `HS2_L499_FIRSTRESCUE` (on since rel69r-rc15p5). Everything listed in `RELEASE-rel69r15p5.md` stays as it
was.

What to look for in the log: at start `l501 firstbyte: on, after 400ms, early window 800ms`; then
`l501 firstbyte: opens .. slow-avoided .. no-fast ..` and `l502 early (HS2_L502_EARLY_MS=350 RD_MS=250): checked=..
opens=..` on Iran.

## Lab results

Paired runs, 95 % confidence intervals, `*` = proven; "n.s." = not proven either way. Lab tests only (no real-WAN
lab). Mode: full load, a quarter of the links blackholed and another quarter policed to 16 kb/s in the
Kharej -> Iran direction. A light probe failure counts as 5000 ms.

- **Which key** (5 rotating blocks x 4 arms, A = rel69r-rc15p5, E = EARLY + REPLAY, F = FIRSTBYTE, EF = both):
  light p99.9 A 4530 / E 2852 / F 1118 / EF 497 ms; max 5000 / 5000 / 5000 / 720 ms; samples > 1 s 41 / 13 / 6 / 0.
  EF vs A: p99.5 -1013 *, p99.9 -3277 *, max -3812 *, > 500 ms -7.8 *, > 1 s -8.2 *, > 2 s -3.6 * a run; p50 / p90
  unchanged, p99 -142 n.s. The two are complementary: EARLY catches blackholed links (retransmit sign), FIRSTBYTE
  slow / policed links that show no dark sign. EF was the only arm with no light sample over 1 s.
- **Release keys as defaults** (10 ABBA pairs, A = rel69r-rc15p5, B = the rel69r-rc15p6 code with no env): light
  p99.9 -2556 [-4417,-694] *, max -2710 *, > 500 ms -5.3 *, > 1 s -4.8 * a run; p50 -0.03, p90 +2.4, p99 +47
  [-92,+186], > 2 s -1.8, failures -0.5 (all n.s.). The p99 trend is the rescued tail: samples that took over 1 s
  without a rescue now end in 400-1000 ms (healthy probes are not slower: p50 / p90 unchanged). Calls p99 -318 n.s.,
  crowd late -2.5 n.s.; CPU Iran -2.0 [-6.0,+2.0], Kharej -1.3 [-5.1,+2.5] points n.s. (the +5.6 seen in the first
  series did not repeat). Extra opens a run: l501 7.2, l502 4.8.
- **Mixed versions** (Iran / Kharej, 2 runs each): rc15p5 / rc15p6 ≈ rc15p5 / rc15p5 (the rescues start on Iran);
  rc15p6 / rc15p5 nearly as good as rc15p6 / rc15p6 (the rescue sub then replays only up to the old 200 ms window).
  No panic, fatal or data race in any run; no mix worse than rel69r-rc15p5.
- **ZDU**: rel69r-rc15p5 -> rel69r-rc15p6 hand-over OK in 1.3-1.4 s (with Kharej on rc15p5 and on rc15p6); a user
  connection kept moving data through the whole drain; the LB drain view showed both processes.
- Watched in production: one B run had a cluster of 6 failures in 1.2 s together with repeated `b449j upgsafe`
  lines (a lite upgrade sub dying in a row), seen only in that run; total failures were lower with B (n.s.), and EF
  had no failure in the first series, so it is probably not from these keys.
- Release gate: gofmt clean, `go vet` clean, `go test ./engine` passed (1147 s), one `-race` run of `./engine` (1809
  s) and `./cmd/hs2` with no data race, `third_party/smux` (its own module) passed `-race` in its folder.
  `TestRC15p1Defaults` checks the five new defaults.

Release binary: built from `7af69fde` (code `119da614`) with
`CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-s -w -X main.buildTag=rel69r-rc15p6" ./cmd/hs2`
(go1.27.3), static, 19177735 bytes. The public Go source differs from that commit only in redacted addresses (tests
and comments), the published installer and `BUILD.md`, and the left-out `hs2-src/lab/` files (only `lab/netsim` is
kept).

## Rollback

Per key (`Environment=` drop-in, then restart or ZDU): `HS2_L502_EARLY=0 HS2_L502_REPLAY=0` on Iran,
`HS2_L501_FIRSTBYTE=0` on both sides. Each key can be turned off on its own.

Or run the rel69r-rc15p5 binary (sha256 ac76a976…): Iran first, then Kharej (the reverse of the upgrade order; the
mixed state is safe either way). With ZDU on, hand over with `hs2-zdu-upgrade.sh` as usual (both are ZDU-capable).
The installer is the same for both.
