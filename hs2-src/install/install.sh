#!/usr/bin/env bash
# ============================================================================
#  hs2 — DPI-resistant tunnel (stream mode over multi-link TLS)
#  Runs ALONGSIDE Backhaul without touching it.
#      bash install.sh            (menu)
#      bash install.sh upgrade    (new binary; every tunnel restarted on its own config)
#      bash install.sh backup     (save every tunnel's config+unit+cert and the binary)
#      bash install.sh restore [file]  (roll back to a backup; newest by default)
#      bash install.sh manage     (tunnel manager: start/stop/restart/edit/logs/delete)
#  Several tunnels run side by side, each its own service: "hs2" (the default)
#  and "hs2-<name>". The name is chosen where the setup link is made and
#  travels in the link, with the tunnel's own tun subnet.
#      hs2-menu                   (this menu, installed locally by setup/upgrade)
#      hs2-menu --new             (the redesigned menu; the classic one is the default, --classic forces it)
#      hs2-menu lb [tunnel]       (the live load-balancing screen; --once prints one frame; also hs2-menu-lb)
# ============================================================================
set -euo pipefail
# Create every file and directory root-only by default (configs hold the tunnel
# key). World-readable artifacts (the binary, the menu) set their mode
# explicitly with `install -m755`, so this never makes them unreadable; it only
# closes the brief window where a config or /etc/hs2 existed at 0644/0755 before
# its explicit chmod.
umask 077

BIN=/usr/local/bin/hs2
REPO_RAW="${HS2_REPO_RAW:-https://raw.githubusercontent.com/aliyaghoobi2323-cloud/hs2-/main}"
CFG_DIR=/etc/hs2
UNIT_DIR=/etc/systemd/system

# Every tunnel is its own systemd service, so several run side by side and each
# is started, stopped, edited and deleted on its own. The default tunnel is
# "hs2" (config /etc/hs2/config.json — what every older install has); more are
# "hs2-<name>" (config /etc/hs2/hs2-<name>.json). UNIT/CFG/SVC always describe
# the tunnel being set up or operated on; use_unit switches all three.
UNIT=hs2
CFG=$CFG_DIR/config.json
SVC=$UNIT_DIR/hs2.service

# Each tunnel has its own /30 inside 10.77.0.0/16 for the tun addresses: iran is
# base+1, kharej base+2. It travels in the setup link, so both sides always
# agree; set_tun_subnet fills these in. 10.77.0.0/30 is what older links and
# installs use.
TUN_BASE=10.77.0.0
TUN_SUBNET_IRAN="10.77.0.1/30"
TUN_SUBNET_KHAREJ="10.77.0.2/30"
TUN_PEER_IRAN="10.77.0.2"
TUN_PEER_KHAREJ="10.77.0.1"
TUN_IP_IRAN=10.77.0.1
TUN_IP_KHAREJ=10.77.0.2
# Adaptive parallel-link envelope written into new configs. The pool is NOT
# fixed at these numbers: hs2 sizes it continuously between LINK_MIN and the
# ceiling from the live user count and measured throughput (see
# engine/autopilot.go), and grows a link roughly per LINK_PER users. New setups
# set LINK_MAX=0 (use_auto_link_ceiling): an AUTO ceiling the binary derives
# from the server's RAM/cores at every start (one link per 32 MB of RAM, up to
# 500 since l531; small servers keep their old 32/48/64). See BUILD.md.
LINK_MIN=2
LINK_MAX=32
LINK_PER=8

# How the L3 tun (transport "tun") crosses the wire. Set by ask_tun_encap.
#   udp/icmp/gre/ipip/ipx = carrier "dgtun" (a routed TUN over a datagram pool)
#   tcp                   = carrier "l3mtcp" (mtcp pool + tun) or "tls" (one link + tun)
# TUN_PROTO is the raw IP protocol number for the "ipx" encapsulation only.
TUN_ENCAP=udp
TUN_PROTO=""

# ---------- pretty output (all to stderr so $(...) captures only real values) --
# colour off (menu setting "color=off", or NO_COLOR set): plain text
# A locale that is set and is not UTF-8 (or HS2_ASCII) gets plain ASCII; an
# unset one is taken as UTF-8, as before.
ui_ascii_on(){ case "${HS2_ASCII:-}:${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" in :|:*[Uu][Tt][Ff]-8*|:*[Uu][Tt][Ff]8*) ;; *) echo 1 ;; esac; }
UI_ASCII=$(ui_ascii_on)
ui_text(){ # text -> UI_T: as it can be shown here
  UI_T=$1
  [ -n "$UI_ASCII" ] || return 0
  local p
  for p in '·=|' '→=->' '─=-' '│=|' '…=...' '—=-' '–=-' '●=*' '○=o' '◐=~' '✓=ok' '✗=x' '×=x' '↓=down ' '↑=up ' '↔=<->' '⚠=!' '★=*' '“="' '”="'; do
    UI_T=${UI_T//"${p%%=*}"/"${p#*=}"}
  done
}
_c(){ ui_text "$2"; if [ -n "${HS2_NOCOLOR:-}${NO_COLOR:-}" ]; then printf '%s\n' "$UI_T" >&2; else printf '\033[%sm%s\033[0m\n' "$1" "$UI_T" >&2; fi; }
info(){ _c '1;34' "→ $1"; }
ok(){   _c '1;32' "✓ $1"; }
warn(){ _c '1;33' "! $1"; }
err(){  _c '1;31' "✗ $1"; }
die(){  err "$1"; HS2_DIED=1; exit 1; }
# bail: exit 1 after an error that has already been explained on screen.
bail(){ HS2_DIED=1; exit 1; }
hr(){   _c '0;36' "────────────────────────────────────────────"; }

[ "$(id -u)" = 0 ] || die "Please run as root."

# Safety net. Restore stops the tunnels before files are replaced and records
# them in HS2_STOPPED_UNITS. If the script ends for ANY reason before they run
# again — an error, an unexpected set -e stop, Ctrl+C at a prompt — each one is
# started again with whatever config is in place, so nothing is left down. An
# exit that was not a deliberate `die` also says exactly which command stopped
# it. (Setting up or upgrading never stops a tunnel up front: the new binary
# replaces the file under a running one, which keeps running until its own
# restart — so an aborted setup leaves every tunnel as it was.)
HS2_STOPPED_UNITS=""
# Units whose config THIS run stashed to <cfg>.pre-replace (set only by
# stop_for_replace). on_exit restores a stash ONLY for a unit in this list, so a
# stale stash orphaned by an earlier hard-crash is never applied over a config
# some other operation (e.g. restore) has since put in place.
HS2_STASHED_UNITS=""
HS2_DIED=0
HS2_EDIT_TMP=""   # the live config-edit directory (holds a key-bearing copy), while tm_edit runs
on_exit(){
  local rc=$? cmd=$BASH_COMMAND u uc
  # The live config-edit directory (key-bearing copy + editor side files); only
  # a path of the exact shape tm_edit's mktemp produced is ever removed.
  case "${HS2_EDIT_TMP:-}" in "$CFG_DIR"/.hs2-edit.?*) rm -rf -- "$HS2_EDIT_TMP" 2>/dev/null || true ;; esac
  if [ "$rc" != 0 ] && [ "$HS2_DIED" != 1 ]; then
    err "The installer stopped unexpectedly (status $rc) at: $cmd"
    err "Please send this line to the developer."
  fi
  for u in $HS2_STOPPED_UNITS; do
    [ -f "$UNIT_DIR/$u.service" ] || continue
    [ "$(systemctl is-active "$u" 2>/dev/null || true)" != active ] || continue
    # An interrupted re-setup overwrote this tunnel's config in place; put the
    # stashed previous config back so it restarts on what actually worked, not a
    # half-written new one. Restore ONLY a stash THIS run created (in
    # HS2_STASHED_UNITS) — never a stale one left by an earlier hard-crash, which
    # could otherwise clobber a config another operation (e.g. restore) just
    # wrote. start_service removes the stash once the new config is live.
    case " $HS2_STASHED_UNITS " in
      *" $u "*)
        uc=$(tm_cfg "$u" 2>/dev/null || true); [ -n "$uc" ] || uc=$(unit_cfg "$u")
        if [ -n "$uc" ] && [ -f "$uc.pre-replace" ]; then
          warn "$u: an interrupted re-setup — restoring its previous config before starting it."
          cp -p "$uc.pre-replace" "$uc" 2>/dev/null || true
          rm -f "$uc.pre-replace"
        fi ;;
    esac
    warn "$u was stopped and is not running — starting it again with its current config…"
    systemctl start "$u" 2>/dev/null || true
    sleep 2
    if [ "$(systemctl is-active "$u" 2>/dev/null || true)" = active ]; then ok "$u is running again."
    else err "$u could not be started — see: journalctl -u $u -n 40 --no-pager"; fi
  done
  return 0
}
trap on_exit EXIT

# Sweep any .pre-replace config stash left behind by an earlier run that was
# hard-killed (power loss, OOM, SIGKILL) mid re-setup — the EXIT trap never ran,
# so the stash survived. It is dead now (on_exit only restores a stash THIS run
# created) and holds a copy of the tunnel key, so clear it on every start. A
# stash this run creates is made later, by stop_for_replace, so it is untouched.
for _st in "$CFG_DIR"/*.pre-replace; do [ -e "$_st" ] && rm -f "$_st"; done 2>/dev/null || true
# Sweep any config-edit directory (a key-bearing copy, plus editor swap/backup
# files) left behind by an edit that a hard kill interrupted before it could
# clean up. tm_edit names it .hs2-edit.<pid>.<random>: one whose installer is
# still running belongs to an edit in progress in ANOTHER session (a second SSH
# window) and is left alone — deleting it would lose that operator's edit. A
# live PID that STARTED after the directory was last touched cannot be its
# owner (the PID was reused — e.g. after a power loss and reboot), so that
# leftover is swept. (Older versions left a plain .hs2-edit.<random> file; it
# is swept too.) Without ps/stat to tell, a live PID is given the benefit.
for _st in "$CFG_DIR"/.hs2-edit.*; do
  [ -e "$_st" ] || continue
  _sp=${_st##*/.hs2-edit.}; _sp=${_sp%%.*}
  case "$_sp" in
    ''|*[!0-9]*) ;;
    *) if [ "$_sp" != "$$" ] && [ -d "/proc/$_sp" ]; then
         _age=$(ps -o etimes= -p "$_sp" 2>/dev/null) || _age=""; _age=${_age//[[:space:]]/}
         _mt=$(stat -c %Y "$_st" 2>/dev/null) || _mt=""
         case "$_age$_mt" in ''|*[!0-9]*) continue ;; esac
         # Both clocks are whole seconds (etimes rounds down, mtime too), so
         # a directory made within a second or so of its owner's start could
         # look older than it: allow 2 s before calling the PID reused.
         [ $(( $(date +%s) - _age )) -gt $(( _mt + 2 )) ] || continue
       fi ;;
  esac
  rm -rf -- "$_st"
done 2>/dev/null || true

# ---------- helpers ----------------------------------------------------------
port_free(){ ! ss -Hltn "sport = :$1" 2>/dev/null | grep -q .; }
udp_port_free(){ ! ss -Hlun "sport = :$1" 2>/dev/null | grep -q .; }

# transport_to_carrier maps the transport choice to the binary's carrier value.
# tcp keeps the chosen TLS mode; udp and auto are the datagram carriers.
transport_to_carrier(){
  case "$1" in
    udp)  echo udp ;;
    auto) echo auto ;;
    *)    echo "${2:-mtcp}" ;;   # tcp: use the TLS mode
  esac
}

# Every IPv4 on every interface (ip -br prints only the first address of each
# interface, which hid secondary IPs on multi-IP servers) — except the tun
# interfaces of hs2's own tunnels: with one tunnel up, its 10.77.x.y must not be
# offered as this server's public / listen / dial-out IP for the next one.
local_ips(){
  local tunifs ifc a out=""
  tunifs=" $(for u in $(tm_units); do cfg_tun_iface "$(tm_cfg "$u")"; done | tr '\n' ' ') "
  # Build the whole list, then print it once. A per-line `echo` inside the loop
  # died of SIGPIPE the moment any consumer closed the pipe early (`head -1` on
  # a 6-IP server), and under set -euo pipefail that aborted the installer
  # ("stopped unexpectedly at: defip=$(first_public_ip)").
  while read -r ifc a; do
    case "$tunifs" in *" $ifc "*) continue ;; esac
    out="$out${a%%/*}"$'\n'
  done < <(ip -4 -o addr show 2>/dev/null | awk '$2!="lo"{print $2, $4}')
  printf '%s' "$out"
}
show_ips(){ local_ips | sed 's/^/   /' >&2; }
first_public_ip(){ local_ips | sed -n 1p; }

# ip_is_local reports whether an IPv4 address is assigned to a local interface.
ip_is_local(){ ip -4 -o addr show 2>/dev/null | awk '{print $4}' | sed 's#/.*##' | grep -Fx "$1" >/dev/null; }

# ask_bind_ip sets BINDADDR: the local IP this server LISTENS on. A specific IP
# lets a multi-IP server dedicate one address to the tunnel; it is validated to
# actually exist locally, so a non-local IP (e.g. a NAT public IP that is not on
# any interface) is rejected here with a clear message instead of failing at
# runtime with "cannot assign requested address". Enter = all interfaces.
ask_bind_ip(){
  local n; n=$(local_ips | wc -l)
  if [ "$n" -le 1 ]; then
    BINDADDR="0.0.0.0"
    info "Only one local IP here ($(first_public_ip)) — listening on it (all interfaces)."
    return 0
  fi
  # Default to the public IP given above when it is one of ours.
  local def=""; [ -n "${PUBIP:-}" ] && ip_is_local "$PUBIP" && def="$PUBIP"
  echo >&2; info "This server has several IPs:"; show_ips
  while :; do
    read -rp "LISTEN on which local IP? [${def:-Enter = all}]: " BINDIP </dev/tty
    BINDIP=${BINDIP:-$def}
    if [ -z "$BINDIP" ]; then BINDADDR="0.0.0.0"; ok "Listening on all interfaces."; return 0; fi
    if ip_is_local "$BINDIP"; then BINDADDR="$BINDIP"; ok "Listening on $BINDIP."; return 0; fi
    warn "$BINDIP is not on this server. Pick one from the list, or Enter for all."
    warn "(A public IP that your provider NATs to this server is not local — keep it as the"
    warn " 'Public IP' above and press Enter here.)"
  done
}

# ask_egress_ip sets EGRESSIP: the local source IP this server DIALS from. A
# specific IP is validated to exist locally (same reason as ask_bind_ip). The
# rp_filter=2 tuning above lets a non-default source IP's return traffic through.
ask_egress_ip(){
  EGRESSIP=""
  local n; n=$(local_ips | wc -l)
  if [ "$n" -le 1 ]; then
    info "Only one local IP here ($(first_public_ip)) — tunnel connections leave from it."
    return 0
  fi
  echo >&2; info "This server has several IPs:"; show_ips
  while :; do
    read -rp "Dial out FROM which local IP? (use the one that is NOT filtered; Enter = automatic): " EGRESSIP </dev/tty
    if [ -z "$EGRESSIP" ]; then warn "Automatic: the kernel picks the source (usually the first IP)."; return 0; fi
    if ip_is_local "$EGRESSIP"; then ok "Dialing from $EGRESSIP."; return 0; fi
    warn "$EGRESSIP is not on this server. Pick one from the list above."
  done
}

# ask_user_ip sets USERIP (user_listen_ip): the local IP the USER ports open on.
# Default: the public IP chosen for this server (so a multi-IP box does not open
# the user ports on EVERY address — all IPv4 AND IPv6 — by accident, which was
# the old Enter behaviour). Typing 'all' (or 0.0.0.0) is the deliberate way to
# bind every address. When there is no local public IP to default to (a NAT'd
# server whose PUBIP is not on an interface), Enter still means all, since
# binding a non-local IP would just fail. A typed IP is validated like ask_bind_ip.
ask_user_ip(){
  local n def=""; n=$(local_ips | wc -l)
  # Default to the chosen public IP ONLY on a multi-IP server — that is where
  # Enter=ALL was an accident waiting to happen. On a single-IP box, keep the
  # old Enter=ALL so IPv6 inbound (which binding one IPv4 would drop) still works.
  [ "$n" -gt 1 ] && [ -n "${PUBIP:-}" ] && ip_is_local "$PUBIP" && def="$PUBIP"
  if [ "$n" -gt 1 ]; then echo >&2; info "IPs on this server (the user ports can open on one of them, or 'all'):"; show_ips; fi
  while :; do
    if [ -n "$def" ]; then
      read -rp "IP that USERS connect to on this server [$def; type 'all' for every IP incl. IPv6]: " USERIP </dev/tty
      USERIP=${USERIP:-$def}
    else
      read -rp "IP that USERS connect to on this server (Enter = ALL IPs, IPv4 and IPv6): " USERIP </dev/tty
    fi
    case "$USERIP" in
      ''|all|ALL|0.0.0.0|'*') USERIP=""
        [ "$n" -gt 1 ] && info "User ports open on all $n IPv4 addresses (and IPv6)."
        return 0 ;;
    esac
    if ip_is_local "$USERIP"; then ok "User ports open on $USERIP only."; return 0; fi
    warn "$USERIP is not on this server. Pick one from the list, type 'all', or Enter for ${def:-all}."
  done
}

# apt_q ARGS…: apt-get, quiet, never interactive, never hanging. On a server
# whose mirrors are filtered or unreachable (an Iran server) apt can otherwise
# hang for many minutes on each mirror: each fetch gives up after 15 s (one
# retry) and the whole call after HS2_APT_TIMEOUT seconds (default 300). The
# packages are usually there already. Never fails the caller.
apt_q(){
  local t="${HS2_APT_TIMEOUT:-300}"
  set -- -o Acquire::http::Timeout=15 -o Acquire::https::Timeout=15 -o Acquire::Retries=1 -o DPkg::Lock::Timeout=60 "$@"
  if command -v timeout >/dev/null 2>&1; then
    DEBIAN_FRONTEND=noninteractive timeout -k 10 "$t" apt-get "$@" </dev/null >/dev/null 2>&1 || true
  else
    DEBIAN_FRONTEND=noninteractive apt-get "$@" </dev/null >/dev/null 2>&1 || true
  fi
}

install_prereqs(){
  info "Installing prerequisites…"
  export DEBIAN_FRONTEND=noninteractive
  apt_q update -q
  apt_q install -y -q iproute2 iptables curl ca-certificates
  # nftables: the icmp tunnel drops only the kernel's replies to ITS OWN packets
  # with an nft rule (iptables u32 as a fallback), so the server keeps answering
  # normal ping. ping: the installer proves the tunnel carries packets. Asked
  # separately so a missing package name can never block the ones above.
  apt_q install -y -q nftables iputils-ping
  # tun module
  modprobe tun 2>/dev/null || true
  tune_kernel
  ok "Prerequisites ready."
}

# Kernel tuning now lives IN the binary: it is sized to the server's RAM and CPU
# cores and re-applied on every start (see `hs2 tune` and tune/tune.go), so there
# is a single source of truth and a resized VPS is picked up automatically. Here
# we only make BBR available early (load the module and persist it for boot) and
# remove the old static sysctl file so it cannot be a stale second source.
tune_kernel(){
  modprobe tcp_bbr 2>/dev/null || true
  echo tcp_bbr > /etc/modules-load.d/hs2.conf 2>/dev/null || true
  if [ -f /etc/sysctl.d/99-hs2.conf ]; then
    rm -f /etc/sysctl.d/99-hs2.conf
    info "Kernel tuning is now applied by hs2 at runtime (RAM/CPU-aware). Removed the old static file."
  fi
  ok "BBR available. hs2 applies RAM/CPU-aware tuning at startup (see 'hs2-menu' → tunnel → Tuning)."
}

# verify_download FILE: check a downloaded binary against the sha256 published
# next to it (hs2-linux-amd64.sha256). It catches a truncated or altered
# download — a middlebox, a broken proxy, a CDN hiccup. It is NOT a signature:
# whoever can change the repository can change both files, so protect the
# GitHub account (2FA), and pin a reviewed commit with
# HS2_REPO_RAW=https://raw.githubusercontent.com/<owner>/<repo>/<commit> when that
# matters.
# verify_download FILE [url-suffix] — check a download against its published
# sha256. Exit status:
#   0  the hash was fetched and the file matches it;
#   1  the hash was fetched but the file does NOT match (tampered/corrupt);
#   2  no usable hash could be fetched (the .sha256 is missing — an older repo —
#      OR the request was blocked/dropped on the path).
# install_binary treats BOTH 1 and 2 as a failure and retries once past the CDN
# cache; if it still does not verify, the binary is NOT installed. A middlebox
# that alters the binary and then drops the .sha256 to pass it off as "no hash"
# is therefore caught, not waved through. The only way to install on a 2 is to
# set HS2_ALLOW_UNVERIFIED=1 (an older repo that genuinely ships no hash).
# verify_local FILE HASHFILE — the offline path (GitHub unreachable, a binary
# copied by hand). A hash copied along with it must match: a truncated or
# altered copy fails (status 1). Without a usable one it passes, printing the
# full hash to compare with the kharej server's — refusing would block the
# usual Iran-server install, where only the binary is copied.
verify_local(){
  local want got
  got=$(sha256sum "$1" | cut -d' ' -f1)
  if [ -f "$2" ]; then
    want=$(grep -oiE '[0-9a-f]{64}' "$2" 2>/dev/null | head -1 | tr 'A-F' 'a-f' || true)
    if [ -n "$want" ]; then
      if [ "$got" = "$want" ]; then ok "sha256 matches $2."; return 0; fi
      err "sha256 mismatch: $2 says $want, the copy is $got"
      return 1
    fi
  fi
  warn "No usable $2 beside it — compare this hash with 'sha256sum $BIN' on the kharej server: $got"
  return 0
}

# hs2_is_v3 FILE — true if FILE is an hs2 v3 binary. Anchored so a future
# "hs2 v30" can never be accepted as "hs2 v3".
hs2_is_v3(){ "$1" version 2>/dev/null | grep -qE 'hs2 v3([^0-9]|$)'; }

# bin_build FILE — print the compact build stamp ("build <rev>[+] <date>") that a
# stamped hs2 binary appends to its version line in [square brackets], or nothing
# for an older/unstamped binary or a missing file. Metadata only: it lets an
# operator eyeball that both ends of a tunnel run the same build. Must ALWAYS
# return 0 (empty output on any failure): it is used in a `bld=$(bin_build …)`
# assignment, and under `set -euo pipefail` a non-executable path or a failing
# `version` would otherwise propagate through the pipe and abort the caller. The
# `[ -x ]` guard and the trailing `|| true` keep it safe in every case.
bin_build(){
  [ -x "$1" ] || return 0
  # head -n1: even if a binary ever emitted the stamp on more than one line, the
  # banner stays a single line (the documented format is already one line).
  "$1" version 2>/dev/null | sed -n 's/.*\[\(build [^]]*\)\].*/\1/p' | head -n1 || true
}

verify_download(){ # file [url-suffix]
  local raw want got
  raw=$(curl -fsSL --connect-timeout 10 --retry 2 "$REPO_RAW/hs2-linux-amd64.sha256${2:-}" 2>/dev/null || true)
  # Accept coreutils ("<hash>  file") or BSD ("SHA256 (file) = <hash>"), any
  # case, CRLF or LF: pull the 64-hex token and lower-case it to match sha256sum.
  want=$(printf '%s' "$raw" | grep -oE '[0-9a-fA-F]{64}' | head -1 | tr 'A-F' 'a-f' || true)
  [ -n "$want" ] || return 2
  got=$(sha256sum "$1" | cut -d' ' -f1)
  if [ "$got" = "$want" ]; then ok "sha256 matches the published hash."; return 0; fi
  err "sha256 mismatch: published $want, downloaded $got"
  return 1
}

install_binary(){ # [force]
  # A working v3 binary on this server is SHARED by every tunnel's service. A
  # new tunnel's setup must NOT silently swap it for a freshly downloaded build
  # the running tunnels were never tested against — the next restart or crash of
  # a busy production tunnel would then bring it up on an untested binary. So
  # when setup finds a good binary already installed, default to KEEPING it;
  # only 'upgrade' (which passes "force" and then restarts every tunnel, each
  # verified) replaces it deliberately.
  local force="${1:-}"
  if [ "$force" != force ] && [ -x "$BIN" ] && hs2_is_v3 "$BIN"; then
    local cur ans=""
    cur=$("$BIN" version 2>/dev/null)
    hr
    info "hs2 is already installed on this server (one binary, shared by every tunnel):"
    say "    $cur"
    say "    Keep it, and this new tunnel runs the SAME binary the others already"
    say "    run — recommended. Updating replaces it for ALL tunnels at once; the"
    say "    Upgrade menu is the safe way to do that (it restarts and checks each)."
    # 2>/dev/null before </dev/tty so a host with no controlling terminal skips
    # the prompt silently; the empty default then KEEPS the binary (the safe
    # choice). HS2_YES=1 answers "update" for unattended runs.
    if [ "${HS2_YES:-}" = 1 ]; then ans=y
    else
      # Print the prompt to stderr OURSELVES (not via read -rp): read -rp writes
      # the prompt to stderr too, but the 2>/dev/null that makes a no-tty host
      # skip the read silently would ALSO hide the prompt text, leaving the user
      # at a blank cursor. Printing it separately keeps it visible with a tty and
      # harmless without one.
      printf '%s' "Update the shared binary from GitHub now? [y/N]: " >&2
      read -r ans </dev/tty 2>/dev/null || true
    fi
    case "$ans" in
      [yY]|[yY][eE][sS]) info "Updating the shared binary from GitHub…" ;;
      *) ok "Keeping the installed hs2."; install_self; return 0 ;;
    esac
  fi
  local d tmp; tmp=$(mktemp)
  d=$(cd "$(dirname "$0")" 2>/dev/null && pwd || pwd)
  # Download the latest from GitHub first, so a stale binary lying around can
  # never be reinstalled by mistake. Only if GitHub is unreachable (Iran
  # server) fall back to a hs2-linux-amd64 next to install.sh or in the
  # current directory. ALWAYS replace the old binary.
  info "Downloading hs2 binary from GitHub…"
  if curl -fL --connect-timeout 10 --retry 2 -o "$tmp" "$REPO_RAW/hs2-linux-amd64" 2>/dev/null; then
    ok "Downloaded."
    local rc=0
    verify_download "$tmp" || rc=$?
    if [ "$rc" != 0 ]; then
      # rc=1 (mismatch) or rc=2 (no hash fetched). Right after a release the CDN
      # can briefly serve the new binary with the old hash; and a middlebox can
      # alter the binary and then DROP the .sha256 request to pass it off as
      # "no hash". So fetch both once more past the CDN cache and fail CLOSED:
      # if it still does not verify — a mismatch OR the hash cannot be fetched —
      # the binary is NOT installed.
      local q; q="?v=$(date +%s)"
      warn "Verifying once more past the CDN cache…"
      rc=1
      if curl -fL --connect-timeout 10 --retry 2 -o "$tmp" "$REPO_RAW/hs2-linux-amd64$q" 2>/dev/null; then
        rc=0; verify_download "$tmp" "$q" || rc=$?
      fi
      if [ "$rc" = 2 ] && [ "${HS2_ALLOW_UNVERIFIED:-}" = 1 ]; then
        warn "No published sha256 to verify against; installing UNVERIFIED (HS2_ALLOW_UNVERIFIED=1)."
      elif [ "$rc" != 0 ]; then
        rm -f "$tmp"
        die "the downloaded binary could not be verified against its published sha256 (a mismatch, or the hash could not be fetched) — NOT installed. Try again in a few minutes; if it persists, something on the path is altering the download. An older repo that genuinely ships no hash: re-run with HS2_ALLOW_UNVERIFIED=1."
      fi
    fi
  elif [ -f "$d/hs2-linux-amd64" ] || [ -f "./hs2-linux-amd64" ]; then
    local f="$d/hs2-linux-amd64"; [ -f "$f" ] || f="./hs2-linux-amd64"
    warn "GitHub unreachable — using local $f (make sure it is the NEW one)."
    cp "$f" "$tmp"
    if ! verify_local "$tmp" "$f.sha256"; then
      rm -f "$tmp"; die "$f does not match $f.sha256 (the copy is truncated or altered) — NOT installed. Copy both files again."
    fi
  elif [ -x "$BIN" ] && hs2_is_v3 "$BIN"; then
    # Re-running setup (e.g. from hs2-menu) on a server that cannot reach
    # GitHub: the binary already installed is good enough to build a tunnel.
    warn "GitHub unreachable — keeping the hs2 already installed on this server."
    warn "(Run 'Upgrade' later when GitHub is reachable, on BOTH servers.)"
    cp "$BIN" "$tmp"
  else
    rm -f "$tmp"
    die "download failed. On the Iran server, copy hs2-linux-amd64 from the kharej server into $(pwd) and run again."
  fi
  chmod 755 "$tmp"
  hs2_is_v3 "$tmp" \
    || { rm -f "$tmp"; die "binary is outdated or corrupt (need hs2 v3). Re-download hs2-linux-amd64."; }
  # No tunnel is stopped here: the rename below swaps the file (the old inode
  # lives on), so running tunnels keep the old binary until their own restart.
  # The tunnel being set up restarts at the end; the others move with Upgrade.
  # Stage beside $BIN then rename, so a failed or partial copy never leaves a
  # half-written $BIN that the exit trap would then try to start.
  local new="$BIN.new.$$"
  if ! install -m755 "$tmp" "$new"; then rm -f "$tmp" "$new"; die "could not stage the new binary (disk full, or $BIN not writable)."; fi
  rm -f "$tmp"
  if ! mv -f "$new" "$BIN"; then rm -f "$new"; die "could not install the new binary to $BIN."; fi
  # The full hash: compare it between the two servers (the Iran side may have
  # been given a copy by hand).
  info "sha256: $(sha256sum "$BIN" | cut -d' ' -f1)"
  hs2_is_v3 "$BIN" || die "binary is outdated or corrupt (need hs2 v3). Re-download hs2-linux-amd64."
  ok "Installed $("$BIN" version 2>/dev/null)"
  install_self
}

# ---------- tunnels as services ------------------------------------------------
# unit_cfg UNIT -> its config path by convention (hs2 keeps the historic name).
unit_cfg(){ if [ "$1" = hs2 ]; then echo "$CFG_DIR/config.json"; else echo "$CFG_DIR/$1.json"; fi; }

# use_unit UNIT points UNIT/CFG/SVC at one tunnel. An existing tunnel keeps the
# config its unit file actually runs (ExecStart -c ...), whatever its name.
use_unit(){ # unit
  UNIT="$1"; SVC="$UNIT_DIR/$1.service"
  CFG=$(tm_cfg "$1"); [ -n "$CFG" ] || CFG=$(unit_cfg "$1")
}

# norm_unit NAME -> the tunnel's service name, or failure for a bad name.
# Enter/"hs2" is the default tunnel; anything else becomes hs2-<name>, so a
# tunnel can never overwrite an unrelated system service (a name like "ssh").
norm_unit(){ # name
  local n; n=$(printf '%s' "$1" | tr 'A-Z' 'a-z' | tr -d '[:space:]')
  n=${n%.service}
  case "$n" in ''|hs2) echo hs2; return 0 ;; esac
  n=${n#hs2-}
  # stats, lb-park, coreguard, alert-*: hs2's own helper units (hs2-stats.service
  # etc.) — a tunnel with that name was overwritten when the helper was enabled.
  case "$n" in ''|*[!a-z0-9-]*|-*|*-|menu|stats|lb-park|coreguard|tou|tougre|tougre6|alert-*) return 1 ;; esac
  [ ${#n} -le 20 ] || return 1
  echo "hs2-$n"
}

unit_exists(){ [ -f "$UNIT_DIR/$1.service" ]; }

# unit_desc UNIT -> one line saying what that tunnel is.
unit_desc(){ # unit
  local c; c=$(tm_cfg "$1")
  if [ -f "$c" ]; then echo "$(tm_role "$c") · $(tm_dir "$c") · $(tm_transport "$c") · $(tm_endpoint "$c")"
  else echo "config missing"; fi
}

# free_unit_name BASE -> BASE, or BASE-2, BASE-3 … whichever is not taken.
free_unit_name(){ # base
  local b="$1" i=2
  unit_exists "$b" || { echo "$b"; return 0; }
  while unit_exists "$b-$i"; do i=$((i + 1)); done
  echo "$b-$i"
}

# list_tunnels prints the tunnels already on this server (for the name prompt).
list_tunnels(){
  local u n=0
  for u in $(tm_units); do
    [ "$n" = 0 ] && info "Tunnels already on this server:"
    n=$((n + 1)); say "     $u — $(unit_desc "$u")"
  done
  return 0
}

# ask_service_name: the side that MAKES the link names the tunnel. Enter keeps
# the default "hs2"; a name like "de1" runs as service hs2-de1 next to the
# others. The name travels in the link, so the other server uses the same one.
# Re-using a name replaces that tunnel (asked first; its tun subnet and
# interface are kept so routes that point at them keep working).
ask_service_name(){
  local n u a
  echo >&2
  info "Service name: every tunnel runs as its own service, so several can run side by side."
  list_tunnels
  while :; do
    read -rp "Service name for this tunnel [hs2] (e.g. de1 → hs2-de1): " n </dev/tty
    if ! u=$(norm_unit "$n"); then
      warn "Use letters, digits and '-' only (up to 20, not starting or ending with '-')."
      continue
    fi
    if unit_exists "$u"; then
      warn "A tunnel named $u already exists here: $(unit_desc "$u")"
      read -rp "Replace it with this new tunnel? [y/N]: " a </dev/tty
      case "$a" in y|Y|yes) REPLACING=1 ;; *) info "Pick another name then."; continue ;; esac
    else
      REPLACING=0
    fi
    break
  done
  use_unit "$u"
  ok "Service: $UNIT (config $CFG)"
  stop_for_replace
}

# adopt_service_name: the side that PASTES the link takes the name from it. If
# a tunnel of that name already exists here, it is either the same tunnel being
# set up again (it talks to the same server: replace it — the default then) or
# another one (keep it and give this one a free name — the default then).
adopt_service_name(){
  local u a same=0 old oh lh n
  u=$(norm_unit "${LNAME:-hs2}") || u=hs2
  REPLACING=0
  if ! unit_exists "$u"; then
    use_unit "$u"; ok "Service name from the link: $UNIT"; return 0
  fi
  old=$(jget "$(tm_cfg "$u")" addr); oh=${old%:*}; lh=${ENDPOINT%:*}
  [ -n "$oh" ] && [ "$oh" = "$lh" ] && same=1
  echo >&2
  warn "The link names this tunnel $u, and a tunnel with that name already exists here:"
  say "     $u — $(unit_desc "$u")"
  if [ "$same" = 1 ]; then
    info "It talks to the same server ($lh), so this is most likely the same tunnel set up again."
  fi
  say "    1) Replace it with this one"
  say "    2) Keep it, and run this one under another name"
  read -rp "Choose [$([ "$same" = 1 ] && echo 1 || echo 2)]: " a </dev/tty
  a=${a:-$([ "$same" = 1 ] && echo 1 || echo 2)}
  case "$a" in
    1) REPLACING=1 ;;
    2) while :; do
         read -rp "Service name for this tunnel here [$(free_unit_name "$u")]: " n </dev/tty
         n=${n:-$(free_unit_name "$u")}
         if ! u=$(norm_unit "$n"); then warn "Use letters, digits and '-' only (up to 20)."; continue; fi
         if unit_exists "$u"; then warn "$u exists too — pick another name."; continue; fi
         break
       done ;;
    *) die "invalid choice" ;;
  esac
  use_unit "$u"
  ok "Service: $UNIT (config $CFG)"
  stop_for_replace
}

# stop_for_replace: a tunnel that is being set up again still holds its ports
# (tunnel port, user ports), so it is stopped now — only that one. If the setup
# ends early (an error, Ctrl+C) the safety net starts it again on its old
# config; a finished setup restarts it on the new one.
stop_for_replace(){
  [ "${REPLACING:-0}" = 1 ] || return 0
  [ "$(systemctl is-active "$UNIT" 2>/dev/null || true)" = active ] || return 0
  HS2_STOPPED_UNITS="$HS2_STOPPED_UNITS $UNIT"
  # Stash the CURRENT (old) config: the setup overwrites $CFG in place, so if it
  # aborts after that, the safety net must restart the tunnel on the OLD config,
  # not the half-written new one. start_service removes the stash once the new
  # config is live; on_exit restores it if the setup never got that far — but
  # only because we record the unit here, so on_exit knows THIS run owns it.
  if [ -f "$CFG" ] && cp -p "$CFG" "$CFG.pre-replace" 2>/dev/null; then
    HS2_STASHED_UNITS="$HS2_STASHED_UNITS $UNIT"
  fi
  info "Stopping $UNIT for the new setup (it is started again if the setup is cancelled)…"
  systemctl stop "$UNIT" 2>/dev/null || true
}

# ---------- per-tunnel tun subnet and interface -------------------------------
# set_tun_subnet BASE: the tunnel's /30 — iran = BASE+1, kharej = BASE+2. The
# last octet is forced base-10 (10#) so a non-canonical octet never makes the
# arithmetic read it as octal and abort under set -e.
set_tun_subnet(){ # base (a.b.c.d, d a multiple of 4)
  local p=${1%.*} l=${1##*.}
  TUN_BASE="$1"
  TUN_IP_IRAN="$p.$((10#$l + 1))"; TUN_IP_KHAREJ="$p.$((10#$l + 2))"
  TUN_SUBNET_IRAN="$TUN_IP_IRAN/30"; TUN_SUBNET_KHAREJ="$TUN_IP_KHAREJ/30"
  TUN_PEER_IRAN="$TUN_IP_KHAREJ"; TUN_PEER_KHAREJ="$TUN_IP_IRAN"
}

# block_of IP -> the /30 it belongs to. 10# forces base-10 so a leading-zero
# octet can't abort the math; a non-numeric/empty last octet (a hand-edited
# config reaching this via used_blocks) yields a harmless .0 rather than aborting
# the whole installer under set -e with a raw arithmetic error.
block_of(){
  local l=${1##*.}
  case "$l" in ''|*[!0-9]*) echo "${1%.*}.0"; return 0 ;; esac
  echo "${1%.*}.$(( 10#$l / 4 * 4 ))"
}

# valid_block BASE: a /30 base inside 10.77.0.0/16.
valid_block(){ # base
  local a b c d o
  IFS=. read -r a b c d <<<"$1"
  [ "$a" = 10 ] && [ "$b" = 77 ] || return 1
  # Each of the last two octets must be all-digit, non-empty and carry NO
  # superfluous leading zero: a value like "08" is read as octal by the $(())
  # below and aborts the installer under set -e (and "10.77.0.08" is not a
  # canonical base anyway). "0" alone is allowed.
  for o in "$c" "$d"; do
    case "$o" in ''|*[!0-9]*) return 1 ;; 0) ;; 0*) return 1 ;; esac
  done
  [ "$c" -le 255 ] && [ "$d" -le 252 ] && [ $((d % 4)) = 0 ]
}

# used_blocks: the /30s taken on this server — by the other tunnels' configs
# (running or not) and by any interface address — except the tunnel being
# replaced ($UNIT when REPLACING=1), whose subnet is free to reuse.
used_blocks(){
  local u c lc own="" ifc a
  for u in $(tm_units); do
    [ "$u" = "$UNIT" ] && [ "${REPLACING:-0}" = 1 ] && continue
    c=$(tm_cfg "$u"); lc=$(jget "$c" local_cidr)
    [ -n "$lc" ] && block_of "${lc%/*}"
  done
  [ "${REPLACING:-0}" = 1 ] && own=$(cfg_tun_iface "$CFG")
  ip -4 -o addr show 2>/dev/null | awk '{print $2, $4}' | while read -r ifc a; do
    [ -n "$own" ] && [ "$ifc" = "$own" ] && continue
    case "$a" in 10.77.*) block_of "${a%/*}" ;; esac
  done
  return 0
}

# pick_subnet (the side that makes the link): the tunnel being replaced keeps
# its subnet; a new one gets a random free /30 in 10.77.0.0/16 — random, so two
# servers that each make a link for the same third server almost never pick the
# same one (the side that pastes checks anyway). 10.77.0.0/30 stays for the
# default tunnel of older installs.
pick_subnet(){
  local used b i=0 lc
  if [ "${REPLACING:-0}" = 1 ]; then
    lc=$(jget "$CFG" local_cidr)
    if [ -n "$lc" ] && valid_block "$(block_of "${lc%/*}")"; then set_tun_subnet "$(block_of "${lc%/*}")"; return 0; fi
  fi
  used=$(used_blocks)
  while [ $i -lt 500 ]; do
    i=$((i + 1))
    b="10.77.$(( RANDOM % 256 )).$(( (RANDOM % 64) * 4 ))"
    [ "$b" = 10.77.0.0 ] && continue
    printf '%s
' "$used" | grep -Fqx "$b" && continue
    set_tun_subnet "$b"; return 0
  done
  die "could not find a free tunnel subnet in 10.77.0.0/16"
}

# ask_subnet (link-making side): establish the default subnet with pick_subnet
# (a fresh random /30, or the reused one when REPLACING), then let the operator
# override it with a specific /30 base. Random stays the DEFAULT — an empty
# answer keeps pick_subnet's choice. A chosen base is useful when routes or
# monitoring on the other server are pinned to a known tunnel IP (the U5 case:
# a silently-changed subnet breaks them). The base travels in the link, so the
# pasting side re-validates it independently via check_link_subnet.
ask_subnet(){
  local ans b used
  pick_subnet                       # sets TUN_BASE to the default (random / reused)
  while :; do
    read -rp "Tunnel subnet /30 base in 10.77.0.0/16 [$TUN_BASE; Enter = keep]: " ans </dev/tty || return 0
    [ -n "$ans" ] || return 0       # empty keeps the default -> random stays default
    b=${ans%/*}                     # accept "10.77.42.0" or "10.77.42.0/30"
    if ! valid_block "$b"; then warn "Enter a /30 base inside 10.77.0.0/16 (last octet a multiple of 4), e.g. 10.77.42.0."; continue; fi
    used=$(used_blocks)             # capture first (pipefail/SIGPIPE), same idiom as check_link_subnet
    if printf '%s\n' "$used" | grep -Fqx "$b"; then warn "$b/30 is already in use on this server — pick another, or press Enter for the default."; continue; fi
    set_tun_subnet "$b"; ok "Tunnel subnet set to $b/30."; return 0
  done
}

# check_link_subnet (the side that pastes): the subnet from the link must be
# free here too — two tunnels on one subnet would break each other.
check_link_subnet(){
  local b="${LSUBNET:-10.77.0.0}" u c lc by="" used
  valid_block "$b" || die "the link carries an invalid tunnel subnet ($b) — make a new link on the other server."
  # Capture used_blocks before matching: piping it straight into `grep -q` lets
  # grep exit on the first match and SIGPIPE the (multi-fork) producer, which
  # under `set -o pipefail` makes the pipeline report failure — i.e. "not used" —
  # so a real collision is missed about half the time. Same idiom as pick_subnet.
  used=$(used_blocks)
  if printf '%s\n' "$used" | grep -Fqx "$b"; then
    for u in $(tm_units); do
      [ "$u" = "$UNIT" ] && [ "${REPLACING:-0}" = 1 ] && continue
      c=$(tm_cfg "$u"); lc=$(jget "$c" local_cidr)
      if [ -n "$lc" ] && [ "$(block_of "${lc%/*}")" = "$b" ]; then by=$u; break; fi
    done
    if [ -n "$by" ]; then err "The link's tunnel subnet $b/30 is already used here by tunnel $by ($(unit_desc "$by"))."
    else err "The link's tunnel subnet $b/30 is already used by an interface on this server."; fi
    die "Run the setup again on the OTHER server (it picks a new random subnet) and paste the new link. Nothing was changed here."
  fi
  set_tun_subnet "$b"
}

# cfg_tun_iface CFG -> the tun interface that tunnel really creates. Empty for
# carrier mtcp: it runs without one, although its config names one (older
# installs wrote "hs0" there) — so it never reserves, lists or deletes a name
# another tunnel's real interface may carry.
cfg_tun_iface(){ # cfg
  [ "$(jget "$1" carrier)" = mtcp ] && return 0
  jget "$1" iface
}

# used_ifaces: tun interface names the other tunnels' configs use.
used_ifaces(){
  local u c
  for u in $(tm_units); do
    [ "$u" = "$UNIT" ] && [ "${REPLACING:-0}" = 1 ] && continue
    c=$(tm_cfg "$u"); cfg_tun_iface "$c"
  done
  return 0
}

# iface_taken NAME: another tunnel uses it, or it is an interface that is not
# the replaced tunnel's own.
iface_taken(){ # name
  local own="" used
  [ "${REPLACING:-0}" = 1 ] && own=$(cfg_tun_iface "$CFG")
  used=$(used_ifaces) # capture first: `used_ifaces | grep -q` can SIGPIPE the producer under pipefail and miss a match
  printf '%s\n' "$used" | grep -Fqx "$1" && return 0
  [ "$1" != "$own" ] && ip link show "$1" >/dev/null 2>&1
}

# free_iface -> the interface this tunnel should use: the replaced tunnel's
# own, else the first free of hs0, hs1, …
free_iface(){
  local i=0 own="" used
  [ "${REPLACING:-0}" = 1 ] && own=$(cfg_tun_iface "$CFG")
  if [ -n "$own" ]; then
    used=$(used_ifaces) # capture first (see iface_taken): avoids the pipefail/SIGPIPE false negative
    if ! printf '%s\n' "$used" | grep -Fqx "$own"; then echo "$own"; return 0; fi
  fi
  while iface_taken "hs$i"; do i=$((i + 1)); done
  echo "hs$i"
}

# unit_unmask UNIT: a MASKED unit is a symlink to /dev/null (in /etc, or in /run
# for a runtime mask). Writing the unit file then goes nowhere or is overridden,
# `enable`/`restart` fail, and an instance started BEFORE the mask keeps running
# the OLD config while still reporting "active" — so a new config would silently
# never load. This installer never masks hs2; if something else did, undo it
# loudly so the config we write is the config that runs.
unit_unmask(){ # unit
  local u="$1" f="$UNIT_DIR/$1.service"
  case "$(systemctl is-enabled "$u" 2>/dev/null || true)" in
    masked*) ;;
    *) return 0 ;;
  esac
  warn "$u was MASKED (by something outside this installer) — unmasking it so the new config actually runs."
  systemctl unmask "$u" >/dev/null 2>&1 || true
  systemctl unmask --runtime "$u" >/dev/null 2>&1 || true
  if [ -L "$f" ] && [ "$(readlink -f "$f" 2>/dev/null)" = /dev/null ]; then rm -f "$f"; fi
  systemctl daemon-reload
}

# restart_unit UNIT: (re)start it and prove the NEW process is the one running —
# active with a stable PID (tm_healthy) AND a different PID than before. A
# restart that did not happen (the old instance still running, e.g. a unit that
# was masked while it ran) is a failure here, never a false "running".
restart_unit(){ # unit
  local u="$1" before after
  unit_unmask "$u"
  before=$(tm_prop "$u" MainPID)
  systemctl restart "$u" 2>/dev/null || return 1
  tm_healthy "$u" || return 1
  after=$(tm_prop "$u" MainPID)
  [ "${after:-0}" != 0 ] && [ "$after" != "${before:-0}" ]
}

write_service(){
  local role="$1"
  unit_unmask "$UNIT"   # before writing: a masked unit file is a /dev/null symlink
  # StartLimit* moved from [Service] to [Unit] in systemd 230. On older systemd
  # the [Unit] form is silently ignored, so the tunnel would stop being restarted
  # after the default burst (5 in 10 s) — breaking "never give up". Emit the form
  # that matches THIS systemd (default to the modern [Unit] form when unknown).
  local sdver sd_unit="StartLimitIntervalSec=0" sd_service=""
  sdver=$(systemctl --version 2>/dev/null | awk 'NR==1{print $2}')
  case "$sdver" in
    ''|*[!0-9]*) ;;                                              # unknown → modern form
    *) [ "$sdver" -lt 230 ] && { sd_unit=""; sd_service="StartLimitInterval=0"; } ;;
  esac
  # Built to come back on its own after a reboot or a crash:
  #  - enabled for multi-user.target (start_service/upgrade run `enable`)
  #  - waits for network-online, but never depends on it: if the IP is not up
  #    yet it simply fails and is restarted 3 s later
  #  - StartLimitIntervalSec=0: systemd never gives up restarting it
  #  - loads the tun module first (the tunnel interface needs /dev/net/tun)
  # Capabilities: the unit sets no User=, DynamicUser=, NoNewPrivileges= or
  # CapabilityBoundingSet=, so it runs as root with the FULL capability set. That
  # already grants CAP_NET_ADMIN (the TUN interface, used by every tun/udp mode
  # today), CAP_NET_RAW (raw sockets for the dgtun icmp/gre/ipip/ipx encaps) and
  # CAP_SYS_ADMIN (hs2's RAM/CPU-aware sysctl tuning at startup). Adding a
  # restrictive CapabilityBoundingSet=CAP_NET_RAW CAP_NET_ADMIN would DROP
  # CAP_SYS_ADMIN and break that tuning, so no capability directives are added:
  # the raw encaps already have the permissions they need.
  cat > "$SVC" <<EOF
[Unit]
Description=hs2 tunnel $UNIT ($role)
Documentation=https://github.com/aliyaghoobi2323-cloud/hs2-
After=network-online.target
Wants=network-online.target
$sd_unit

[Service]
Type=simple
$sd_service
ExecStartPre=-/sbin/modprobe tun
ExecStart=$BIN run -c $CFG
# reload = hot-swap the TLS certificate (SIGHUP) without dropping the tunnel;
# the certbot renewal hook sends SIGHUP to every hs2 tunnel.
ExecReload=/bin/kill -HUP \$MAINPID
Restart=always
RestartSec=3
TimeoutStopSec=8
KillMode=mixed
KillSignal=SIGTERM
LimitNOFILE=1048576

[Install]
WantedBy=multi-user.target
EOF
  systemctl daemon-reload
}

# write_cfg_checked: read a tunnel config JSON on stdin, VALIDATE it with
# `hs2 check`, then install it to $CFG atomically. The setup-time counterpart of
# the atomic binary install (phase A1): a malformed interpolation — an unescaped
# character, a bad number — can no longer produce a crash-looping tunnel started
# from a half-written, invalid config, because the unit is never enabled on a
# config that does not parse. On an OLD binary without `check` it falls back to a
# python3 JSON-syntax check, and if that is unavailable too, to a plain write
# (exactly today's behavior). The file is created mode 600 (umask 177) so the
# tunnel key is never briefly world-readable.
write_cfg_checked(){
  local new="$CFG.new.$$" out rc=0
  mkdir -p "$(dirname "$CFG")"
  ( umask 177; cat > "$new" ) || { rm -f "$new"; die "could not write $new (disk full, or $(dirname "$CFG") not writable)."; }
  out=$("$BIN" check -c "$new" 2>&1) || rc=$?
  if printf '%s' "$out" | grep -q "unknown command"; then
    if command -v python3 >/dev/null 2>&1; then
      python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$new" >/dev/null 2>&1 \
        || { rm -f "$new"; die "the config did not come out as valid JSON — not installed. Re-run setup and check the values you entered (a domain/panel/port)."; }
    fi
  elif [ "$rc" != 0 ]; then
    # The engine (hs2 check) rejected it. The reason is already printed via err;
    # it is almost always an entered value it does not accept (e.g. an ipx proto
    # number reserved for a real protocol, or a panel/port it cannot parse), not
    # an installer fault — so tell the operator to re-run and pick another value.
    err "$out"; rm -f "$new"
    die "the config was rejected by 'hs2 check' (see the error above) — not installed. Re-run setup and enter a different value."
  fi
  mv -f "$new" "$CFG" || { rm -f "$new"; die "could not install the config to $CFG."; }
}

# cfg_put SRC DST: replace the config DST with SRC's contents ATOMICALLY. The
# old `cat SRC > DST` truncated DST first, so a full disk (or a crash, or a
# set -e abort mid-write) left the tunnel's config empty or half-written — and
# the rollback `cat DST.prev > DST` then failed the same way, so the next
# restart had no config at all. Here the copy goes to a private temp file
# beside DST (same filesystem), keeps DST's mode/owner, and only a COMPLETE
# copy is renamed over DST; on any failure DST is untouched and the status is
# non-zero. A symlinked DST is resolved so the link itself is not replaced.
cfg_put(){ # src dst
  local dst tmp
  dst=$(readlink -f -- "$2" 2>/dev/null) || dst=$2; [ -n "$dst" ] || dst=$2
  tmp=$(umask 077; mktemp "$dst.put.XXXXXX" 2>/dev/null) || return 1
  if cat -- "$1" > "$tmp" 2>/dev/null; then
    chmod --reference="$dst" "$tmp" 2>/dev/null || true
    chown --reference="$dst" "$tmp" 2>/dev/null || true
    mv -f -- "$tmp" "$dst" 2>/dev/null && return 0
  fi
  rm -f -- "$tmp"
  return 1
}

start_service(){
  local role="$1"
  PEER_UNVERIFIED=0   # set to 1 below if the post-setup peer check fails
  mkdir -p "$(dirname "$CFG")"; chmod 700 "$(dirname "$CFG")" 2>/dev/null || true
  unit_unmask "$UNIT"
  systemctl enable "$UNIT" >/dev/null 2>&1 || true
  if restart_unit "$UNIT"; then
    ok "$UNIT ($role) is running with the new config."
    ok "Autostart on boot: ON — it comes back by itself after a reboot or crash."
    info "Manage it any time with:  hs2-menu   → 3) Tunnel manager → $UNIT"
  else
    err "$UNIT did not start with the new config. Last log:"
    journalctl -u "$UNIT" -n 20 --no-pager >&2 || true
    bail
  fi
  # The side that pasted the link starts second: the other server is already
  # waiting, so the tunnel must connect NOW. A running service is not proof —
  # a raw encapsulation the path filters (gre/ipip often are) runs happily and
  # carries nothing — so nothing says "ready" until packets really cross.
  if [ "${VERIFY_PEER:-0}" = 1 ] && ! verify_tunnel "$CFG" "${HS2_VERIFY_SECS:-60}"; then
    PEER_UNVERIFIED=1
    tunnel_down_help "$CFG"
    # The service is installed and RUNNING (it was health-checked just above) and
    # retries on its own, so this is NOT a failed install — do not bail. On a
    # high-latency Iran path the peer can still be coming up; if it connects later
    # (the other side finishes, or the path opens) the tunnel comes up with no
    # re-install. Report it and point at the live status instead of exiting hard.
    warn "$UNIT is installed and running, and keeps trying on its own. Re-check once the OTHER server is up:"
    warn "   hs2-menu → 3) Tunnel manager → $UNIT   (it shows ✓ connected when the peer answers)"
  fi
  # The new config is live now, so a REPLACING setup's stash of the OLD config is
  # no longer a fallback — drop it (the exit trap must not roll back on success).
  rm -f "$CFG.pre-replace"
}

# dialer_done MSG: the dialer's final line, right after start_service. The dialer
# verifies the peer (VERIFY_PEER=1); if that FAILED, start_service already printed
# the red "did NOT connect" diagnosis, so a green "… ready" here would contradict
# it — say it is installed-but-not-yet-connected instead, matching what was shown.
dialer_done(){ # message
  if [ "${PEER_UNVERIFIED:-0}" = 1 ]; then
    info "$UNIT is installed and running but is NOT connected yet (see above) — it keeps trying on its own."
  else
    ok "$1"
  fi
}

# tunnel_up CFG: 0 when the tunnel really carries packets to the other server.
# Every carrier counts a link only after the peer answered its authenticated
# handshake, so a live link in the daemon's status file is proof; the carriers
# without one (udp/auto) are proven by the peer's tun IP answering ping.
tunnel_up(){ # cfg [list]
  local cfg="$1" mode="${2:-}" sf links ifc peer car c=1
  car=$(jget "$cfg" carrier); ifc=$(jget "$cfg" iface); peer=$(jget "$cfg" peer_ip)
  # A tunnel with a tun interface is proven by a packet crossing it and coming
  # back: ping the peer's tun IP. A link count is NOT proof for it — a path
  # that lets a handshake through and then kills the flow (the Iran border
  # does this to UDP) leaves carriers counted "up" with nothing crossing.
  if [ "$car" != mtcp ] && [ -n "$ifc" ] && [ -n "$peer" ]; then
    # -W2 (not 1): tolerate a high-latency Iran↔foreign path so a working tunnel
    # that answers a little slowly is not read as down. ping returns 0 on the
    # first reply, so an UP tunnel stays fast; only a down one waits.
    # In "list" mode send TWO probes so a single dropped echo on a lossy path
    # (exactly the environment the datagram carriers target) does not paint a
    # healthy tunnel red; verify_tunnel's own loop already provides retries.
    [ "$mode" = list ] && c=2
    ip link show "$ifc" >/dev/null 2>&1 && ping -c"$c" -W2 -I "$ifc" "$peer" >/dev/null 2>&1
    return $?
  fi
  # mtcp has no tun: a link counts only after the peer proved the key over it.
  sf=$(status_path "$cfg")
  status_fresh "$sf" || return 1
  links=$(jraw "$sf" links)
  [ "${links:-0}" -gt 0 ] 2>/dev/null
}

# tunnel_conn_label CFG: whether the tunnel really reaches the other server
# right now (tunnel_up: live authenticated links, or the peer's tun IP answers)
# — "the service runs" and "its interface is up" say nothing about that.
tunnel_conn_label(){ # cfg
  local sf links
  if tunnel_up "$1"; then
    sf=$(status_path "$1"); links=""
    status_fresh "$sf" && links=$(jraw "$sf" links)
    printf '%s✓ connected%s%s' "$C_G" "$C_0" "$([ -n "$links" ] && [ "$links" != 0 ] && echo " ($links links)")"
  else
    printf '%s✗ NOT connected%s — nothing comes back from the other server' "$C_R" "$C_0"
  fi
}

# verify_tunnel CFG SECS: wait up to SECS for tunnel_up, probing every 2 s (so a
# default 60 s window is ~30 probes — robust to a lossy path, since one reply is
# enough). The default is generous because the peer may still be coming up,
# especially on a slow Iran↔foreign path or before the other side is upgraded.
verify_tunnel(){ # cfg secs
  local secs=${2:-60} end
  end=$(( $(date +%s) + secs ))
  info "Checking that the tunnel really reaches the other server (up to ${secs} s)…"
  while :; do
    if tunnel_up "$1"; then ok "Tunnel is UP — the other server answered through it."; return 0; fi
    [ "$(date +%s)" -lt "$end" ] || return 1
    sleep 2
  done
}

# tunnel_down_help CFG: the tunnel did not connect — say so plainly, with the
# likely cause for this transport, and leave the service running (it retries on
# its own, so a path that opens later still connects without a re-install).
tunnel_down_help(){ # cfg
  local car enc proto
  car=$(jget "$1" carrier); enc=$(jget "$1" encap); proto=$(jraw "$1" proto)
  echo >&2; hr
  err "The tunnel did NOT connect: hs2 is running here, but nothing came back from the other server."
  if [ "$car" = dgtun ]; then
    case "${enc:-udp}" in
      gre)  warn "GRE (IP protocol 47) is dropped by many providers and at the Iran border — the most likely cause." ;;
      ipip) warn "IP-in-IP (IP protocol 4) is dropped by many providers and at the Iran border — the most likely cause." ;;
      ipx)  warn "Raw IP protocol ${proto:-253} is probably filtered on this path (most networks pass only TCP/UDP/ICMP)." ;;
      icmp) warn "ICMP echo may be filtered or rate-limited on this path (or ping is blocked in a firewall on either server)." ;;
      *)    warn "The UDP tunnel port may be blocked on this path or in a firewall on the other server." ;;
    esac
    case "${enc:-udp}" in
      gre|ipip|ipx) warn "Run setup again on BOTH servers and pick tun → udp, icmp, or tcp (tcp + mtcp is the most robust)." ;;
    esac
  elif [ "$car" = udp ] || [ "$car" = auto ]; then
    warn "The UDP tunnel port may be blocked on this path or in a firewall on the other server."
  else
    warn "TLS: the TCP tunnel port must be reachable from the dialing side, and the listening side's"
    warn "certificate must be valid for the domain in the link (see its log for TLS errors)."
  fi
  warn "Also check:"
  warn " · the shared key: the link you pasted must be the other server's CURRENT one — running its setup"
  warn "   again makes a NEW key, and with a different key the other side stays silent (or shows a website);"
  warn " · the other server finished its setup and its tunnel runs (hs2-menu → Tunnel manager there);"
  warn " · its tunnel port is open in its firewall / provider panel, and the dial-out IP here is not filtered."
  info "hs2 stays installed and keeps retrying — if the path opens later it connects by itself."
  info "Last log:"
  journalctl -u "$UNIT" -n 15 --no-pager -o cat 2>/dev/null | sed 's/^/     /' >&2 || true
  hr
}

encode_link(){ printf '%s' "$1" | base64 -w0; }
decode_link(){ printf '%s' "$1" | base64 -d 2>/dev/null; }

# ---------- certificate ------------------------------------------------------
# The certificate always lives on whichever side is the TLS SERVER:
#   direct : kharej is the TLS server -> cert on kharej
#   reverse: iran   is the TLS server -> cert on iran
# get_cert is therefore called from kharej_listener (direct) and from
# iran_listener (reverse), always on the machine that terminates TLS.

# resolve_a prints the A records a domain resolves to, one per line (best-effort
# across the tools that might be present).
resolve_a(){
  local d="$1"
  if command -v getent >/dev/null 2>&1; then
    getent ahostsv4 "$d" 2>/dev/null | awk '{print $1}' | sort -u
  elif command -v dig >/dev/null 2>&1; then
    dig +short A "$d" 2>/dev/null
  elif command -v host >/dev/null 2>&1; then
    host -t A "$d" 2>/dev/null | awk '/has address/{print $NF}'
  elif command -v nslookup >/dev/null 2>&1; then
    # Only the Address lines in the ANSWER section (after "Name:"); the earlier
    # Address line is the RESOLVER's own IP (often with a #53 suffix), not an A
    # record. Strip any #port.
    nslookup -type=A "$d" 2>/dev/null | awk 'tolower($1)=="name:"{a=1;next} a&&tolower($1)=="address:"{ip=$2;sub(/#.*/,"",ip);print ip}'
  fi
}

# check_domain_ip warns (loudly, but does not abort) when the domain does not
# resolve to the IP of the server that will terminate TLS. Getting this wrong is
# the #1 reason HTTP-01 validation fails, so the user is told before certbot runs.
check_domain_ip(){ # domain expected_ip
  local d="$1" ip="$2" got
  [ -n "$d" ] && [ "$d" != "-" ] || return 0
  # `|| true`: an NXDOMAIN must warn, not abort the script under `set -e`.
  got=$(resolve_a "$d" || true)
  if [ -z "$got" ]; then
    warn "$d does not resolve to any IP yet."
    warn "For HTTP-01 (port 80) validation its A record must point to THIS server ($ip)."
    return 0
  fi
  if printf '%s\n' "$got" | grep -Fqx "$ip"; then
    ok "$d resolves to $ip (this server) — good."
  else
    warn "$d resolves to: $(printf '%s ' $got)"
    warn "…which is NOT this server's IP ($ip)."
    warn "HTTP-01 (port 80) validation will fail unless the A record points here."
    warn "Fix the A record, or use DNS-01 / an existing certificate below."
  fi
}

ensure_certbot(){
  install_cert_hook  # b430: the --deploy-hook every certbot run below names
  command -v certbot >/dev/null 2>&1 && return 0
  info "Installing certbot…"
  apt-get install -y -q certbot >/dev/null 2>&1 \
    || die "could not install certbot. Install it manually, or re-run and choose 'existing certificate'."
}

# cert_standalone: Let's Encrypt HTTP-01 on port 80 (the classic path).
cert_standalone(){ # domain
  local domain="$1"
  ensure_certbot
  port_free 80 || die "port 80 is busy — free it, or re-run and choose DNS-01 / an existing certificate."
  info "Getting Let's Encrypt certificate (standalone HTTP-01 on port 80)…"
  if certbot certonly --standalone -d "$domain" --non-interactive --agree-tos \
       --register-unsafely-without-email --deploy-hook "$CERT_HOOK" >/dev/null 2>&1; then
    ok "Certificate obtained for $domain."
  else
    err "certbot HTTP-01 failed for $domain."
    warn "Usual causes on an Iran server: inbound port 80 is filtered, the A record"
    warn "does not point here, or a firewall blocks it."
    warn "Re-run this setup and choose DNS-01 (no port 80) or 'existing certificate'."
    die  "certificate not obtained."
  fi
  configure_renewal "$domain"
  printf '/etc/letsencrypt/live/%s/fullchain.pem|/etc/letsencrypt/live/%s/privkey.pem' "$domain" "$domain"
}

# cert_dns01: Let's Encrypt DNS-01. Needs no inbound port 80 — ideal when the
# Iran server's inbound 80 is filtered. certbot pauses and prints a TXT record
# for the operator to add, so this prompt is interactive (reads from the tty).
cert_dns01(){ # domain
  local domain="$1"
  ensure_certbot
  echo >&2
  info "DNS-01: certbot will print a _acme-challenge TXT record for $domain."
  info "Add it at your DNS provider, wait ~1 min for it to propagate, then continue in certbot."
  if certbot certonly --manual --preferred-challenges dns -d "$domain" --agree-tos \
       --register-unsafely-without-email --deploy-hook "$CERT_HOOK" </dev/tty >&2; then
    ok "Certificate obtained for $domain via DNS-01."
  else
    err "certbot DNS-01 did not complete for $domain."
    warn "Obtain a certificate another way and re-run choosing 'existing certificate'."
    die  "certificate not obtained."
  fi
  configure_renewal "$domain"
  printf '/etc/letsencrypt/live/%s/fullchain.pem|/etc/letsencrypt/live/%s/privkey.pem' "$domain" "$domain"
}

# ---------- ACME HTTP-01 through hs2 itself (acme_webroot) -------------------
# With "acme_webroot" on, the tunnel answers ACME HTTP-01 challenges on its own
# user port 80 from this directory (engine/acme.go), so certbot --webroot works
# while hs2 holds port 80 on every address — standalone cannot bind it there,
# neither for a new (lb) address nor for the renewal of the current one.
ACME_WEBROOT=/var/lib/hs2/acme

# cfg_acme_webroot CFG: the webroot the tunnel config answers from, or empty
# when acme_webroot is off/absent (same rules as hs2's acmeWebrootOf).
cfg_acme_webroot(){
  local v
  v=$(sed -n 's/.*"acme_webroot"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$1" 2>/dev/null | head -n1)
  case "$(printf '%s' "$v" | tr 'A-Z' 'a-z')" in
    ''|off|false|no) return 0 ;;
    on|true|yes|default) printf '%s' "$ACME_WEBROOT" ;;
    /*) printf '%s' "${v%/}" ;;
  esac
  return 0
}

# cert_get_webroot CFG DOMAIN: a certificate for DOMAIN (e.g. an lb address's
# own subdomain, whose A record points at that address) through hs2's ACME
# responder when CFG has acme_webroot on — no port to free; otherwise the
# classic standalone path. Prints "certfile|keyfile" like cert_standalone.
cert_get_webroot(){
  local cfg="$1" domain="$2" root
  root=$(cfg_acme_webroot "$cfg")
  if [ -z "$root" ]; then
    cert_standalone "$domain"
    return
  fi
  ensure_certbot
  mkdir -p "$root/.well-known/acme-challenge"
  chmod 755 "$root" "$root/.well-known" "$root/.well-known/acme-challenge" 2>/dev/null || true
  info "Getting Let's Encrypt certificate for $domain (HTTP-01 answered by hs2 from $root)…"
  if certbot certonly --webroot -w "$root" -d "$domain" --non-interactive --agree-tos \
       --register-unsafely-without-email --deploy-hook "$CERT_HOOK" >/dev/null 2>&1; then
    ok "Certificate obtained for $domain."
  else
    err "certbot HTTP-01 (webroot) failed for $domain."
    warn "Check: the A record of $domain points at the address it is for, the tunnel"
    warn "is running with \"acme_webroot\" on and user port 80, and inbound 80 is reachable."
    die  "certificate not obtained."
  fi
  configure_renewal "$domain"
  printf '/etc/letsencrypt/live/%s/fullchain.pem|/etc/letsencrypt/live/%s/privkey.pem' "$domain" "$domain"
}

# cert_renewal_to_webroot CONF ROOT: switch one certbot renewal config from
# standalone to webroot ROOT (backup in CONF.hs2-standalone). Only a
# standalone config is changed; returns 1 otherwise (so a second run is a
# no-op).
cert_renewal_to_webroot(){
  local conf="$1" root="$2" name cert d tmp
  [ -f "$conf" ] || return 1
  [ "$(cert_conf_get "$conf" authenticator)" = standalone ] || return 1
  name=$(basename "$conf" .conf)
  cert="$LE_DIR/live/$name/cert.pem"
  [ -f "$cert" ] || cert="$LE_DIR/live/$name/fullchain.pem"
  cp -p "$conf" "$conf.hs2-standalone"
  tmp=$(mktemp)
  # authenticator -> webroot; drop the standalone-only keys and any old map.
  awk -v root="$root" '
    /^\[\[webroot_map\]\]/ { skip=1; next }
    /^\[/ { skip=0 }
    skip { next }
    /^authenticator[[:space:]]*=/ { print "authenticator = webroot"; print "webroot_path = " root ","; next }
    /^(http01_port|http01_address|webroot_path)[[:space:]]*=/ { next }
    { print }' "$conf" > "$tmp"
  {
    printf '[[webroot_map]]\n'
    while IFS= read -r d; do
      case "$d" in ''|\**) continue ;; esac
      printf '%s = %s\n' "$d" "$root"
    done < <(cert_domains "$cert" | tr ' ' '\n')
  } >> "$tmp"
  # atomic (cfg_put): a truncating write on a full disk left certbot with an
  # empty renewal file, i.e. a certificate that silently stops renewing
  if ! cfg_put "$tmp" "$conf"; then rm -f "$tmp"; err "Could not rewrite $conf (disk full?) — left as it was."; return 1; fi
  rm -f "$tmp"
  mkdir -p "$root/.well-known/acme-challenge"
  return 0
}

# cert_offer_webroot_switch CFG: for every certbot certificate still renewed
# by standalone, ask (y/N, default no) and switch it to hs2's webroot. Only
# when CFG has acme_webroot on. Reads the answers from stdin. (The full menu
# entry is the Load balancing screen, tm_lb → 7.)
cert_offer_webroot_switch(){
  local cfg="$1" root conf name a n=0
  root=$(cfg_acme_webroot "$cfg")
  if [ -z "$root" ]; then
    warn "acme_webroot is off in $cfg: standalone renewals are left as they are."
    return 0
  fi
  for conf in "$LE_DIR"/renewal/*.conf; do
    [ -f "$conf" ] || continue
    [ "$(cert_conf_get "$conf" authenticator)" = standalone ] || continue
    name=$(basename "$conf" .conf)
    printf '%s renews with standalone (needs port 80 free). Switch it to hs2 webroot %s? [y/N] ' "$name" "$root" >&2
    a=""; read -r a || true
    case "$a" in
      y|Y|yes|YES)
        if cert_renewal_to_webroot "$conf" "$root"; then
          ok "$name: renewal now uses webroot $root (backup: $conf.hs2-standalone). Test: certbot renew --dry-run --cert-name $name"
          n=$((n+1))
        fi ;;
      *) info "$name: left as standalone." ;;
    esac
  done
  [ "$n" -gt 0 ] || info "No renewal changed."
  return 0
}

# CERT_HOOK runs after every renewal: reload every hs2 tunnel unit, which
# hot-swaps the certificate of those that have one and is ignored by the rest.
# b430: it used to be `pkill -HUP -x hs2`, which matched no process once the
# binary got a versioned name (comm is the basename, e.g. hs2-t1.r69r7), so a
# renewed certificate only loaded at the next restart. Now a helper
# (install_cert_hook) finds the tunnel units AT RUN TIME by unit name and
# `systemctl reload`s them (ExecReload=kill -HUP $MAINPID): one hook for all
# tunnels, so adding or deleting a tunnel never leaves a renewal pointing at a
# service that is gone.
CERT_HOOK="${HS2_CERT_HOOK:-/usr/local/sbin/hs2-reload-certs}"
# install_cert_hook writes the CERT_HOOK helper (idempotent): before every
# certbot run that names it, and whenever a renewal conf is pointed at it.
install_cert_hook(){
  local d; d=$(dirname "$CERT_HOOK"); mkdir -p "$d" || return 0
  cat > "$CERT_HOOK.tmp" <<'HOOK' || return 0
#!/bin/bash
# hs2-reload-certs: certbot renew/deploy hook written by the hs2 installer. Reloads every running hs2 tunnel
# unit (hs2.service, hs2-*.service whose ExecStart runs "... run -c CONFIG"), found now, by unit name, so tunnels
# added later are included and no process name is assumed (the binary may be hs2-t1.r69r7). A tunnel's
# ExecReload is kill -HUP $MAINPID: the certificate is hot-swapped without dropping connections.
SC="${HS2_SYSTEMCTL:-systemctl}"; rc=0; n=0
for u in $($SC list-units --type=service --state=active --plain --no-legend 2>/dev/null | awk '{print $1}'); do
  case "$u" in hs2.service|hs2-*.service) ;; *) continue;; esac
  $SC show -p ExecStart --value "$u" 2>/dev/null | grep -q ' run -c ' || continue
  if [ -n "$($SC show -p ExecReload --value "$u" 2>/dev/null)" ]; then $SC reload "$u" || rc=1
  else $SC kill -s HUP --kill-whom=main "$u" || rc=1; fi
  n=$((n+1))
done
logger -t hs2-reload-certs "reloaded $n hs2 unit(s), rc=$rc" 2>/dev/null || true
exit $rc
HOOK
  chmod 0755 "$CERT_HOOK.tmp" && mv -f "$CERT_HOOK.tmp" "$CERT_HOOK"
  return 0
}
LE_DIR=/etc/letsencrypt   # certbot's tree (lineages in live/, renewal configs in renewal/)

# configure_renewal makes an existing certbot renewal do two things the tunnel
# wants: renew 30 days before expiry (certbot's own default — a week left too
# little room when Let's Encrypt or port 80 is unreachable for a few days), and
# reload hs2 (hot
# cert swap, no dropped connections) instead of restarting it. It edits the
# renewal conf in place and makes sure the twice-daily certbot timer is on.
configure_renewal(){ # lineage (the domain, as get_cert lays it out)
  local conf="$LE_DIR/renewal/$1.conf"
  [ -f "$conf" ] || return 0
  install_cert_hook
  # deploy hook -> reload
  if grep -q '^renew_hook' "$conf"; then
    sed -i "s#^renew_hook.*#renew_hook = $CERT_HOOK#" "$conf"
  elif grep -q '^\[renewalparams\]' "$conf"; then
    sed -i "/^\[renewalparams\]/a renew_hook = $CERT_HOOK" "$conf"
  else
    printf '[renewalparams]\nrenew_hook = %s\n' "$CERT_HOOK" >> "$conf"
  fi
  # renew 30 days before expiry. certbot only reads this key at the TOP of the
  # file (before [renewalparams]); appended at the end it would be ignored.
  if grep -q '^renew_before_expiry' "$conf"; then
    sed -i 's#^renew_before_expiry.*#renew_before_expiry = 30 days#' "$conf"
  elif grep -q '^\[' "$conf"; then
    sed -i '0,/^\[/s//renew_before_expiry = 30 days\n[/' "$conf"
  else
    printf 'renew_before_expiry = 30 days\n' >> "$conf"
  fi
  systemctl enable --now certbot.timer >/dev/null 2>&1 || true
  if [ "$(cert_renew_method "$LE_DIR/live/$1/fullchain.pem")" = manual ]; then
    # A --manual (DNS-01) certificate cannot be renewed unattended: certbot
    # needs a fresh TXT record each time. Say so plainly — the tunnel keeps
    # working on an expired certificate, so nothing else would ever tell you.
    warn "This certificate does NOT renew by itself: DNS-01 needs a new TXT record each time."
    warn "It is valid until $(cert_until "$LE_DIR/live/$1/fullchain.pem"). Renew it before then:"
    warn "  tunnel manager → this tunnel → c) Certificate → Renew now."
  else
    ok "Renewal set: 30 days before expiry, hot-reload (no downtime). Timer: certbot.timer."
  fi
}

# ---------- certificate status (read-only helpers) ---------------------------
# Why these exist: the client never verifies the server certificate (link auth
# is the shared key bound to the TLS session), so an EXPIRED certificate does not
# break the tunnel — users notice nothing — but every probe and browser then sees
# an expired certificate on a live :443 service. Renewal failures are silent, so
# the tunnel screen shows expiry AND how the certificate renews.

# cert_lineage CERTFILE: the certbot lineage name when CERTFILE is
# $LE_DIR/live/<name>/<file> (how certbot and get_cert lay it out), else empty.
# "//" and "/./" are tolerated; a ".." element never is — it is not resolved
# into another lineage (hs2 doctor's certbotLineage agrees, path for path).
cert_lineage(){
  local p="$1" rest
  case "/$p/" in */../*) return 0 ;; esac
  case "$p" in */|*/.) return 0 ;; esac
  while [[ $p == *//* ]]; do p=${p//\/\//\/}; done
  while [[ $p == */./* ]]; do p=${p//\/.\//\/}; done
  case "$p" in "$LE_DIR"/live/?*/?*) ;; *) return 0 ;; esac
  rest=${p#"$LE_DIR"/live/}
  case "$rest" in */*/*|./*) return 0 ;; esac
  printf '%s' "${rest%%/*}"
}

# cert_conf_get CONF KEY: the first "KEY = value" in a certbot renewal config.
# (One sed that quits on the first match: no `| head`, which under pipefail can
# turn a SIGPIPE into a failure.) KEY is always a literal from this script.
cert_conf_get(){
  sed -n "/^[[:space:]]*$2[[:space:]]*=/{s/^[^=]*=[[:space:]]*//;s/[[:space:]]*\$//;p;q;}" "$1" 2>/dev/null || true
}

# cert_renew_method CERTFILE: how the certificate gets renewed —
#   unmanaged  not a certbot lineage (the operator's own certificate)
#   noconf     a certbot lineage with no renewal config (never renewed)
#   off        certbot's autorenew = False for it
#   manual       DNS-01 --manual without an auth hook: certbot can NOT renew it
#   manual-hook  --manual WITH an auth hook (renews automatically through it)
#   <name>       certbot renews it automatically with that authenticator
# (The two manual cases get their own tokens: echoing certbot's authenticator
# name for a hooked manual cert would print "manual" — the never-renews token.)
cert_renew_method(){
  local ln conf auth
  ln=$(cert_lineage "$1"); [ -n "$ln" ] || { echo unmanaged; return 0; }
  conf="$LE_DIR/renewal/$ln.conf"
  [ -f "$conf" ] || { echo noconf; return 0; }
  case "$(cert_conf_get "$conf" autorenew)" in [Ff]alse) echo off; return 0 ;; esac
  auth=$(cert_conf_get "$conf" authenticator)
  if [ "$auth" = manual ]; then
    if [ -n "$(cert_conf_get "$conf" manual_auth_hook)" ]; then echo manual-hook; else echo manual; fi
    return 0
  fi
  echo "${auth:-unknown}"
}

# cert_renew_before_days CERTFILE: when certbot renews it, in days left — the
# explicit renew_before_expiry, else certbot's own default: a third of the
# certificate's lifetime (half, under 10 days). That is 30 for a 90-day Let's
# Encrypt certificate, but a shorter-lived one renews later, and a fixed 30
# would call it "overdue" while certbot correctly waits.
cert_renew_before_days(){
  local ln v n u s e life part
  ln=$(cert_lineage "$1")
  [ -n "$ln" ] && v=$(cert_conf_get "$LE_DIR/renewal/$ln.conf" renew_before_expiry) || v=""
  read -r n u _ <<< "${v:-}" || true
  if valid_uint "${n:-}" 1 3650; then
    case "${u:-}" in day|days) echo "$n"; return 0 ;; week|weeks) echo $(( n * 7 )); return 0 ;; esac
  fi
  s=$(openssl x509 -startdate -noout -in "$1" 2>/dev/null) || s=""
  e=$(openssl x509 -enddate -noout -in "$1" 2>/dev/null) || e=""
  s=$(date -d "${s#notBefore=}" +%s 2>/dev/null) || s=""
  e=$(date -d "${e#notAfter=}" +%s 2>/dev/null) || e=""
  if [ -n "$s" ] && [ -n "$e" ] && [ "$e" -gt "$s" ]; then
    life=$(( e - s ))
    if [ "$life" -lt 864000 ]; then part=$(( life / 2 )); else part=$(( life / 3 )); fi
    n=$(( (part + 43200) / 86400 ))          # rounded to whole days
    if [ "$n" -gt 0 ]; then echo "$n"; return 0; fi
  fi
  echo 30
}

# cert_http01_port CERTFILE: the port certbot's standalone server listens on at
# renewal (http01_port in the renewal config; 80 when unset).
# cert_port_ok CERTFILE: true unless that port is taken by another program AND
# no pre_hook is configured to free it (the usual "stop nginx, renew, start
# nginx" setup frees the port itself, so a busy port is expected there).
cert_http01_port(){
  local ln v
  ln=$(cert_lineage "$1")
  [ -n "$ln" ] && v=$(cert_conf_get "$LE_DIR/renewal/$ln.conf" http01_port) || v=""
  if valid_uint "${v:-}" 1 65535; then echo "$v"; else echo 80; fi
}
cert_port_ok(){
  port_free "$(cert_http01_port "$1")" && return 0
  cert_has_pre_hook "$1"
}

# cert_has_pre_hook CERTFILE: true when certbot runs a pre-hook before renewing
# it — the usual way to free port 80 ("systemctl stop nginx"). certbot takes
# them from three places: the lineage's pre_hook, an executable in
# renewal-hooks/pre/ (run by default, dry runs included), and cli.ini.
cert_has_pre_hook(){
  local ln f conf=""
  ln=$(cert_lineage "$1")
  [ -n "$ln" ] && conf="$LE_DIR/renewal/$ln.conf"
  [ -n "$conf" ] && [ -n "$(cert_conf_get "$conf" pre_hook)" ] && return 0
  if ! cert_dir_hooks_off "$conf"; then
    # Listed the way certbot lists them: dotfiles count, "~" backups do not.
    for f in "$LE_DIR"/renewal-hooks/pre/* "$LE_DIR"/renewal-hooks/pre/.[!.]* "$LE_DIR"/renewal-hooks/pre/..?*; do
      case "$f" in *~) continue ;; esac
      [ -f "$f" ] && [ -x "$f" ] && return 0
    done
  fi
  [ -n "$(cert_conf_get "$LE_DIR/cli.ini" pre-hook)$(cert_conf_get "$LE_DIR/cli.ini" pre_hook)" ]
}

# cert_dir_hooks_off [CONF]: certbot's renewal-hooks/ directories are switched
# off — directory_hooks = False for the lineage, or no-directory-hooks in cli.ini.
cert_dir_hooks_off(){
  if [ -n "${1:-}" ]; then
    case "$(cert_conf_get "$1" directory_hooks)" in [Ff]alse) return 0 ;; esac
  fi
  grep -Eqi '^[[:space:]]*no[-_]directory[-_]hooks[[:space:]]*(=[[:space:]]*(true|yes|1|on)?[[:space:]]*)?$' "$LE_DIR/cli.ini" 2>/dev/null
}

# cert_secs_left CERTFILE: seconds until expiry (negative once expired); empty
# when the file cannot be read. cert_until: the expiry date (UTC, YYYY-MM-DD).
cert_secs_left(){
  local end e
  end=$(openssl x509 -enddate -noout -in "$1" 2>/dev/null) || return 0
  e=$(date -d "${end#notAfter=}" +%s 2>/dev/null) || return 0
  echo $(( e - $(date +%s) ))
}
cert_until(){
  local end
  end=$(openssl x509 -enddate -noout -in "$1" 2>/dev/null) || return 0
  date -u -d "${end#notAfter=}" +%Y-%m-%d 2>/dev/null || true
}

# cert_domains CERTFILE: the DNS names the certificate covers, space-separated,
# keeping only plain hostname characters (they are passed to certbot as -d).
cert_domains(){
  # Read line by line, never `for n in $(…)`: a wildcard name (*.example.com)
  # would be glob-expanded against the current directory.
  local n out=""
  while IFS= read -r n; do
    case "$n" in *[!A-Za-z0-9.*-]*|'') continue ;; esac
    out="$out${out:+ }$n"
  done < <(openssl x509 -in "$1" -noout -text 2>/dev/null | grep -o 'DNS:[^,[:space:]]*' | sed 's/^DNS://' || true)
  printf '%s' "$out"
}

cert_method_label(){
  case "$1" in
    manual)     echo "${C_Y}DNS-01 by hand — certbot can NOT renew it by itself${C_0}" ;;
    standalone) echo "automatic — Let's Encrypt HTTP-01 (port 80 must be free and reachable at renewal)" ;;
    manual-hook) echo "automatic — certbot DNS-01 through your auth hook" ;;
    unmanaged)  echo "your own certificate — you renew it (replace the files)" ;;
    noconf)     echo "${C_Y}none — certbot has no renewal config for this certificate${C_0}" ;;
    off)        echo "${C_Y}off — automatic renewal is disabled for it (autorenew = False)${C_0}" ;;
    *)          echo "automatic — certbot ($1)" ;;
  esac
}

# cert_existing: the user already has a cert/key pair (bought, wildcard, or from
# another tool). We validate the files rather than fail silently at runtime.
cert_existing(){ # domain
  local domain="$1" c k
  read -rp "Path to certificate (fullchain) PEM: " c </dev/tty
  read -rp "Path to private key PEM: " k </dev/tty
  [ -n "$c" ] && [ -f "$c" ] || die "certificate file not found: '$c'"
  [ -n "$k" ] && [ -f "$k" ] || die "key file not found: '$k'"
  if command -v openssl >/dev/null 2>&1; then
    openssl x509 -in "$c" -noout >/dev/null 2>&1 || die "'$c' is not a valid PEM certificate."
    openssl pkey -in "$k" -noout >/dev/null 2>&1 || warn "'$k' does not parse as a PEM key — double-check it."
    # Best-effort: confirm the cert actually covers the domain the peer expects.
    # openssl -checkhost always exits 0, so match on its output text instead.
    if [ -n "$domain" ] && [ "$domain" != "-" ]; then
      if openssl x509 -in "$c" -noout -checkhost "$domain" 2>/dev/null | grep -q "does match"; then
        ok "Certificate covers $domain."
      else
        warn "Certificate does not appear to cover $domain — the peer's SNI must match its names, or TLS auth will fail."
      fi
    fi
  fi
  ok "Using existing certificate: $c"
  printf '%s|%s' "$c" "$k"
}

# get_cert obtains a cert for THIS (TLS-server) side and prints "cert|key".
# It first checks DNS, reuses an existing Let's Encrypt cert if present, and
# otherwise offers HTTP-01 / DNS-01 / bring-your-own — so a filtered port 80 on
# the Iran side never means a silent failure.
get_cert(){ # domain expected_ip
  local domain="$1" expip="${2:-}"
  check_domain_ip "$domain" "$expip"
  if [ -f "/etc/letsencrypt/live/$domain/fullchain.pem" ]; then
    info "Reusing existing Let's Encrypt certificate for $domain"
    configure_renewal "$domain"
    printf '/etc/letsencrypt/live/%s/fullchain.pem|/etc/letsencrypt/live/%s/privkey.pem' "$domain" "$domain"
    return 0
  fi
  echo >&2
  echo "  Certificate for $domain (this server terminates TLS):" >&2
  echo "    1) Let's Encrypt — HTTP-01, standalone on port 80 (needs port 80 open + A record here)" >&2
  echo "    2) Let's Encrypt — DNS-01, add a TXT record (no port 80 — best when inbound 80 is filtered;" >&2
  echo "       it does NOT renew by itself: you renew it by hand from the tunnel manager)" >&2
  echo "    3) I already have a certificate (give the file paths)" >&2
  read -rp "Choose [1]: " CM </dev/tty
  case "${CM:-1}" in
    1) cert_standalone "$domain" ;;
    2) cert_dns01 "$domain" ;;
    3) cert_existing "$domain" ;;
    *) die "invalid certificate choice" ;;
  esac
}

# ---------- KHAREJ (foreign server) ------------------------------------------
# ask_transport prints the transport menu and sets the global TRANSPORT.
ask_transport(){
  echo >&2
  echo "  Transport:" >&2
  echo "    1) auto — UDP+FEC when the path allows it, silent TCP fallback (recommended)" >&2
  echo "    2) udp  — UDP+FEC only (best on high, bursty packet loss; needs UDP open)" >&2
  echo "    3) tcp  — TLS multi-link only (the original transport)" >&2
  echo "    4) tun  — L3 IP tunnel; sub-menu picks how it crosses the wire" >&2
  echo "              (udp/icmp/gre/ipip/ipx datagram pool, or tcp/TLS)" >&2
  read -rp "Choose [1]: " TR </dev/tty
  case "${TR:-1}" in
    1) TRANSPORT=auto ;;
    2) TRANSPORT=udp ;;
    3) TRANSPORT=tcp ;;
    4) TRANSPORT=tun; ask_tun_encap ;;
    *) die "invalid transport" ;;
  esac
}

# ask_tun_encap picks HOW the L3 tun (transport "tun") crosses the wire and sets
# TUN_ENCAP. The datagram encaps (udp/icmp/gre/ipip/ipx) use carrier "dgtun" — a
# routed TUN over a pool of datagram carriers, shared-key auth, no cert/domain.
# "tcp" keeps the classic L3-over-multi-link-TLS (carrier "l3mtcp", needs a cert).
ask_tun_encap(){
  echo >&2
  echo "  How should the L3 tunnel cross the wire?" >&2
  echo "    1) udp  — datagram pool over UDP (recommended)" >&2
  echo "    2) icmp — datagram pool inside ping/ICMP (best when only ICMP gets through)" >&2
  echo "    3) gre  — datagram pool as GRE" >&2
  echo "    4) ipip — datagram pool as IP-in-IP" >&2
  echo "    5) ipx  — datagram pool over a raw IP protocol number" >&2
  echo "    6) tcp  — L3 over TLS: the mtcp multi-link pool or one TLS link (needs a domain + certificate)" >&2
  read -rp "Choose [1]: " TE </dev/tty
  TUN_PROTO=""
  case "${TE:-1}" in
    1) TUN_ENCAP=udp ;;
    2) TUN_ENCAP=icmp ;;
    3) TUN_ENCAP=gre ;;
    4) TUN_ENCAP=ipip ;;
    5) TUN_ENCAP=ipx; ask_ipx_proto ;;
    6) TUN_ENCAP=tcp; ask_tun_tls_mode ;;
    *) die "invalid tun encapsulation" ;;
  esac
}

# ask_tun_tls_mode sets CARRIER for a tun carried over TLS (tun -> tcp). Both
# choices run the stream engine with hs0 as a side channel and forward the user
# ports exactly like the tcp transport; they differ only in the link pool:
#   l3mtcp = the mtcp multi-link pool (self-sizing TLS links, 2 up to the configured ceiling)
#   tls    = a single TLS link
# Plain mtcp (no TUN) is transport tcp -> mtcp; under "tun" there is always hs0.
ask_tun_tls_mode(){
  echo >&2
  echo "  TLS mode for the tun:" >&2
  echo "    1) mtcp + tun — the mtcp multi-link pool (self-sizing TLS links) + a tun interface (recommended, fastest)" >&2
  echo "    2) tls  + tun — one TLS link + a tun interface (fewer connections, but far slower where each connection is throttled)" >&2
  echo "    (Users' traffic rides the user ports. The tun here is a side channel for ping and light" >&2
  echo "     traffic, not for bulk — for bulk over a routed tun choose tun → udp or icmp.)" >&2
  read -rp "Choose [1]: " M </dev/tty
  case "${M:-1}" in 1) CARRIER=l3mtcp ;; 2) CARRIER=tls ;; *) die "invalid mode" ;; esac
}

# tun_tls_carrier normalizes the carrier a tun -> tcp link carries: l3mtcp or
# tls; anything else (an old link) is the multi-link pool, as it always was.
tun_tls_carrier(){ case "${CARRIER:-}" in tls) CARRIER=tls ;; *) CARRIER=l3mtcp ;; esac; }

# tun_tls_label names the carrier for messages.
tun_tls_label(){ [ "$CARRIER" = tls ] && echo "one TLS link" || echo "mtcp multi-link pool"; }

# ---------- input validators -------------------------------------------------
# These guard the values that land in the tunnel config JSON and in the hs2://
# link, so one bad entry can never write invalid JSON (which breaks the service)
# or — because many of these travel in the link — break BOTH servers.

# valid_uint V MIN MAX — true if V is a base-10 integer in [MIN,MAX] with NO
# superfluous leading zero. Leading zeros must be rejected BEFORE any arithmetic
# test: under set -euo pipefail, `[ 08 -le N ]` is fine but a value like "08"
# emitted as a BARE JSON number ("mtu": 08) is invalid JSON. "0" alone is legal.
valid_uint(){ # value min max
  case "${1:-}" in
    ''|*[!0-9]*) return 1 ;;   # empty or non-digit
    0) ;;                      # a single zero is fine
    0*) return 1 ;;            # any other leading zero -> invalid/octal JSON
  esac
  # 2>/dev/null: a value longer than bash's integer width would otherwise leak
  # a raw "[: integer expression expected" — it is simply out of range, reject it.
  [ "$1" -ge "$2" ] 2>/dev/null && [ "$1" -le "$3" ] 2>/dev/null
}

# valid_domain NAME — true for a plausible hostname or IPv4 literal carrying no
# character that would break a JSON string or the '|'-delimited link ('"', '\',
# '|', spaces are all outside the allowed set).
valid_domain(){ # name
  case "${1:-}" in
    ''|-) return 1 ;;
    *[!a-zA-Z0-9.-]*) return 1 ;;   # letters, digits, dot, hyphen only
    .*|-*|*.|*-) return 1 ;;        # no leading/trailing dot or hyphen
    *..*) return 1 ;;               # no empty label
  esac
  [ "${#1}" -le 253 ]
}

# valid_hostport HP — true for a panel address host:port that is safe to put in
# a JSON string and in the '|'-delimited link, and that ends in a real port. The
# host grammar is deliberately permissive (hostname, IPv4, bracketed IPv6,
# underscore names a panel may use): the engine's `hs2 check` validates the
# address semantics, so the installer only has to keep out the characters that
# would break the JSON or the link ('"', '\', '|', whitespace) and require a
# numeric port, rather than being stricter than the engine it configures.
valid_hostport(){ # host:port
  local hp="${1:-}" port
  case "$hp" in
    '') return 1 ;;
    *'"'*|*'\'*|*'|'*|*[[:space:]]*) return 1 ;;   # JSON/link-breaking chars
    *:*) ;; *) return 1 ;;                          # must carry a :port
  esac
  port=${hp##*:}
  valid_uint "$port" 1 65535
}

# ask_domain PROMPT — read DOMAIN from the tty, require a valid hostname, re-ask
# on a bad entry (it is TLS-critical and travels in the link).
ask_domain(){ # prompt
  while :; do
    read -rp "$1" DOMAIN </dev/tty || die "a domain is required"
    valid_domain "$DOMAIN" && return 0
    warn "Enter a domain name (letters, digits, '.', '-' only), e.g. tunnel.example.com."
  done
}

# ask_panel PROMPT — read PANEL from the tty (default 127.0.0.1:8443), require a
# valid host:port, re-ask on a bad entry.
ask_panel(){ # prompt
  while :; do
    read -rp "$1" PANEL </dev/tty || die "a panel address is required"
    PANEL=${PANEL:-127.0.0.1:8443}
    valid_hostport "$PANEL" && return 0
    warn "Enter the panel address as host:port, e.g. 127.0.0.1:8443."
  done
}

# bin_has_ports: the installed hs2 binary routes Iran user ports per port
# (`hs2 ports`, port_map). An older one prints "unknown command" for it.
bin_has_ports(){
  local out
  out=$("$BIN" ports 2>&1) || true
  case "$out" in *"unknown command"*|"") return 1 ;; esac
  return 0
}

# valid_target HP — a port_map target exactly as the binary accepts it: a
# non-empty host (a bare name/IPv4, or a [bracketed] IPv6) and a numeric port,
# plus valid_hostport's JSON/link-safe characters — so setup never dies at the
# very end on a target `hs2 check` would refuse.
valid_target(){ # host:port
  local hp="${1:-}" host
  valid_hostport "$hp" || return 1
  host=${hp%:*}
  case "$host" in
    '') return 1 ;;
    \[*\]) [ -n "${host:1:${#host}-2}" ] ;;
    *:*|*\[*|*\]*) return 1 ;;
    *) return 0 ;;
  esac
}

# ask_kharej_targets: where the Iran server's user ports go on this kharej
# server. Sets PANEL (the default panel, expose: every port without its own
# target goes there) and PMJ (the port_map JSON fragment, "" for none).
ask_kharej_targets(){
  echo >&2
  info "The Iran server opens the user ports; THIS server decides where each one goes:"
  info "a port with its own target goes there, every other port goes to the default panel."
  ask_panel "Default panel inbound on this server (every Iran user port without its own target) [127.0.0.1:8443]: "
  ask_port_map
}

# ask_port_map sets PMJ: the JSON fragment ', "port_map": "…"' for the Iran
# user ports that get their OWN target here, or "" when every port goes to the
# default panel. Entries: "2053" (= 127.0.0.1:2053, the same port here) or
# "2053=host:port". Skipped, with a note, when the installed hs2 predates it.
ask_port_map(){
  local pm e p tgt out bad ents
  PMJ=""
  if ! bin_has_ports; then
    info "Per-port targets need a newer hs2 binary (menu → Upgrade): every Iran user port goes to $PANEL for now."
    return 0
  fi
  while :; do
    read -rp "Iran user ports with their OWN inbound here (e.g. 2053,2083 — each to the same port on 127.0.0.1; 2053=127.0.0.1:2096 for another; Enter = none): " pm </dev/tty || pm=""
    pm=${pm// /}
    out=""; bad=""
    IFS=, read -ra ents <<< "$pm"
    for e in ${ents[@]+"${ents[@]}"}; do   # (an empty array is "unbound" to bash < 4.4 under set -u)
      [ -n "$e" ] || continue
      p=${e%%=*}
      valid_uint "$p" 1 65535 || { bad="'$p' is not a port (1-65535)"; break; }
      if [ "$e" != "$p" ]; then
        tgt=${e#*=}
        valid_target "$tgt" || { bad="'$tgt' is not host:port (e.g. 127.0.0.1:2096)"; break; }
      fi
      case ",$out," in *",$p,"*|*",$p="*) bad="port $p is listed twice"; break ;; esac
      out="${out:+$out,}$e"
    done
    [ -n "$out$bad" ] || { info "Every Iran user port goes to $PANEL (add per-port targets any time: Tunnel manager → Ports)."; return 0; }
    [ -z "$bad" ] && break
    warn "$bad — try again."
  done
  PMJ=", \"port_map\": \"$out\""
  info "Own targets: $out (a bare port = the same port on 127.0.0.1). Every other Iran user port → $PANEL."
}

# ask_ipx_proto sets TUN_PROTO: the raw IP protocol number the ipx encapsulation
# rides on. It must be the SAME number on both servers. 253 is the default
# (experimental range); 1/4/6/17/47 are taken by ICMP/IPIP/TCP/UDP/GRE. The
# installer only enforces the structural rule (0-255, no leading zero); the
# engine's `hs2 check` rejects numbers already assigned to a real protocol.
ask_ipx_proto(){
  read -rp "IPX raw IP protocol number (same on both servers) [253]: " IPXP </dev/tty
  IPXP=${IPXP:-253}
  valid_uint "$IPXP" 0 255 || die "protocol number must be an integer 0-255 with no leading zero (253 is the default)"
  TUN_PROTO="$IPXP"
}

# raw_encap: the tun rides a bare IP protocol (icmp/gre/ipip/ipx) — no ports.
raw_encap(){ [ "${TRANSPORT:-}" = tun ] && case "${TUN_ENCAP:-}" in icmp|gre|ipip|ipx) true ;; *) false ;; esac; }

# raw_encap_wire names what a raw encapsulation needs open on the path.
raw_encap_wire(){
  case "$TUN_ENCAP" in
    icmp) echo "ICMP echo (ping)" ;;
    gre)  echo "IP protocol 47 (GRE)" ;;
    ipip) echo "IP protocol 4 (IP-in-IP)" ;;
    ipx)  echo "IP protocol ${TUN_PROTO:-253}" ;;
  esac
}

# ask_tunnel_port PROMPT sets TPORT and PSUF (":PORT", appended to the listen
# address and to the link's endpoint). The raw encapsulations have no ports, so
# nothing is asked for them: the address is the bare IP and PSUF is empty.
ask_tunnel_port(){ # prompt
  if raw_encap; then
    TPORT=""; PSUF=""
    info "tun over $TUN_ENCAP is a bare IP protocol: no tunnel port. The path must pass $(raw_encap_wire)."
    return 0
  fi
  read -rp "$1 [2096]: " TPORT </dev/tty; TPORT=${TPORT:-2096}
  case "$TPORT" in *[!0-9]*) die "the tunnel port must be a number" ;; esac
  [ "$TPORT" -ge 1 ] && [ "$TPORT" -le 65535 ] || die "the tunnel port must be 1-65535"
  PSUF=":$TPORT"
}

# dgtun_proto_line ENCAP prints the optional  "proto": N  config line — only for
# the ipx encapsulation and only when a non-default protocol number was chosen
# (253/0 = default, left out of the config). Empty for every other case.
dgtun_proto_line(){
  if [ "$1" = ipx ] && [ -n "$TUN_PROTO" ] && [ "$TUN_PROTO" != 253 ] && [ "$TUN_PROTO" != 0 ]; then
    printf '\n  "proto": %s,' "$TUN_PROTO"
  fi
}

# ask_tun_params sets TUNIF (interface name, cosmetic/per-server) and TUNMTU for
# tun mode. The MTU is carried in the hs2:// link so both sides always match; the
# interface name may differ per server.
ask_tun_params(){
  local def; def=$(free_iface)
  while :; do
    read -rp "TUN interface name on THIS server [$def]: " TUNIF </dev/tty; TUNIF=${TUNIF:-$def}
    case "$TUNIF" in ''|*[!a-zA-Z0-9_-]*) warn "Use letters, digits, '_' and '-' only."; continue ;; esac
    [ ${#TUNIF} -le 15 ] || { warn "An interface name is at most 15 characters."; continue; }
    if iface_taken "$TUNIF"; then warn "$TUNIF is already used by another tunnel or interface here — pick another (Enter = $def)."; continue; fi
    break
  done
}
ask_tun_mtu(){
  # Bare JSON number + travels in the link: a leading zero ("01320") is invalid
  # JSON on BOTH ends. The range only rules out values that are not an MTU at all
  # (the engine itself just WARNs outside 1200-1500 and runs, so the installer
  # must not be stricter than it): 68 is the IPv4 minimum, 65535 the IP maximum.
  # Re-ask on a bad value instead of aborting the whole wizard (a single typo
  # used to `die` after a dozen earlier answers).
  while :; do
    read -rp "TUN MTU (1320 matches Backhaul; kept in sync with the other side) [1320]: " TUNMTU </dev/tty
    TUNMTU=${TUNMTU:-1320}
    if valid_uint "$TUNMTU" 68 65535; then break; fi
    warn "MTU must be an integer 68-65535 with no leading zero (1320 is the default)."
  done
}

# ask_direction sets DIRECTION=direct|reverse. Direction is WHO STARTS the
# connection; it does not change which side has the users (iran) or the panel
# (kharej). In direct, Iran dials out to Kharej (classic). In reverse, Kharej
# dials in to Iran, so the first SYN originates abroad — better when
# outbound-from-Iran is filtered, or Kharej is behind NAT.
ask_direction(){
  echo >&2
  echo "  Direction (who starts the tunnel connection):" >&2
  echo "    1) direct  — Iran dials out to Kharej (default, classic)" >&2
  echo "    2) reverse — Kharej dials in to Iran (SYN starts abroad)" >&2
  read -rp "Choose [1]: " DIR </dev/tty
  case "${DIR:-1}" in 1) DIRECTION=direct ;; 2) DIRECTION=reverse ;; *) die "invalid direction" ;; esac
}

# The LISTENER side always generates the link (it knows its own endpoint); the
# DIALER side pastes it. Direction decides which physical server is which:
#   direct : listener = kharej (exit) , dialer = iran (edge)
#   reverse: listener = iran  (edge) , dialer = kharej (exit)

show_link(){ # endpoint domain shared panel carrier udp transport direction [mtu] [encap] [proto]
  # Fields 12 and 13 are this tunnel's service name and tun subnet, so the
  # other server runs it under the same name on the same addresses.
  local L; L=$(encode_link "$1|$2|$3|$4|$5|$6|$7|$8|${9:-}|${10:-}|${11:-}|$UNIT|$TUN_BASE")
  echo >&2; hr
  ok "SETUP LINK — copy it to the OTHER server:"
  _c '1;33' "hs2://$L"
  hr
}

# parse_link reads a pasted hs2:// link into ENDPOINT DOMAIN SHARED PANEL
# CARRIER UDP TRANSPORT DIRECTION MTU ENCAP PROTO LNAME LSUBNET (with sensible
# defaults for older links; MTU/ENCAP/PROTO are only used by tun mode — PROTO is
# the ipx protocol number, so the other side never asks it; LNAME/LSUBNET are
# the tunnel's service name and tun subnet — an older link means the default
# tunnel "hs2" on 10.77.0.0/30, exactly what it always was).
parse_link(){
  read -rp "Paste the hs2:// setup link from the OTHER server: " RAW </dev/tty
  RAW=${RAW#hs2://}
  local DEC; DEC=$(decode_link "$RAW") || die "invalid link"
  IFS='|' read -r ENDPOINT DOMAIN SHARED PANEL CARRIER UDP TRANSPORT DIRECTION MTU ENCAP PROTO LNAME LSUBNET <<< "$DEC"
  [ -n "$ENDPOINT" ] && [ -n "$SHARED" ] || die "link is missing fields"
  # Every field lands verbatim in a JSON string of THIS server's config (and
  # some in commands). A '"' or '\' in a hand-made or tampered link let it
  # write extra JSON keys that still parse (the last duplicate key wins in
  # hs2) — e.g. an sni of  x", "forward_ports": "22  — so refuse any field with
  # a JSON-breaking character, whitespace or a control character.
  local _f
  for _f in "$ENDPOINT" "$DOMAIN" "$SHARED" "$PANEL" "$CARRIER" "$UDP" "$TRANSPORT" "$DIRECTION" "$MTU" "$ENCAP" "$PROTO" "$LNAME" "$LSUBNET"; do
    case "$_f" in
      *'"'*|*'\'*|*[[:space:]]*|*[[:cntrl:]]*) die "the link carries an invalid character in a field — regenerate it on the OTHER server (never edit a link by hand)." ;;
    esac
  done
  # udp is written as a BARE JSON value, so it must be exactly true/false
  # (true,"forward_ports":"22" has no quote-free escape otherwise).
  case "${UDP:-}" in ''|true|false) ;; *) die "the link carries an invalid udp field — regenerate it on the OTHER server." ;; esac
  CARRIER=${CARRIER:-mtcp}; UDP=${UDP:-false}
  if [ -z "$TRANSPORT" ]; then
    case "$CARRIER" in udp) TRANSPORT=udp ;; auto) TRANSPORT=auto ;; *) TRANSPORT=tcp ;; esac
  fi
  DIRECTION=${DIRECTION:-direct}
  # An OLD 9-field tun link had no ENCAP and was always the classic l3mtcp path,
  # so default a tun link's ENCAP to "tcp" to keep those links working.
  [ -z "${ENCAP:-}" ] && [ "$TRANSPORT" = "tun" ] && ENCAP=tcp
  ENCAP=${ENCAP:-}
  # Sanitize the two numbers the link carries, so a hand-edited or third-party
  # link can never write invalid JSON on THIS side. PROTO blanks on a bad value
  # (ipx_proto_from_link then re-asks it, as for an older link that omits it).
  # MTU cannot be re-asked on the pasting side, so we only reject a value that
  # would be invalid JSON (non-numeric, or a leading zero); any valid-JSON
  # integer is kept verbatim — the engine accepts any MTU and only WARNs on an
  # unusual one, so the installer must not reject a value an already-issued link
  # legitimately carries (and `hs2 check` at write time catches a truly bad one).
  valid_uint "${PROTO:-}" 0 255 || PROTO=""
  case "${MTU:-}" in
    ''|-) MTU="" ;;
    *[!0-9]*) die "the link carries a non-numeric MTU ($MTU) — regenerate it on the OTHER server." ;;
    0|[1-9]*) : ;;   # valid JSON integer (0, or no leading zero) — keep as the peer set it
    *) die "the link carries a malformed MTU ($MTU, leading zero) — regenerate it on the OTHER server." ;;
  esac
  LNAME=${LNAME:-hs2}; LSUBNET=${LSUBNET:-10.77.0.0}
}

# ipx_proto_from_link sets TUN_PROTO for the ipx encapsulation from the link:
# the side that made the link already chose it, and it must be the same number on
# both servers. Only an older link without the number makes this side ask.
ipx_proto_from_link(){
  if [ -n "${PROTO:-}" ]; then
    TUN_PROTO="$PROTO"; ok "IPX protocol number from the link: $PROTO."
  else
    ask_ipx_proto
  fi
}

# ---------- KHAREJ (foreign server, the panel side) --------------------------
# recommend_links runs the binary's resource-aware link-ceiling advisor
# (hs2 recommend-links), never failing the caller under `set -euo pipefail`.
# Its output is used ONLY when the command succeeds: an older binary prints
# "unknown command" on stdout and exits 2, and that must never be shown as if
# it were this server's hardware. A missing or older binary yields no output,
# which every caller treats as "unknown".
recommend_links(){
  local out
  out=$("$BIN" recommend-links "$@" 2>/dev/null) && printf '%s\n' "$out"
  return 0
}

# use_auto_link_ceiling makes a NEW config's link-pool ceiling AUTO: it writes
# "max_links": 0, which the binary resolves from THIS server's RAM/cores at
# every start (tune.RecommendedMaxLinks: one link per 32 MB of RAM, at most 500,
# at most 128 below 4 cores, never below the old 32/48/64 profile value; a
# 16 GB / 4-core server gets 500). A server resized up or down then
# gets the matching ceiling on its next start without anyone editing the
# config, and an older binary reads 0 as its fixed 32, so a rollback still
# runs. The ceiling actually in use is printed at every start and shown by
# `hs2 status`, `hs2 doctor` and the Link pool menu. Called once per setup,
# after install_binary. It never touches an EXISTING install (that path runs
# migrate_config, which keeps max_links as it is).
use_auto_link_ceiling(){
  local why
  LINK_MAX=0
  why=$(recommend_links --why)
  if [ -n "$why" ]; then
    info "Link-pool ceiling: auto (max_links 0) — follows this server's hardware at every start; right now: $why."
  else
    # The kept binary predates the auto ceiling: it reads 0 as its fixed 32.
    # The config still says auto, so it takes effect once hs2 is upgraded.
    info "Link-pool ceiling: auto (max_links 0). The installed hs2 binary predates it and runs it as a fixed 32 until hs2 is upgraded (menu → Upgrade)."
  fi
  info "The pool self-sizes between $LINK_MIN and that ceiling. In reverse mode the effective ceiling is the lower of the two servers'."
}

# link_pool_note says, once the direction and the carrier are known (end of
# setup), how many parallel links this tunnel can run at peak — the
# visibility trade-off — where this server's ceiling is the one that counts:
# an Iran server (either direction) or a reverse Kharej. A direct Kharej's
# own max_links is not applied (the Iran server's ceiling sets the count), and
# a carrier without a link pool runs one connection. role: iran|kharej.
link_pool_note(){
  case "${CARRIER:-}" in mtcp|l3mtcp|dgtun) ;; *) return 0 ;; esac
  # TUN_ENCAP is the link-making side's choice (default udp), ENCAP what a
  # pasted link carries — either one saying icmp is this tunnel's.
  if [ "${CARRIER:-}" = dgtun ] && { [ "${TUN_ENCAP:-}" = icmp ] || [ "${ENCAP:-}" = icmp ]; }; then
    # tun over icmp has its own ceiling (8): every carrier is one echo id
    # between the same two IPs, so more add no bandwidth (one path, one
    # policer) — only a ping-unlike pattern. A fixed max_links overrides it.
    info "Link pool: tun over icmp runs at most 8 carriers — each is one echo id between the same two IPs, so more would add no bandwidth, only a ping-unlike pattern (a fixed max in Tuning → Link pool overrides it)."
    return 0
  fi
  if [ "$1" = kharej ] && [ "${DIRECTION:-}" = direct ]; then
    info "Link pool: in direct mode the Iran server's ceiling sets how many parallel links this tunnel runs at peak (this server's max_links is not applied here)."
    return 0
  fi
  local rec
  rec=$(recommend_links | awk 'NR==1{print $1}')
  case "$rec" in ''|*[!0-9]*) return 0 ;; esac
  [ "$rec" -gt 64 ] || return 0
  local whose="this server's ceiling"
  [ "${DIRECTION:-}" = reverse ] && whose="the lower of the two servers' ceilings; this one's is $rec"
  info "At peak this tunnel can run up to $rec parallel links between the two servers ($whose) — more noticeable to an outside observer than a handful (opened only under load, at most ~10 new ones a second, closed in quiet hours). A lower fixed max (Tuning → Link pool) trades peak capacity for a smaller pattern — your call."
}

setup_kharej(){
  hr; info "KHAREJ setup (foreign server — the panel side)"; hr
  auto_backup
  install_prereqs
  install_binary
  use_auto_link_ceiling
  ask_direction
  if [ "$DIRECTION" = "direct" ]; then
    ask_service_name     # this side makes the link, so it names the tunnel
    echo >&2; info "This server's IP addresses:"; show_ips
    echo "   (Public IP = the address the OTHER server connects to; it goes into the link.)" >&2
    local defip; defip=$(first_public_ip)
    read -rp "Public IP of THIS kharej server [$defip]: " PUBIP </dev/tty; PUBIP=${PUBIP:-$defip}
    ip_is_local "$PUBIP" || info "$PUBIP is not on a local interface — treating it as a NAT/public IP of this server (the other side will connect to it)."
    [ -n "$PUBIP" ] || die "public IP required"
    ask_transport
    kharej_listener      # direct: kharej listens and generates the link
  else
    kharej_dialer        # reverse: kharej dials the iran edge (pastes the link)
  fi
  link_pool_note kharej
}

# kharej_listener: direct exit. Kharej listens for the iran edge and generates
# the link. (This is the classic flow.)
kharej_listener(){
  ask_subnet; TUNIF=$(free_iface)
  ask_tunnel_port "Tunnel port (clients never see this)"
  ask_bind_ip
  local SHARED; SHARED=$(openssl rand -hex 32)
  # Per-install cover-page seed (128-bit), INDEPENDENT of the shared key so the
  # public cover page can never leak anything about the secret. Only the builtin
  # cover uses it; a custom backend_addr ignores it. See hs2-src/cmd/hs2/cover.go.
  local COVER_SEED; COVER_SEED=$(openssl rand -hex 16)
  local PANEL="-" LMTU="" PMJ=""
  mkdir -p "$(dirname "$CFG")"

  if [ "$TRANSPORT" = "tcp" ]; then
    ask_kharej_targets
    port_free "$TPORT" || die "TCP port $TPORT is already in use — pick another."
    ask_domain "Domain (its A record must point to $PUBIP): "
    echo >&2
    echo "  TLS mode:  1) mtcp (recommended)  2) l3mtcp  3) tls" >&2
    read -rp "Choose [1]: " M </dev/tty
    case "${M:-1}" in 1) CARRIER=mtcp ;; 2) CARRIER=l3mtcp ;; 3) CARRIER=tls ;; *) die "invalid mode" ;; esac
    read -rp "Also forward UDP on the user ports? [y/N]: " U </dev/tty
    case "$U" in y|Y|yes) UDP=true ;; *) UDP=false ;; esac
    local certpair CERT KEY
    certpair=$(get_cert "$DOMAIN" "$PUBIP"); CERT=${certpair%%|*}; KEY=${certpair##*|}
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": false,
  "addr": "$BINDADDR:$TPORT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1380,
  "backend_addr": "builtin",
  "cover_seed": "$COVER_SEED",
  "shared_key": "$SHARED",
  "cert_file": "$CERT", "key_file": "$KEY",
  "expose": "$PANEL"${PMJ}
}
EOF
  elif [ "$TRANSPORT" = "tun" ] && [ "$TUN_ENCAP" = "tcp" ]; then
    # L3 tunnel over multi-link TLS (l3mtcp). Kharej is the TLS server here, so
    # the cert lives on kharej (like direct tcp). The TUN is a routed side
    # channel; the panel inbound is forwarded exactly like the tcp transport:
    # the iran edge opens the user ports and every connection rides a stream to
    # the panel set here (expose).
    port_free "$TPORT" || die "TCP port $TPORT is already in use — pick another."
    ask_kharej_targets
    ask_domain "Domain (its A record must point to $PUBIP): "
    ask_tun_params; ask_tun_mtu; LMTU="$TUNMTU"; tun_tls_carrier
    read -rp "Also forward UDP on the user ports? [y/N]: " U </dev/tty
    case "$U" in y|Y|yes) UDP=true ;; *) UDP=false ;; esac
    local certpair CERT KEY
    certpair=$(get_cert "$DOMAIN" "$PUBIP"); CERT=${certpair%%|*}; KEY=${certpair##*|}
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": false,
  "addr": "$BINDADDR:$TPORT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": $TUNMTU,
  "backend_addr": "builtin",
  "cover_seed": "$COVER_SEED",
  "shared_key": "$SHARED",
  "cert_file": "$CERT", "key_file": "$KEY",
  "expose": "$PANEL"${PMJ}
}
EOF
  elif [ "$TRANSPORT" = "tun" ]; then
    # Datagram tun (carrier "dgtun"): a routed TUN over a POOL of datagram
    # carriers ($TUN_ENCAP). Shared-key auth only — NO cert, NO domain. Kharej is
    # the exit/panel side: every user port the iran edge opens arrives on the
    # tunnel's forwarder port and is handed to the panel (expose). The user ports
    # themselves are asked once, on iran; the ipx number travels in the link.
    [ "$TUN_ENCAP" != "udp" ] || udp_port_free "$TPORT" || die "UDP port $TPORT is already in use — pick another."
    ask_tun_params
    ask_kharej_targets
    LMTU=1280; CARRIER=dgtun; DOMAIN="-"; UDP=false
    info "Tunnel MTU is fixed at 1280 here — it leaves room for the datagram path's obfuscation and FEC overhead and is the same on both ends automatically (tun-over-TCP asks for an MTU; the datagram carriers do not)."
    local PROTOLINE; PROTOLINE=$(dgtun_proto_line "$TUN_ENCAP")
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "dgtun", "encap": "$TUN_ENCAP", "reverse": false,
  "addr": "$BINDADDR$PSUF",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1280,
  "shared_key": "$SHARED",${PROTOLINE}
  "expose": "$PANEL"${PMJ},
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER
}
EOF
  else
    udp_port_free "$TPORT" || die "UDP port $TPORT is already in use — pick another."
    [ "$TRANSPORT" = "auto" ] && { port_free "$TPORT" || die "auto also needs TCP port $TPORT free — pick another."; }
    CARRIER=$(transport_to_carrier "$TRANSPORT"); DOMAIN="-"; UDP=false
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": false,
  "addr": "$BINDADDR:$TPORT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1280,
  "shared_key": "$SHARED"
}
EOF
  fi
  chmod 600 "$CFG"; write_service kharej; start_service kharej
  ok "KHAREJ side is running (direct, transport: $TRANSPORT) and waits for the Iran server."
  info "The tunnel is tested end-to-end when you paste the link on the Iran server."
  local ENCAP_ARG="" PROTO_ARG=""; [ "$TRANSPORT" = "tun" ] && ENCAP_ARG="$TUN_ENCAP"
  [ "$ENCAP_ARG" = ipx ] && PROTO_ARG="${TUN_PROTO:-253}"
  show_link "$PUBIP$PSUF" "$DOMAIN" "$SHARED" "$PANEL" "$CARRIER" "$UDP" "$TRANSPORT" "direct" "$LMTU" "$ENCAP_ARG" "$PROTO_ARG"
  if [ "$TRANSPORT" = "tun" ] && [ "$TUN_ENCAP" = "tcp" ]; then
    info "L3 tunnel on $TUNIF once up: this kharej = $TUN_IP_KHAREJ, iran = $TUN_IP_IRAN (MTU $LMTU)."
    info "The user ports are opened on the iran side (asked there); here they reach $PANEL$([ -n "$PMJ" ] && echo ", or their own target")."
  elif [ "$TRANSPORT" = "tun" ]; then
    info "Datagram L3 tunnel on $TUNIF once up: this kharej = $TUN_IP_KHAREJ, iran = $TUN_IP_IRAN (encap $TUN_ENCAP)."
    info "The user ports are opened on the iran side (asked there); here they reach $PANEL$([ -n "$PMJ" ] && echo ", or their own target")."
  fi
  info "On the Iran server: bash install.sh → 2 (Iran) → direction 'direct' → paste the link."
  info "It runs there as service $UNIT too (the name is in the link)."
  info "Then check this side any time:  hs2-menu → 3) Tunnel manager → $UNIT  — it shows ✓ connected once the other server is up."
  tunnel_summary
}

# kharej_dialer: reverse exit. Kharej DIALS the iran edge; it pastes the link
# iran generated (which carries iran's endpoint) and forwards to the panel.
kharej_dialer(){
  local PMJ=""
  VERIFY_PEER=1   # the iran edge is already waiting: start_service proves the tunnel
  parse_link
  [ "$DIRECTION" = "reverse" ] || die "this link is a DIRECT link; for reverse, generate the link on the IRAN side first."
  adopt_service_name; check_link_subnet; TUNIF=$(free_iface)
  ask_egress_ip
  ok "Link OK — will dial the iran edge at $ENDPOINT (transport $TRANSPORT)."
  mkdir -p "$(dirname "$CFG")"
  if [ "$TRANSPORT" = "tcp" ]; then
    ask_kharej_targets
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": true,
  "addr": "$ENDPOINT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1380,
  "shared_key": "$SHARED",
  "expose": "$PANEL"${PMJ},
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service kharej; start_service kharej
    echo >&2; hr
    dialer_done "KHAREJ ready (reverse, tcp). It dials in to the Iran edge and forwards to $PANEL."
  elif [ "$TRANSPORT" = "tun" ] && [ "$ENCAP" = "tcp" ]; then
    # Reverse tun: kharej DIALS the iran edge (TLS client) and runs the L3 pipe.
    # MTU comes from the link so both sides match. The user ports iran opens
    # ride streams to the panel set here (expose), exactly like reverse tcp.
    [ -n "$MTU" ] || die "this link has no MTU field — regenerate it on the iran edge with the new installer."
    tun_tls_carrier   # the link says mtcp pool (l3mtcp) or one TLS link (tls)
    ask_tun_params
    ask_kharej_targets
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": true,
  "addr": "$ENDPOINT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": $MTU,
  "shared_key": "$SHARED",
  "expose": "$PANEL"${PMJ},
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service kharej; start_service kharej
    echo >&2; hr
    dialer_done "KHAREJ ready (reverse, tun over TLS: $(tun_tls_label)). It dials in to the Iran edge and forwards to $PANEL."
    info "L3 tunnel on $TUNIF once up: this kharej = $TUN_IP_KHAREJ, iran = $TUN_IP_IRAN (MTU $MTU)."
  elif [ "$TRANSPORT" = "tun" ]; then
    # Reverse datagram tun (carrier "dgtun", encap $ENCAP from the link): kharej
    # DIALS the iran edge. No cert/domain. Kharej is the exit/panel side: every
    # user port the iran edge opens arrives on the tunnel's forwarder port and is
    # handed to the panel (expose). The user ports were asked on iran, and the
    # ipx number comes with the link — neither is asked again here.
    [ "$ENCAP" = ipx ] && ipx_proto_from_link
    ask_tun_params
    ask_kharej_targets
    local PROTOLINE; PROTOLINE=$(dgtun_proto_line "$ENCAP")
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "dgtun", "encap": "$ENCAP", "reverse": true,
  "addr": "$ENDPOINT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1280,
  "shared_key": "$SHARED",${PROTOLINE}
  "expose": "$PANEL"${PMJ},
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service kharej; start_service kharej
    echo >&2; hr
    dialer_done "KHAREJ ready (reverse, tun / datagram pool over $ENCAP). It dials in to the Iran edge and forwards to $PANEL."
    info "Datagram L3 tunnel on $TUNIF once up: this kharej = $TUN_IP_KHAREJ, iran = $TUN_IP_IRAN (encap $ENCAP)."
  else
    # udp/auto: TUN IP tunnel on $TUNIF, no panel forwarding here.
    write_cfg_checked <<EOF
{
  "mode": "listen", "carrier": "$CARRIER", "reverse": true,
  "addr": "$ENDPOINT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_KHAREJ", "peer_ip": "$TUN_PEER_KHAREJ", "mtu": 1280,
  "shared_key": "$SHARED", "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service kharej; start_service kharej
    echo >&2; hr
    dialer_done "KHAREJ ready (reverse, $TRANSPORT / UDP+FEC). It dials in to the Iran edge."
    info "An IP tunnel is up on $TUNIF (kharej $TUN_IP_KHAREJ, iran $TUN_IP_IRAN). Route panel traffic over $TUNIF."
  fi
  info "Backhaul is untouched. Status/logs any time:  bash install.sh → 4"
  tunnel_summary
}

# ---------- IRAN (the user-facing edge) --------------------------------------
setup_iran(){
  hr; info "IRAN setup (the edge — where users connect)"; hr
  auto_backup
  install_prereqs
  install_binary
  use_auto_link_ceiling
  ask_direction
  if [ "$DIRECTION" = "direct" ]; then
    iran_dialer          # direct: iran dials out to kharej (pastes the link)
  else
    ask_service_name     # this side makes the link, so it names the tunnel
    echo >&2; info "This server's IP addresses:"; show_ips
    echo "   (Public IP = the address the OTHER server connects to; it goes into the link.)" >&2
    local defip; defip=$(first_public_ip)
    read -rp "Public IP of THIS iran server [$defip]: " PUBIP </dev/tty; PUBIP=${PUBIP:-$defip}
    ip_is_local "$PUBIP" || info "$PUBIP is not on a local interface — treating it as a NAT/public IP of this server (the other side will connect to it)."
    [ -n "$PUBIP" ] || die "public IP required"
    ask_transport
    iran_listener        # reverse: iran listens for kharej and generates the link
  fi
  link_pool_note iran
}

# iran_dialer: direct edge. Iran dials out to kharej; it pastes kharej's link.
iran_dialer(){
  VERIFY_PEER=1   # the kharej is already waiting: start_service proves the tunnel
  parse_link
  [ "$DIRECTION" = "direct" ] || die "this link is a REVERSE link; for reverse, run KHAREJ setup and paste it there instead."
  adopt_service_name; check_link_subnet; TUNIF=$(free_iface)
  ok "Link OK — kharej endpoint $ENDPOINT, transport $TRANSPORT (carrier $CARRIER)."
  ask_egress_ip
  mkdir -p "$(dirname "$CFG")"
  if [ "$TRANSPORT" = "tcp" ]; then
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053): " PORTS </dev/tty
    [ -n "$PORTS" ] || die "at least one port is required"
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      port_free "$p" || die "port $p is already in use on Iran (Backhaul or panel?). Pick another."
    done
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": false, "udp": $UDP,
  "addr": "$ENDPOINT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1380,
  "shared_key": "$SHARED",
  "forward_ports": "$PORTS", "peer_panel": "$PANEL",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP", "user_listen_ip": "$USERIP"
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    echo >&2; hr
    dialer_done "IRAN ready (direct, tcp). Users connect on port(s): $PORTS"
  elif [ "$TRANSPORT" = "tun" ] && [ "$ENCAP" = "tcp" ]; then
    # L3 tunnel over TLS (l3mtcp = mtcp pool, or tls = one link). Iran is the
    # TLS client here (validates the kharej's domain as SNI). MTU comes from the link so both
    # sides match; the interface name is a local choice. The user ports opened
    # here ride streams to the kharej panel, exactly like the tcp transport.
    [ -n "$MTU" ] || die "this link has no MTU field — regenerate it on the kharej with the new installer."
    tun_tls_carrier   # the link says mtcp pool (l3mtcp) or one TLS link (tls)
    ask_tun_params
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053; Enter = none, pure routed tun): " PORTS </dev/tty
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      port_free "$p" || die "port $p is already in use on Iran (Backhaul or panel?). Pick another."
    done
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": false, "udp": $UDP,
  "addr": "$ENDPOINT", "sni": "$DOMAIN",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": $MTU,
  "shared_key": "$SHARED",
  "forward_ports": "$PORTS", "peer_panel": "$PANEL", "user_listen_ip": "$USERIP",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    echo >&2; hr
    dialer_done "IRAN ready (direct, tun over TLS: $(tun_tls_label))."
    info "L3 tunnel on $TUNIF once up: this iran = $TUN_IP_IRAN, kharej = $TUN_IP_KHAREJ (MTU $MTU)."
    if [ -n "$PORTS" ]; then info "Users connect on port(s): $PORTS — each reaches the Kharej server's target for it (its default panel unless it has its own; Tunnel manager → Ports)."
    else warn "No user ports: pure routed tun. Users can NOT reach the panel through this server unless you route traffic toward $TUN_IP_KHAREJ yourself."; fi
  elif [ "$TRANSPORT" = "tun" ]; then
    # Datagram tun (carrier "dgtun", encap $ENCAP from the link): iran is the
    # edge, so it opens the user ports (forward_ports) and rides them over the
    # pool to the kharej exit, which hands them to its panel. No cert, no domain —
    # shared-key auth only. The ipx number comes with the link.
    [ "$ENCAP" = ipx ] && ipx_proto_from_link
    ask_tun_params
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053; Enter = none, pure routed tun): " PORTS </dev/tty
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      port_free "$p" || die "port $p is already in use on Iran (Backhaul or panel?). Pick another."
    done
    local PROTOLINE; PROTOLINE=$(dgtun_proto_line "$ENCAP")
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "dgtun", "encap": "$ENCAP", "reverse": false,
  "addr": "$ENDPOINT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1280,
  "shared_key": "$SHARED",${PROTOLINE}
  "forward_ports": "$PORTS", "user_listen_ip": "$USERIP",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER,
  "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    echo >&2; hr
    dialer_done "IRAN ready (direct, tun / datagram pool over $ENCAP)."
    if [ -n "$PORTS" ]; then info "Users connect on port(s): $PORTS — each reaches the Kharej server's target for it (its default panel unless it has its own; Tunnel manager → Ports)."
    else info "Pure routed L3 tunnel on $TUNIF: this iran = $TUN_IP_IRAN, kharej = $TUN_IP_KHAREJ. Route traffic toward $TUN_IP_KHAREJ."; fi
  else
    # udp/auto is a TUN IP tunnel on $TUNIF (not a port forwarder); no user ports.
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": false,
  "addr": "$ENDPOINT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1280,
  "shared_key": "$SHARED", "bind_local_ip": "$EGRESSIP"
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    echo >&2; hr
    dialer_done "IRAN ready (direct, $TRANSPORT / UDP+FEC)."
    info "An IP tunnel is up on $TUNIF (iran $TUN_IP_IRAN, kharej $TUN_IP_KHAREJ)."
    warn "$TRANSPORT is an IP tunnel only: no user port listens here, so users can NOT reach the panel through this server unless you route traffic over $TUNIF yourself. For a panel inbound choose tcp, or tun (udp or tcp)."
    [ "$TRANSPORT" = "auto" ] && info "auto: if UDP is blocked or too lossy, it falls back to TCP silently."
  fi
  info "Backhaul is untouched. Status/logs any time:  bash install.sh → 4"
  tunnel_summary
}

# iran_listener: reverse edge. Iran listens for the kharej (which dials in) and
# generates the link. For tcp it also opens the user ports; for udp/auto it is a
# TUN IP tunnel on hs0.
iran_listener(){
  ask_subnet; TUNIF=$(free_iface)
  ask_tunnel_port "Tunnel port to LISTEN on (kharej dials it)"
  ask_bind_ip
  local SHARED; SHARED=$(openssl rand -hex 32)
  # Per-install cover-page seed (128-bit), INDEPENDENT of the shared key so the
  # public cover page can never leak anything about the secret. Only the builtin
  # cover uses it; a custom backend_addr ignores it. See hs2-src/cmd/hs2/cover.go.
  local COVER_SEED; COVER_SEED=$(openssl rand -hex 16)
  local LMTU=""
  mkdir -p "$(dirname "$CFG")"

  if [ "$TRANSPORT" = "tcp" ]; then
    port_free "$TPORT" || die "TCP port $TPORT is already in use — pick another."
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053): " PORTS </dev/tty
    [ -n "$PORTS" ] || die "at least one port is required"
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      [ "$p" != "$TPORT" ] || die "user port $p is the tunnel port — pick another."
      port_free "$p" || die "user port $p is already in use on Iran. Pick another."
    done
    ask_domain "Domain for THIS iran server (its A record must point to $PUBIP): "
    echo >&2
    echo "  TLS mode:  1) mtcp (recommended)  2) l3mtcp  3) tls" >&2
    read -rp "Choose [1]: " M </dev/tty
    case "${M:-1}" in 1) CARRIER=mtcp ;; 2) CARRIER=l3mtcp ;; 3) CARRIER=tls ;; *) die "invalid mode" ;; esac
    read -rp "Also forward UDP on the user ports? [y/N]: " U </dev/tty
    case "$U" in y|Y|yes) UDP=true ;; *) UDP=false ;; esac
    # Reverse: THIS iran server is the TLS server, so the cert is obtained HERE
    # (in direct it would be on the kharej). The kharej dials in and validates
    # this domain as the TLS name, so it must match the cert.
    local certpair CERT KEY
    certpair=$(get_cert "$DOMAIN" "$PUBIP"); CERT=${certpair%%|*}; KEY=${certpair##*|}
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": true, "udp": $UDP,
  "addr": "$BINDADDR:$TPORT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1380,
  "backend_addr": "builtin",
  "cover_seed": "$COVER_SEED",
  "shared_key": "$SHARED",
  "cert_file": "$CERT", "key_file": "$KEY",
  "forward_ports": "$PORTS", "user_listen_ip": "$USERIP",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    ok "IRAN side is running (reverse, tcp) and waits for the Kharej server to dial in. Users will connect on port(s): $PORTS"
  elif [ "$TRANSPORT" = "tun" ] && [ "$TUN_ENCAP" = "tcp" ]; then
    # Reverse tun: iran LISTENS and is the TLS server, so the cert lives HERE.
    # The kharej dials in. The TUN is a routed side channel; the user ports
    # opened here ride streams to the kharej panel, exactly like reverse tcp.
    port_free "$TPORT" || die "TCP port $TPORT is already in use — pick another."
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053; Enter = none, pure routed tun): " PORTS </dev/tty
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      [ "$p" != "$TPORT" ] || die "user port $p is the tunnel port — pick another."
      port_free "$p" || die "user port $p is already in use on Iran. Pick another."
    done
    ask_domain "Domain for THIS iran server (its A record must point to $PUBIP): "
    ask_tun_params; ask_tun_mtu; LMTU="$TUNMTU"; tun_tls_carrier
    UDP=false
    if [ -n "$PORTS" ]; then
      read -rp "Also forward UDP on the user ports? [y/N]: " U </dev/tty
      case "$U" in y|Y|yes) UDP=true ;; *) UDP=false ;; esac
    fi
    local certpair CERT KEY
    certpair=$(get_cert "$DOMAIN" "$PUBIP"); CERT=${certpair%%|*}; KEY=${certpair##*|}
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": true, "udp": $UDP,
  "addr": "$BINDADDR:$TPORT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": $TUNMTU,
  "backend_addr": "builtin",
  "cover_seed": "$COVER_SEED",
  "shared_key": "$SHARED",
  "cert_file": "$CERT", "key_file": "$KEY",
  "forward_ports": "$PORTS", "user_listen_ip": "$USERIP",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    ok "IRAN side is running (reverse, tun over TLS: $(tun_tls_label)) and waits for the Kharej server to dial in."
    info "L3 tunnel on $TUNIF once up: this iran = $TUN_IP_IRAN, kharej = $TUN_IP_KHAREJ (MTU $LMTU)."
    if [ -n "$PORTS" ]; then info "Users connect on port(s): $PORTS — the Kharej server decides where each goes (its default panel unless a port has its own target; asked there)."
    else warn "No user ports: pure routed tun. Users can NOT reach the panel through this server unless you route traffic toward $TUN_IP_KHAREJ yourself."; fi
  elif [ "$TRANSPORT" = "tun" ]; then
    # Reverse datagram tun (carrier "dgtun", encap $TUN_ENCAP): iran LISTENS
    # (kharej dials in). No cert, no domain — shared-key auth only. Iran is the
    # edge, so it opens the user ports (forward_ports) and rides them over the pool.
    [ "$TUN_ENCAP" != "udp" ] || udp_port_free "$TPORT" || die "UDP port $TPORT is already in use — pick another."
    ask_tun_params
    ask_user_ip
    info "Users connect to these ports on this server. Each one is carried to the Kharej server, which sends it to its own target for that port if it has one (Tunnel manager → Ports there), else to its default panel."
    read -rp "User port(s) to open here, comma-separated (e.g. 8443,2053; Enter = none, pure routed tun): " PORTS </dev/tty
    for p in ${PORTS//,/ }; do
      valid_uint "$p" 1 65535 || die "user port '$p' must be a whole number 1-65535"
      [ "$p" != "$TPORT" ] || die "user port $p is the tunnel port — pick another."
      port_free "$p" || die "user port $p is already in use on Iran. Pick another."
    done
    LMTU=1280; CARRIER=dgtun; DOMAIN="-"; UDP=false
    info "Tunnel MTU is fixed at 1280 here — it leaves room for the datagram path's obfuscation and FEC overhead and is the same on both ends automatically (tun-over-TCP asks for an MTU; the datagram carriers do not)."
    local PROTOLINE; PROTOLINE=$(dgtun_proto_line "$TUN_ENCAP")
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "dgtun", "encap": "$TUN_ENCAP", "reverse": true,
  "addr": "$BINDADDR$PSUF",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1280,
  "shared_key": "$SHARED",${PROTOLINE}
  "forward_ports": "$PORTS", "user_listen_ip": "$USERIP",
  "min_links": $LINK_MIN, "max_links": $LINK_MAX, "per_link": $LINK_PER
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    ok "IRAN side is running (reverse, tun / datagram pool over $TUN_ENCAP) and waits for the Kharej server to dial in."
    if [ -n "$PORTS" ]; then info "Users connect on port(s): $PORTS — the Kharej server decides where each goes (its default panel unless a port has its own target; asked there)."
    else info "Pure routed L3 tunnel on $TUNIF: this iran = $TUN_IP_IRAN, kharej = $TUN_IP_KHAREJ."; fi
  else
    udp_port_free "$TPORT" || die "UDP port $TPORT is already in use — pick another."
    [ "$TRANSPORT" = "auto" ] && { port_free "$TPORT" || die "auto also needs TCP port $TPORT free — pick another."; }
    CARRIER=$(transport_to_carrier "$TRANSPORT"); DOMAIN="-"; UDP=false
    write_cfg_checked <<EOF
{
  "mode": "dial", "carrier": "$CARRIER", "reverse": true,
  "addr": "$BINDADDR:$TPORT",
  "iface": "$TUNIF", "local_cidr": "$TUN_SUBNET_IRAN", "peer_ip": "$TUN_PEER_IRAN", "mtu": 1280,
  "shared_key": "$SHARED"
}
EOF
    chmod 600 "$CFG"; write_service iran; start_service iran
    ok "IRAN side is running (reverse, $TRANSPORT / UDP+FEC) and waits for the Kharej server to dial in."
    info "An IP tunnel is up on $TUNIF (iran $TUN_IP_IRAN, kharej $TUN_IP_KHAREJ)."
    warn "$TRANSPORT is an IP tunnel only: no user port listens here, so users can NOT reach the panel through this server unless you route traffic over $TUNIF yourself. For a panel inbound choose tcp, or tun (udp or tcp)."
  fi
  # panel is set on the kharej side; leave it blank in the link. The ipx number
  # goes in the link so the kharej uses the same one without asking.
  local ENCAP_ARG="" PROTO_ARG=""; [ "$TRANSPORT" = "tun" ] && ENCAP_ARG="$TUN_ENCAP"
  [ "$ENCAP_ARG" = ipx ] && PROTO_ARG="${TUN_PROTO:-253}"
  show_link "$PUBIP$PSUF" "$DOMAIN" "$SHARED" "-" "$CARRIER" "$UDP" "$TRANSPORT" "reverse" "$LMTU" "$ENCAP_ARG" "$PROTO_ARG"
  info "On the Kharej server: bash install.sh → 1 (Kharej) → direction 'reverse' → paste the link."
  info "The tunnel is tested end-to-end there: that side only says ready once packets really cross."
  info "It runs there as service $UNIT too (the name is in the link)."
  info "Then check this side any time:  hs2-menu → 3) Tunnel manager → $UNIT  — it shows ✓ connected once the other server is up."
  tunnel_summary
}

# tunnel_summary: the facts to keep about the tunnel just set up.
tunnel_summary(){
  local ifc lc peer car
  ifc=$(jget "$CFG" iface); lc=$(jget "$CFG" local_cidr); peer=$(jget "$CFG" peer_ip); car=$(jget "$CFG" carrier)
  echo >&2; hr
  say " Service:  ${C_B}$UNIT${C_0}   (systemctl status $UNIT · journalctl -u $UNIT -f)"
  say " Config:   $CFG"
  if [ "$car" != mtcp ] && [ -n "$ifc" ]; then say " Tun:      $ifc  ${lc%/*} ↔ $peer"; fi
  say " Manage:   hs2-menu → 3) Tunnel manager → $UNIT"
  case "$car" in mtcp|l3mtcp|l3|tls|dgtun) say " Ports:    hs2-menu → 3) Tunnel manager → $UNIT → p) Ports  (user ports and where each one goes)" ;; esac
  hr
}

# ---------- uninstall & status ----------------------------------------------
# remove_tunnel UNIT: take one tunnel off this server — stop and disable its
# service, stop a straggler of THAT tunnel only, delete its tun interface (when
# no other tunnel's config names it), and remove its unit, config (+ .prev) and
# live status file. Other tunnels are not touched. Callers back up first.
remove_tunnel(){ # unit
  local u="$1" cfg pid ifc other c
  cfg=$(tm_cfg "$u"); [ -n "$cfg" ] || cfg=$(unit_cfg "$u")
  pid=$(tm_prop "$u" MainPID)
  systemctl disable --now "$u" >/dev/null 2>&1 || true
  sleep 1
  # Never `pkill -x hs2`: the other tunnels run the same binary.
  kill_this_tunnel TERM "$pid" "$cfg"; sleep 1; kill_this_tunnel KILL "$pid" "$cfg"
  ifc=$(cfg_tun_iface "$cfg")
  if [ -n "$ifc" ]; then
    other=""
    for c in $(tm_units); do
      [ "$c" = "$u" ] && continue
      [ "$(cfg_tun_iface "$(tm_cfg "$c")")" = "$ifc" ] && other=$c
    done
    if [ -z "$other" ]; then ip link del "$ifc" 2>/dev/null || true; fi
  fi
  local sp; sp=$(status_path "$cfg")
  # The self-signed pair `hs2 tunnel create` generated for this tunnel
  # ($CFG_DIR/certs/UNIT.crt/.key, named by the config): its private key must
  # not outlive the tunnel (hs2 tunnel delete removes it too; the backup keeps it).
  if [ -n "$u" ] && [ -f "$cfg" ] && grep -q "\"cert_file\": *\"$CFG_DIR/certs/$u.crt\"" "$cfg" 2>/dev/null; then
    rm -f "$CFG_DIR/certs/$u.crt" "$CFG_DIR/certs/$u.key"
    rmdir "$CFG_DIR/certs" 2>/dev/null || true
  fi
  # the live status file, and the warm-start record next to it (same name, .warm)
  rm -f "$UNIT_DIR/$u.service" "$cfg" "$cfg.prev" "$cfg.pre-replace" "$sp" "${sp%.status.json}.warm"
  # the authenticated peer IPs the daemon saved next to the config (b411)
  [ -n "$cfg" ] && rm -f "${cfg%.json}.peer-ips" "${cfg%.json}.direct-front.json"
  # Its systemd drop-ins (systemctl edit / set-property make them): useless
  # without the unit, and they would silently apply to a new tunnel of the
  # same name.
  if [ -n "$u" ] && [ -d "$UNIT_DIR/$u.service.d" ]; then
    if [ -n "$(ls -A "$UNIT_DIR/$u.service.d" 2>/dev/null)" ]; then
      info "Removed its systemd drop-ins ($UNIT_DIR/$u.service.d)."
    fi
    rm -rf "${UNIT_DIR:?}/$u.service.d"
  fi
  # Its TCP-over-UDP and TCP-over-GRE carriers (hs2 lb via / udp-listen): the
  # services, and their files, which hold the tunnel's key.
  if [ -n "$cfg" ]; then
    local tn="${cfg##*/}" tk; tn=${tn%.json}
    for tk in hs2-tou hs2-tougre hs2-tougre6; do
      if [ -n "$tn" ] && [ -e "$UNIT_DIR/$tk@.service" ]; then
        systemctl disable --now "$tk@$tn.service" >/dev/null 2>&1 || true
      fi
    done
    [ -n "$tn" ] && rm -f "$CFG_DIR/tou/$tn.json" "$CFG_DIR/tou/$tn.gre.json" "$CFG_DIR/tou/$tn.gre6.json" "$CFG_DIR/tou/$tn.state.json"
    rmdir "$CFG_DIR/tou" 2>/dev/null || true
  fi
  # Its alert timer (hs2-alert-UNIT.timer): left behind, it went on firing every
  # 60 s against a tunnel that no longer exists.
  if [ -n "$u" ] && { [ -e "$UNIT_DIR/hs2-alert-$u.timer" ] || [ -e "$UNIT_DIR/hs2-alert-$u.service" ]; }; then
    systemctl disable --now "hs2-alert-$u.timer" >/dev/null 2>&1 || true
    rm -f "$UNIT_DIR/hs2-alert-$u.timer" "$UNIT_DIR/hs2-alert-$u.service"
    info "Removed its alert timer (hs2-alert-$u.timer)."
  fi
  systemctl daemon-reload 2>/dev/null || true
  systemctl reset-failed "$u" >/dev/null 2>&1 || true
  kernel_cleanup
}

# kernel_cleanup: remove what stopped tunnels left in the kernel — an icmp
# tunnel's reply rule (nft/iptables) whose daemon is gone, or ping replies a
# dead daemon turned off. Rules of running tunnels are never touched. (An older
# binary has no `cleanup` command; then there is nothing to do.)
kernel_cleanup(){
  local out ln
  out=$("$BIN" cleanup 2>/dev/null) || return 0
  while IFS= read -r ln; do
    case "$ln" in removed:*) info "Cleaned up ${ln#removed: }" ;; esac
  done <<<"$out"
  return 0
}

# uninstall: remove EVERY hs2 tunnel from this server (the tunnel manager
# deletes one at a time), then — only if asked — the hs2 program and the
# hs2-menu command too. By default they stay, so setting up again needs no
# download (from Iran that download may not even work).
uninstall(){
  local a u units
  units=$(tm_units)
  if [ -z "$units" ]; then info "No hs2 tunnel on this server — nothing to remove."; return 0; fi
  echo >&2; warn "This removes ALL hs2 tunnels on this server:"
  for u in $units; do say "     $u — $(unit_desc "$u")"; done
  info "(To remove just one, use the Tunnel manager → the tunnel → Delete.)"
  # A whole-server wipe deserves a deliberate confirmation, not a single 'y' —
  # the same discipline deleting ONE tunnel already requires (typing its name).
  # A backup is saved first either way.
  read -rp "Type REMOVE ALL to wipe every tunnel (a backup is saved first), or Enter to cancel: " a </dev/tty || a=""
  case "$a" in "REMOVE ALL") ;; *) info "Nothing removed."; return 0 ;; esac
  auto_backup
  for u in $units; do info "Removing $u…"; remove_tunnel "$u"; done
  # hs2's server-wide helper timers (24 h history sampler, lb park restore):
  # with every tunnel gone they only fail every few minutes — and keep running
  # $BIN after it is removed below.
  local h
  for h in hs2-stats hs2-lb-park; do
    if [ -e "$UNIT_DIR/$h.timer" ] || [ -e "$UNIT_DIR/$h.service" ]; then
      systemctl disable --now "$h.timer" >/dev/null 2>&1 || true
      rm -f "$UNIT_DIR/$h.timer" "$UNIT_DIR/$h.service"
    fi
  done
  rm -f "$UNIT_DIR/hs2-tou@.service" "$UNIT_DIR/hs2-tougre@.service" "$UNIT_DIR/hs2-tougre6@.service"
  systemctl daemon-reload 2>/dev/null || true
  rm -f /etc/sysctl.d/99-hs2.conf /etc/modules-load.d/hs2.conf
  # What the daemons left in /run/hs2: warm-start records and status files of
  # tunnels that are gone, and the (now empty) ping-guard marker folder.
  rm -f /run/hs2/*.warm /run/hs2/*.status.json /run/hs2/*.status.draining.json /run/hs2/*.lbcarry.json 2>/dev/null || true
  rmdir /run/hs2/icmp-echo-ignore 2>/dev/null || true
  rmdir /run/hs2 2>/dev/null || true
  ok "All hs2 tunnels removed (services stopped, tun interfaces deleted). Backhaul untouched."
  read -rp "Also remove the hs2 program and the hs2-menu command? Keep them (Enter) to set up again without a download [y/N]: " a </dev/tty || a=""
  case "$a" in
    y|Y|yes)
      rm -f "$BIN" "$MENU_BIN" "$MENU_LB_BIN"
      ok "Removed $BIN and $MENU_BIN — hs2 is gone from this server (backups aside)." ;;
    *) info "Kept $BIN and $MENU_BIN (run hs2-menu to set up again)." ;;
  esac
  if ls "$BACKUP_DIR"/hs2-*.tar.gz >/dev/null 2>&1; then
    warn "Backups are kept in $BACKUP_DIR (readable by root only). They contain the tunnel keys —"
    warn "delete that folder if this server is being handed over or the tunnels are gone for good."
  fi
}

# kill_this_tunnel SIGNAL [PID] [CFG]: signal one tunnel's hs2 process — PID
# when it is still an hs2 process, and any `hs2 run -c CFG` — and nothing else.
kill_this_tunnel(){ # signal [pid] [cfg]
  local sig="$1" pid="${2:-}" cfg="${3:-$CFG}" p args a0
  if [ -n "$pid" ] && [ "$pid" != 0 ] && [ -r "/proc/$pid/cmdline" ]; then
    args=$(tr '\0' ' ' < "/proc/$pid/cmdline" 2>/dev/null || true)
    case "$args" in *hs2*) kill -"$sig" "$pid" 2>/dev/null || true ;; esac
  fi
  # b430: not `pgrep -x hs2`: comm is the binary's basename, which may be
  # versioned (hs2-t1.r69r7) and then matched nothing. Match argv instead: an
  # hs2* binary (by basename) running with -c CFG.
  for p in /proc/[0-9]*; do
    p=${p#/proc/}
    args=$(tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null || true)
    a0=${args%% *}
    case "${a0##*/}" in hs2*) ;; *) continue ;; esac
    case "$args" in *" -c $cfg "*) kill -"$sig" "$p" 2>/dev/null || true ;; esac
  done
  return 0
}

# status: every tunnel — service state, its tun interface, and its recent log.
status(){
  local u cfg ifc units
  units=$(tm_units)
  if [ -z "$units" ]; then warn "No hs2 tunnel on this server yet."; return 0; fi
  for u in $units; do
    cfg=$(tm_cfg "$u")
    hr; say " ${C_B}$u${C_0} — $(unit_desc "$u")"; hr
    say " Service:     $(tm_state_label "$(tm_state "$u")")"
    if [ "$(tm_state "$u")" = running ]; then say " Connection:  $(tunnel_conn_label "$cfg")"; fi
    systemctl status "$u" --no-pager 2>/dev/null | head -8 >&2 || true
    ifc=$(jget "$cfg" iface)
    if [ "$(jget "$cfg" carrier)" != mtcp ] && [ -n "$ifc" ]; then
      if ip -br addr show "$ifc" >/dev/null 2>&1; then ok "Tunnel interface $ifc: $(ip -br addr show "$ifc" | awk '{print $3}')"
      else warn "Tunnel interface $ifc is not up."; fi
    fi
    info "Recent log of $u:"
    journalctl -u "$u" -n 12 --no-pager -o cat 2>/dev/null | sed 's/^/     /' >&2 || true
    echo >&2
  done
}

# ---------- tunnel manager ---------------------------------------------------
# Lists every hs2 tunnel on this server with its live state and lets you
# start / stop / restart it, edit its config (validated, applied, rolled back
# if it fails) and follow its log. Tunnels are found from their systemd units,
# so this works for hs2.service today and hs2-<name>.service later.
MENU_BIN=/usr/local/bin/hs2-menu
MENU_LB_BIN=/usr/local/bin/hs2-menu-lb   # wrapper: exec hs2-menu lb

# Colours for the manager screens (stderr, like the rest of the UI).
C_G=$'\033[1;32m'; C_R=$'\033[1;31m'; C_Y=$'\033[1;33m'; C_B=$'\033[1;34m'; C_D=$'\033[2m'; C_0=$'\033[0m'
if [ -n "${HS2_NOCOLOR:-}${NO_COLOR:-}" ]; then C_G=; C_R=; C_Y=; C_B=; C_D=; C_0=; fi
say(){ ui_text "$*"; printf '%s\n' "$UI_T" >&2; }
pause(){ ui_text "Press Enter to continue… "; read -rp "$UI_T" _ </dev/tty || true; }

# jget FILE KEY -> string value; jraw FILE KEY -> bare value (true/false/number)
jget(){ { grep -o "\"$2\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" "$1" 2>/dev/null || true; } | head -1 | sed 's/.*"\([^"]*\)"$/\1/'; }
jraw(){ { grep -o "\"$2\"[[:space:]]*:[[:space:]]*[a-z0-9.]*" "$1" 2>/dev/null || true; } | head -1 | sed 's/.*:[[:space:]]*//'; }

# Role reads, hardened. jget/jraw grab the FIRST "<key>": match anywhere in the
# file, so on a HAND-EDITED config `jget mode` can return the nested
# tuning.mode value (auto/manual/off) instead of the top-level dial/listen, and
# `jraw reverse` misses an upper-case True. The role decides which physical
# server a tunnel is, so a misread is serious. These test the VALUE directly and
# are immune to key order and to tuning.mode (which is never "dial"); it is the
# same value-anchored idiom upgrade()/write_service already use. (A real JSON
# read would need the binary, but `hs2 config get` exposes none of these keys.)
cfg_is_dial(){ grep -Eq '"mode"[[:space:]]*:[[:space:]]*"dial"' "$1" 2>/dev/null; }
cfg_is_reverse(){ grep -Eiq '"reverse"[[:space:]]*:[[:space:]]*true' "$1" 2>/dev/null; }

# The daemon publishes a live status file (see cmd/hs2/status.go). status_path
# derives it from a config path exactly as the binary does: /run/hs2/ + the
# absolute config path with '/'->'-' and ' '->'_', + .status.json.
status_path(){
  local p="$1"
  case "$p" in /*) ;; *) p="$PWD/$p" ;; esac
  p=${p#/}; p=${p//\//-}; p=${p// /_}
  echo "/run/hs2/$p.status.json"
}
# status_fresh FILE -> 0 if the file exists and was updated in the last ~7s.
status_fresh(){
  local f="$1" upd now
  [ -f "$f" ] || return 1
  upd=$(jraw "$f" updated); [ -n "$upd" ] || return 1
  now=$(date +%s)
  [ $((now - upd)) -le 7 ]
}

# tm_units lists every tunnel (hs2.service first, then hs2-*.service by name).
# A MASKED unit is a /dev/null symlink, not a tunnel file — it is listed too, so
# setting one up again (which unmasks it) and the manager can see it.
# The helper units share the hs2- prefix (hs2-alert-<unit>, hs2-stats,
# hs2-lb-park …) and are NOT tunnels. Without skipping them, upgrade treated
# hs2-alert-hs2.service (ExecStart=… alert -c CONFIG) as a tunnel, rewrote it
# as `hs2 run -c CONFIG` and started a second daemon on the live config.
tm_units(){
  local f
  for f in "$UNIT_DIR/hs2.service" "$UNIT_DIR"/hs2-*.service; do
    { [ -f "$f" ] || [ -L "$f" ]; } || continue
    # a oneshot unit is never a tunnel (alert checks, the stats sampler, …)
    if [ -f "$f" ] && ! [ -L "$f" ] && grep -qE '^[[:space:]]*Type[[:space:]]*=[[:space:]]*oneshot' "$f" 2>/dev/null; then
      continue
    fi
    # hs2's helper units (the history sampler, the lb park timer, the alert
    # timers, the core guard) are not tunnels: listed, they showed up in the
    # manager as broken tunnels and upgrade/uninstall/backup walked them. One
    # that really runs a tunnel (a tunnel made before the names were reserved)
    # is still listed.
    case "${f##*/}" in
      hs2-tou@*.service|hs2-tougre@*.service|hs2-tougre6@*.service) continue ;;   # the carriers' templates (over UDP, over GRE)
      hs2-stats.service|hs2-lb-park.service|hs2-coreguard.service|hs2-alert-*.service)
        grep -q ' run -c ' "$f" 2>/dev/null || continue ;;
    esac
    basename "$f" .service
  done
  return 0
}
# tm_cfg UNIT -> the config the tunnel really runs. A systemd drop-in
# (UNIT.service.d/*.conf, read after the unit, in name order) that overrides
# ExecStart wins over the unit file — reading only the unit file, an override
# like 40-tunnel1.conf pointing at another -c made the menu edit, back up and
# upgrade a config the tunnel does not use.
tm_cfg(){
  { sed -n 's/^[[:space:]]*ExecStart=.* -c \([^ ]*\).*/\1/p' "$UNIT_DIR/$1.service" 2>/dev/null || true
    local f; for f in "$UNIT_DIR/$1.service.d"/*.conf; do
      # `if`, not `[ -f ] &&`: with no drop-in the glob stays literal, and a
      # failing last command would fail the pipe (pipefail) and abort callers
      if [ -f "$f" ]; then sed -n 's/^[[:space:]]*ExecStart=.* -c \([^ ]*\).*/\1/p' "$f" 2>/dev/null || true; fi
    done; } | tail -1
}
# tm_dropin_execs UNIT -> each drop-in of UNIT that sets a non-empty ExecStart.
tm_dropin_execs(){
  local f
  for f in "$UNIT_DIR/$1.service.d"/*.conf; do
    [ -f "$f" ] && grep -qE '^[[:space:]]*ExecStart=[[:space:]]*[^[:space:]]' "$f" && printf '%s\n' "$f"
  done
  return 0
}
# dropin_exec_sync UNIT: a drop-in (systemctl edit → override.conf, a classic
# install's 40-tunnel1.conf, a test build under /opt) whose ExecStart= runs
# ANOTHER hs2 binary (/usr/local/bin/hs2-r31, /root/hs2/hs2 …) wins over the
# unit file, so an upgrade replaced $BIN, restarted the tunnel and still ran the
# old build while reporting it "upgraded". Point every such `<path> run …` line
# at $BIN (same arguments, ExecStart= reset and Environment= kept; the original
# stays beside it as NAME.conf.pre-upgrade, which systemd ignores), written
# atomically, with one daemon-reload. A drop-in that wraps hs2 in something else
# (taskset … hs2 run) is reported when it does not run $BIN, never edited.
dropin_exec_sync(){ # unit
  local u="$1" f b tmp n=0
  while IFS= read -r f; do
    [ -n "$f" ] || continue
    b=$(sed -n 's/^[[:space:]]*ExecStart=[-@:+!]*\([^[:space:]]\{1,\}\).*/\1/p' "$f" | tail -1)
    [ -n "$b" ] && [ "$b" != "$BIN" ] || continue
    if ! grep -qE '^[[:space:]]*ExecStart=[-@:+!]*[^[:space:]]+[[:space:]]+run([[:space:]]|$)' "$f"; then
      grep -qE "^[[:space:]]*ExecStart=.*[[:space:]]$BIN[[:space:]]+run([[:space:]]|\$)" "$f" ||
        warn "$u: $f sets ExecStart=$b … (not an 'hs2 run' line) — left as is; check it runs $BIN."
      continue
    fi
    tmp=$(umask 022; mktemp "$f.XXXXXX") || continue
    sed -E "s#^([[:space:]]*ExecStart=[-@:+!]*)[^[:space:]]+([[:space:]]+run([[:space:]]|\$))#\1$BIN\2#" "$f" > "$tmp" || { rm -f "$tmp"; continue; }
    if cmp -s "$f" "$tmp"; then rm -f "$tmp"; continue; fi
    cp -p "$f" "$f.pre-upgrade" 2>/dev/null || true
    chmod --reference="$f" "$tmp" 2>/dev/null || true
    if mv -f "$tmp" "$f"; then
      n=$((n + 1))
      warn "$u: its drop-in $f ran another binary ($b) — it now runs $BIN (old file: $f.pre-upgrade)."
    else
      rm -f "$tmp"
    fi
  done < <(tm_dropin_execs "$u")
  [ "$n" = 0 ] || systemctl daemon-reload
  return 0
}
# running_exe_ok UNIT: the unit's running process is $BIN (not an old copy a
# drop-in or a hand edit still points at). /proc/PID/exe is the resolved path,
# so $BIN is compared resolved too. No running process → ok (restart_unit
# already reported that).
running_exe_ok(){ # unit
  local pid exe
  pid=$(tm_prop "$1" MainPID)
  [ "${pid:-0}" != 0 ] || return 0
  exe=$(readlink "/proc/$pid/exe" 2>/dev/null) || return 0
  [ "$exe" = "$BIN" ] && return 0
  [ "$exe" = "$(readlink -f "$BIN" 2>/dev/null)" ] && return 0
  err "$1 runs $exe, not the upgraded $BIN — an override outside hs2's control (see: systemctl cat $1)."
  return 1
}
tm_prop(){ systemctl show -p "$2" --value "$1" 2>/dev/null || true; }

# tm_state UNIT -> running | starting | failing | failed | stopped
tm_state(){
  local a; a=$(tm_prop "$1" ActiveState)
  case "$a" in
    active) echo running ;;
    activating)
      if [ "$(tm_prop "$1" NRestarts)" -gt 0 ] 2>/dev/null; then echo failing; else echo starting; fi ;;
    failed) echo failed ;;
    *) echo stopped ;;
  esac
}
tm_state_label(){
  case "$1" in
    running)  printf '%s● running%s' "$C_G" "$C_0" ;;
    starting) printf '%s◐ starting%s' "$C_Y" "$C_0" ;;
    failing)  printf '%s✗ crashing (restarting every 3s — see the log)%s' "$C_R" "$C_0" ;;
    failed)   printf '%s✗ failed%s' "$C_R" "$C_0" ;;
    *)        printf '%s○ stopped%s' "$C_Y" "$C_0" ;;
  esac
}
tm_uptime(){
  local t s d
  t=$(tm_prop "$1" ActiveEnterTimestamp); [ -n "$t" ] || return 0
  s=$(date -d "$t" +%s 2>/dev/null) || return 0
  d=$(( $(date +%s) - s ))
  if   [ $d -ge 86400 ]; then printf 'up %dd %dh' $((d/86400)) $((d%86400/3600))
  elif [ $d -ge 3600 ];  then printf 'up %dh %dm' $((d/3600)) $((d%3600/60))
  elif [ $d -ge 60 ];    then printf 'up %dm' $((d/60))
  else printf 'up %ds' $d; fi
}
tm_autostart(){ [ "$(systemctl is-enabled "$1" 2>/dev/null || true)" = enabled ]; }

# Does this side open the tunnel connections? mode=dial is the Iran side,
# reverse flips who connects (same rule as the engine).
tm_dials(){
  if cfg_is_dial "$1"; then ! cfg_is_reverse "$1"; else cfg_is_reverse "$1"; fi
}
# Live TLS links of a TCP tunnel. Prefer the daemon's own live count (it knows
# exactly how many links are up, and its dynamic target); fall back to counting
# established sockets when no fresh status file is there (older binary).
tm_links(){
  local cfg="$1" car addr host port sf
  car=$(jget "$cfg" carrier)
  sf=$(status_path "$cfg")
  if status_fresh "$sf"; then
    jraw "$sf" links; return 0
  fi
  case "$car" in mtcp|l3mtcp|l3|tls) ;; *) return 0 ;; esac
  addr=$(jget "$cfg" addr); host=${addr%:*}; port=${addr##*:}
  if tm_dials "$cfg"; then
    ss -Htn state established "( dport = :$port and dst $host )" 2>/dev/null | wc -l
  else
    ss -Htn state established "( sport = :$port )" 2>/dev/null | wc -l
  fi
}

# tm_pattern CFG -> a live one-line description of the adaptive parallel-link
# pattern from the status file, e.g. "7 links (5 serving) (shrinking, 2–32) ·
# 251 connections, 18 active · 6.1 Mbit/s · 1 link at its limit". Empty when
# there is no fresh status (older binary or not up).
tm_pattern(){
  local sf; sf=$(status_path "$1")
  status_fresh "$sf" || return 0
  local links target min max users mbit phase sat serving flowing pressed out counted
  links=$(jraw "$sf" links); target=$(jraw "$sf" target); counted=$(jraw "$sf" counted)
  min=$(jraw "$sf" min); max=$(jraw "$sf" max)
  users=$(jraw "$sf" users); mbit=$(jraw "$sf" mbit)
  phase=$(jget "$sf" phase); sat=$(jraw "$sf" sat)
  serving=$(jraw "$sf" serving); flowing=$(jraw "$sf" flowing); pressed=$(jraw "$sf" pressed)
  # A newer daemon (it writes "serving") omits zero counts: absent = 0.
  [ -n "$serving" ] && flowing=${flowing:-0}
  if [ -n "$serving" ]; then
    # Newer daemon: the target counts serving links; retiring ones close
    # by themselves once their connections end.
    out="${links} links"
    [ "$serving" != "$links" ] && out="$out (${serving} serving)"
    [ -n "$target" ] && [ "$target" != "$serving" ] && [ "$target" != 0 ] && out="$out → ${target}"
  elif [ -n "$target" ] && [ "$target" != "$links" ] && [ "$target" != 0 ]; then
    out="${links}→${target} links"
  else
    out="${links} links"
  fi
  if [ -n "$max" ] && [ "$max" != 0 ]; then
    out="$out (${phase:-steady}, ${min}–${max})"
  elif [ -n "$phase" ]; then
    out="$out (${phase})"
  fi
  if ! cfg_is_dial "$1" && [ "$counted" != true ]; then
    out="$out · users counted on the Iran server"
  elif [ -n "$users" ] && [ "$users" != 0 ]; then
    if [ -n "$flowing" ] || [ "$counted" = true ]; then out="$out · ${users} connections, ${flowing:-0} active"
    else out="$out · ${users} users"; fi
  fi
  [ -n "$mbit" ] && [ "$mbit" != 0 ] && out="$out · ${mbit} Mbit/s"
  if [ -n "$pressed" ] && [ "$pressed" != 0 ]; then
    if [ "$pressed" = 1 ]; then out="$out · 1 link at its limit"; else out="$out · ${pressed} links at their limit"; fi
  elif [ -z "$serving" ] && [ "$sat" = true ]; then
    out="$out · saturated"
  fi
  echo "$out"
}
# Peers connected to a listening tunnel (who is actually on the other end).
tm_peers(){
  local port; port=$(jget "$1" addr)
  case "$port" in *:*) port=${port##*:} ;; *) return 0 ;; esac   # raw encap: no port, no TCP peers
  ss -Htn state established "( sport = :$port )" 2>/dev/null | awk '{print $4}' | sed 's/:[0-9]*$//' | sort -u | tr '\n' ' '
}
tm_transport(){
  case "$(jget "$1" carrier)" in
    mtcp) echo "tcp (mtcp)" ;; tls) echo "tun over TLS (one link)" ;; l3mtcp|l3) echo "tun over TLS (mtcp pool)" ;;
    dgtun) local e; e=$(jget "$1" encap); echo "tun (datagram pool over ${e:-udp})" ;;
    udp) echo "udp" ;; auto) echo "auto (udp, tcp fallback)" ;; reality) echo "reality" ;; *) echo "tcp (noise)" ;;
  esac
}
tm_role(){ if cfg_is_dial "$1"; then echo "Iran side"; else echo "Kharej side"; fi; }
tm_dir(){ if cfg_is_reverse "$1"; then echo reverse; else echo direct; fi; }

# tm_healthy UNIT: running and not crash-restarting (same PID over ~5 s).
tm_healthy(){
  local p1 p2
  sleep 1.5; p1=$(tm_prop "$1" MainPID)
  sleep 4;   p2=$(tm_prop "$1" MainPID)
  [ "$(systemctl is-active "$1" 2>/dev/null || true)" = active ] && [ "${p1:-0}" != 0 ] && [ "$p1" = "$p2" ]
}
tm_log_since(){ # UNIT SINCE
  journalctl -u "$1" --since "$2" --no-pager -o cat 2>/dev/null | tail -n 12 | sed 's/^/     /' >&2 || true
}

# tm_peer_ok UNIT CFG: 0 if the peer is reachable, 1 if not — cached ~15 s per
# unit so the manager list does not re-run a (2-4 s when down) probe on every
# redraw. The probe (tunnel_up … list) is loss- and latency-tolerant; the cache
# is cleared on an explicit Refresh and after any tunnel action.
declare -A TM_PEER_CACHE=()
tm_peer_ok(){ # unit cfg
  local u="$1" cfg="$2" now ts res
  now=$(date +%s)
  if [ -n "${TM_PEER_CACHE[$u]:-}" ]; then
    ts=${TM_PEER_CACHE[$u]%%:*}; res=${TM_PEER_CACHE[$u]##*:}
    [ $((now - ts)) -lt 15 ] && return "$res"
  fi
  if tunnel_up "$cfg" list; then res=0; else res=1; fi
  TM_PEER_CACHE[$u]="$now:$res"
  return "$res"
}

# tm_legacy_reality CFG: a visible warning for the OLD experimental
# "carrier": "reality" (sec41: replayable by an active prober, unlimited relay
# to cover_addr). Warning only — it keeps running; hs2 doctor says the same.
tm_legacy_reality(){ # cfg
  grep -Eq '"carrier"[[:space:]]*:[[:space:]]*"reality"' "$1" 2>/dev/null || return 0
  say "      ${C_R}⚠ $(nm_t 'old experimental carrier "reality": replayable by an active prober, unlimited relay to cover_addr — move to l3mtcp/mtcp/tls + Reality front (hs2 reality front)' 'کریر قدیمی و آزمایشی «reality»: با پروب فعال تکرارپذیر و رله بی‌حد به cover_addr — به l3mtcp/mtcp/tls با جلوی Reality منتقل کنید (hs2 reality front)')${C_0}"
}
# tm_live_text CFG -> "103 links · 6.3k conns · ↓ 280 ↑ 43 Mbit/s · 6/9 paths ok"
# from a fresh status file; empty without one. Only what the daemon reports.
tm_short(){ awk -v x="$1" 'BEGIN{ if (x >= 1000000) printf "%.1fM", x/1000000; else if (x >= 1000) printf "%.1fk", x/1000; else printf "%d", x }'; }
tm_live_text(){ # cfg
  local sf l="" us="" dn="" up="" okp="" np="" o=""
  sf=$(status_path "$1"); status_fresh "$sf" || return 0
  if command -v python3 >/dev/null 2>&1; then
    IFS='|' read -r l us dn up okp np < <(lb_py home "$1" "$sf" 2>/dev/null) || true
  else l=$(jraw "$sf" links); us=$(jraw "$sf" users); fi
  [ -n "$l" ] && o="$l links"
  case "$us" in ''|*[!0-9]*) ;; *) o="$o · $(tm_short "$us") conns" ;; esac
  if [ -n "$dn$up" ]; then o="$o · ↓ $(printf '%.0f' "${dn:-0}") ↑ $(printf '%.0f' "${up:-0}") Mbit/s"
  else dn=$(jraw "$sf" mbit); [ -n "$dn" ] && o="$o · $dn Mbit/s"; fi
  if [ -n "$np" ] && [ "$np" != 0 ]; then
    if [ "$okp" = "$np" ]; then o="$o · $okp/$np paths ok"; else o="$o · ${C_Y}$okp/$np paths ok${C_0}"; fi
  fi
  printf '%s' "$o"
}
tm_list(){
  local units=() u cfg st i=0 extra live
  mapfile -t units < <(tm_units)
  ui_head "Tunnel manager" "$(hostname)"
  if [ ${#units[@]} -eq 0 ]; then
    warn "No hs2 tunnel on this server yet."
    info "Create one from the main menu: 1) Kharej or 2) Iran."
    TM_UNITS=(); return 0
  fi
  for u in "${units[@]}"; do
    i=$((i+1)); cfg=$(tm_cfg "$u"); st=$(tm_state "$u")
    extra=""; live=""
    [ "$st" = running ] && extra=" · $(tm_uptime "$u")"
    [ "$st" = running ] && [ -f "$cfg" ] && live=$(tm_live_text "$cfg")
    if [ -z "$live" ] && [ "$st" = running ]; then live=$(tm_links "$cfg"); [ -n "$live" ] && live="$live links"; fi
    # Real peer reachability, not just "the process is alive": a running service
    # whose peer is gone (the other side deleted, down, or the path closed) would
    # otherwise show green here while carrying nothing. tunnel_up actually proves
    # the far end answers, so flag it plainly on the first screen the operator sees.
    if [ "$st" = running ] && [ -f "$cfg" ] && ! tm_peer_ok "$u" "$cfg"; then
      extra="$extra · ${C_R}✗ no peer${C_0}"
    fi
    tm_autostart "$u" || extra="$extra · ${C_Y}autostart OFF${C_0}"
    say "  $i) ${C_B}$u${C_0}  $(tm_state_label "$st")$extra"
    [ -n "$live" ] && say "      $live"
    if [ -f "$cfg" ]; then
      say "      ${C_D}$(tm_role "$cfg") · $(tm_dir "$cfg") · $(tm_transport "$cfg")${C_0}"
      say "      ${C_D}$(tm_endpoint "$cfg")${C_0}"
      # sec41/rel50: the old "carrier":"reality" stays usable (removing it needs
      # the operator's OK) but is never silent: no replay window, unbounded relay.
      tm_legacy_reality "$cfg"
    else
      say "      ${C_R}config file missing: ${cfg:-?}${C_0}"
    fi
  done
  TM_UNITS=("${units[@]}")
}
# tm_health_lines SF: loss / FEC / policer / drops / CPU from a fresh status
# file (datagram tunnels report loss of what THIS side sends, as its peer sees it).
# CPU is hs2's own (% of one core) next to the whole server's: busy across all
# cores and the share of time tasks waited for a core (PSI) — a server another
# program saturates delays every carrier while hs2's own number looks modest.
tm_health_lines(){ # status file
  local sf="$1" car loss mloss par ceil rec lost pol pconf pcap sr rd td cpu cores tr sp rp tw dn dq da hcpu hcores psi hsat hod line
  status_fresh "$sf" || return 0
  car=$(jget "$sf" carrier); pol=$(jraw "$sf" policed); pconf=$(jraw "$sf" police_confirmed)
  loss=$(jraw "$sf" loss_pct); mloss=$(jraw "$sf" max_loss_pct); par=$(jraw "$sf" parity_pct)
  ceil=$(jraw "$sf" fec_at_ceiling); rec=$(jraw "$sf" fec_recovered); lost=$(jraw "$sf" fec_lost)
  pcap=$(jraw "$sf" police_cap_mbit); sr=$(jraw "$sf" send_refused); rd=$(jraw "$sf" rx_dropped); td=$(jraw "$sf" tun_drops)
  cpu=$(jraw "$sf" cpu_pct); cores=$(jraw "$sf" cpu_cores)
  hcpu=$(jraw "$sf" host_cpu_pct); hcores=$(jraw "$sf" host_cores); psi=$(jraw "$sf" psi_cpu10)
  hsat=$(jraw "$sf" host_saturated); hod=$(jraw "$sf" host_out_discards)
  tr=$(jraw "$sf" tun_read); sp=$(jraw "$sf" sent_pkts); rp=$(jraw "$sf" recv_pkts); tw=$(jraw "$sf" tun_written)
  dn=$(jraw "$sf" drop_no_carrier); dq=$(jraw "$sf" drop_queue_full); da=$(jraw "$sf" drop_aged)
  case "$car" in dgtun*)
    say " Loss:        ${loss:-0}% of what this side sends (worst carrier ${mloss:-0}%)"
    say " FEC:         parity ${par:-0}% of data$([ -n "$ceil" ] && echo " · ${C_Y}at its ceiling on $ceil carrier(s)${C_0}") · received ${rec:-0} rebuilt, ${lost:-0} lost"
    if [ "$pol" = true ] && [ "$pconf" = true ]; then say " Policer:     ${C_Y}confirmed on the path${C_0} — whole pool held at ${pcap} Mbit/s (re-probes slowly)"
    elif [ "$pol" = true ]; then say " Policer:     suspected — testing with the whole pool capped at ${pcap} Mbit/s"; fi
    say " Packets:     tun→carriers ${tr:-0} read, ${sp:-0} sent · carriers→tun ${rp:-0} received, ${tw:-0} written"
    [ -n "$sr$rd$td" ] && say " Drops:       no carrier ${dn:-0} · carrier queue full ${dq:-0} · waited >50 ms ${da:-0} · refused by the kernel ${sr:-0} · receive queue ${rd:-0}"
    ;;
  esac
  if [ -n "$cores" ]; then
    line=" CPU:         hs2 ${cpu:-0}% of one core ($cores core(s))"
    [ -n "$hcpu" ] && line="$line · server ${hcpu}% busy across ${hcores:-?} core(s)"
    [ -n "$psi" ] && line="$line · tasks waited for a core ${psi}% of the last 10 s"
    [ "$hsat" = true ] && line="$line · ${C_Y}SATURATED: carriers send late however good the path is${C_0}"
    say "$line"
  fi
  [ -n "$hod" ] && say " Net:         $hod outgoing IP packet(s) discarded on this server since hs2 started ${C_D}(Ip OutDiscards, every program; on an icmp listener it includes the kernel's own replies the tunnel suppresses)${C_0}"
  return 0
}

tm_endpoint(){
  local addr; addr=$(jget "$1" addr)
  if tm_dials "$1"; then echo "connects to $addr"; else echo "listens on $addr"; fi
}

tm_details(){ if [ -t 2 ]; then tm_details_raw "$@" 2>&1 | ui_fold >&2; else tm_details_raw "$@"; fi; return 0; }
tm_details_raw(){
  local u="$1" cfg="$2" st links bind
  st=$(tm_state "$u"); links=$(tm_links "$cfg")
  echo >&2; hr
  say " Tunnel:      ${C_B}$u${C_0}   ${C_D}config: $cfg${C_0}"
  say " Status:      $(tm_state_label "$st")$([ "$st" = running ] && echo " · $(tm_uptime "$u")")$([ "$st" = running ] && [ -n "$links" ] && echo " · $links links")"
  if [ "$st" = running ] && [ -f "$cfg" ]; then say " Connection:  $(tunnel_conn_label "$cfg")"; fi
  if [ -f "$cfg" ]; then
    say " Side:        $(tm_role "$cfg") · $(tm_dir "$cfg") · $(tm_transport "$cfg")"
    if tm_dials "$cfg"; then
      bind=$(jget "$cfg" bind_local_ip)
      say " Connection:  connects to $(jget "$cfg" addr) from ${bind:-the default IP}"
    else
      say " Connection:  listens on $(jget "$cfg" addr)$([ "$st" = running ] && [ -n "$(tm_peers "$cfg")" ] && echo " · connected: $(tm_peers "$cfg")")"
    fi
    if [ "$(jget "$cfg" carrier)" != mtcp ] && [ -n "$(jget "$cfg" iface)" ]; then
      say " Tun:         $(jget "$cfg" iface)  $(jget "$cfg" local_cidr | sed 's#/.*##') ↔ $(jget "$cfg" peer_ip)"
    fi
    [ -n "$(jget "$cfg" forward_ports)" ] && say " User ports:  $(jget "$cfg" forward_ports)  (users connect here · p) Ports shows where each goes)"
    if [ -n "$(jget "$cfg" port_map)" ]; then
      say " Panel:       $(jget "$cfg" expose)$([ -n "$(jget "$cfg" expose)" ] && echo "  (default)" || echo "none (no default: a port without its own target is refused)")"
      say " Own targets: $(jget "$cfg" port_map)  (port=target · a bare port = 127.0.0.1:port)"
    elif [ -n "$(jget "$cfg" expose)" ]; then
      say " Panel:       $(jget "$cfg" expose)"
    fi
  fi
  if [ "$st" = running ]; then
    local pat sf
    pat=$(tm_pattern "$cfg")
    [ -n "$pat" ] && say " Pattern:     $pat"
    sf=$(status_path "$cfg")
    tm_health_lines "$sf"
  fi
  [ -f "$cfg" ] && tm_cert_line "$cfg"
  if tm_autostart "$u"; then say " Autostart:   ${C_G}ON${C_0} — comes back by itself after a reboot"
  else say " Autostart:   ${C_Y}OFF${C_0} — will NOT start after a reboot"; fi
  hr
}

# tm_monitor shows the adaptive link pattern live, refreshing every 2s until the
# user presses a key. This is where the connection pattern is watched changing.
tm_monitor(){
  local u="$1" cfg="$2" st pat sf
  sf=$(status_path "$cfg")
  info "Live pattern of $u — press Enter to go back."
  # Read one key with a 2s timeout as the refresh clock; Enter (or any key) exits.
  while :; do
    st=$(tm_state "$u")
    printf '\033[2J\033[H' >&2
    say " ${C_B}$u${C_0}  $(tm_state_label "$st")$([ "$st" = running ] && echo " · $(tm_uptime "$u")")"
    say " $(tm_role "$cfg") · $(tm_dir "$cfg") · $(tm_transport "$cfg") · $(tm_endpoint "$cfg")"
    hr
    if [ "$st" != running ]; then
      say " (not running)"
    elif status_fresh "$sf"; then
      local links target min max users mbit peak counted phase sat serving retiring held heldact flowing pressed capm reason xstats refill
      links=$(jraw "$sf" links); target=$(jraw "$sf" target)
      min=$(jraw "$sf" min); max=$(jraw "$sf" max)
      users=$(jraw "$sf" users); mbit=$(jraw "$sf" mbit)
      peak=$(jraw "$sf" peak_mbit); counted=$(jraw "$sf" counted)
      phase=$(jget "$sf" phase); sat=$(jraw "$sf" sat)
      serving=$(jraw "$sf" serving); retiring=$(jraw "$sf" retiring)
      held=$(jraw "$sf" held_by); heldact=$(jraw "$sf" held_active)
      flowing=$(jraw "$sf" flowing); pressed=$(jraw "$sf" pressed); capm=$(jraw "$sf" cap_mbit)
      reason=$(jget "$sf" reason); xstats=$(jget "$sf" exit_stats)
      refill=$(jget "$sf" refill)
      [ -n "$serving" ] && flowing=${flowing:-0}  # newer daemon: absent count = 0
      local bar="" i=0
      # A little gauge inside the min–max envelope: serving links (█),
      # retiring links still up (▓), links wanted but not up yet (▒).
      if [ -n "$max" ] && [ "$max" != 0 ]; then
        local sv=${serving:-$links} rt=${retiring:-0}
        while [ "$i" -lt "$max" ]; do
          if [ "$i" -lt "$sv" ]; then bar="$bar${C_G}█${C_0}"
          elif [ "$i" -lt $((sv+rt)) ]; then bar="$bar${C_D}▓${C_0}"
          elif [ "$i" -lt "${target:-0}" ]; then bar="$bar${C_Y}▒${C_0}"
          else bar="$bar${C_D}·${C_0}"; fi
          i=$((i+1))
        done
        if [ -n "$serving" ]; then
          say " Links:   ${C_B}${links}${C_0} up = ${serving} serving$([ "${retiring:-0}" != 0 ] && echo " + ${retiring} retiring")$([ -n "$target" ] && [ "$target" != "$serving" ] && echo " · target ${target}") · range ${min}–${max}"
        else
          say " Links:   ${C_B}${links}${C_0} up$([ -n "$target" ] && [ "$target" != "$links" ] && echo " → ${target} target") · range ${min}–${max}"
        fi
        say "          [$bar]"
        if [ -n "$pressed" ] && [ "$pressed" != 0 ]; then
          say " Mode:    ${phase:-steady} · ${pressed} link(s) at their limit$([ -n "$capm" ] && echo " (~${capm} Mbit/s each)")"
        else
          say " Mode:    ${phase:-steady}$([ -z "$serving" ] && [ "$sat" = true ] && echo " · saturated (a bigger pattern may help)")"
        fi
        [ -n "$reason" ] && say " Why:     ${reason}"
        [ -n "$refill" ] && say " Refill:  ${refill}"
        [ "${retiring:-0}" != 0 ] && say " Retiring: ${retiring} link(s) take no new connections and close when theirs end$([ -n "$held" ] && echo " (held by ${held} open$([ -n "$heldact" ] && echo ", ${heldact} active"))")"
        [ -n "$xstats" ] && [ "$xstats" != ok ] && say " Exit:    link stats: ${xstats}"
      else
        say " Links:   ${C_B}${links}${C_0} up (${phase:-running})"
      fi
      if ! cfg_is_dial "$cfg" && [ "$counted" != true ]; then
        # An older hs2 on this Kharej server does not count its users: say
        # where they are counted instead of showing 0.
        say " Users:   counted on the Iran server (this hs2 does not count them here — upgrade it to see this server's own)"
      elif [ "$counted" = true ]; then
        say " Users:   ${users:-0} open connections, ${flowing:-0} active"
        say " Speed:   ${mbit:-0} Mbit/s$([ -n "$peak" ] && [ "$peak" != 0 ] && echo " · peak ${peak} Mbit/s in the last minute") (tunnel goodput)"
      else
        if [ -n "$users" ]; then
          if [ -n "$flowing" ]; then say " Users:   ${users} open connections, ${flowing} active"
          else say " Users:   ${users} active connections"; fi
        fi
        [ -n "$mbit" ] && [ "$mbit" != 0 ] && say " Speed:   ${mbit} Mbit/s (tunnel goodput)"
      fi
      local peers; peers=$(tm_peers "$cfg")
      [ -n "$peers" ] && say " Peer:    $peers"
      tm_health_lines "$sf"
    else
      say " Waiting for live status… (needs the new binary; older tunnels show links only)"
      local links; links=$(tm_links "$cfg")
      [ -n "$links" ] && say " Links:   ${links} (from open sockets)"
    fi
    hr
    say " ${C_D}refreshing every 2s · press Enter to go back${C_0}"
    # The -t 2 read is the refresh clock. With no controlling terminal the
    # </dev/tty redirect fails INSTANTLY (no 2 s wait), busy-looping and pegging a
    # core — so pace with sleep instead. Test by actually OPENING /dev/tty, not
    # with [ -r ]: the device node is mode-readable even when it cannot be opened.
    if { : </dev/tty; } 2>/dev/null; then
      read -rp "" -t 2 _ </dev/tty && break || true
    else
      sleep 2
    fi
  done
  echo >&2
}

tm_start(){
  local u="$1" since
  if [ "$(tm_state "$u")" = running ]; then ok "$u is already running."; return 0; fi
  since=$(date '+%Y-%m-%d %H:%M:%S')
  info "Starting $u…"
  if restart_unit "$u"; then ok "$u is running."; else err "$u did not stay up. Log:"; fi
  tm_log_since "$u" "$since"
}
tm_stop(){
  local u="$1" a
  if [ "$(tm_state "$u")" = stopped ]; then ok "$u is already stopped."; return 0; fi
  read -rp "Stop $u now? Users are disconnected until it is started again. [y/N]: " a </dev/tty
  case "$a" in y|Y|yes) ;; *) info "Not stopped."; return 0 ;; esac
  systemctl stop "$u" 2>/dev/null || true
  ok "$u stopped."
  tm_autostart "$u" && info "Autostart is ON, so it starts again after a reboot. To keep it off, turn autostart OFF."
  return 0
}
tm_restart(){
  local u="$1" since
  since=$(date '+%Y-%m-%d %H:%M:%S')
  info "Restarting $u…"
  if restart_unit "$u"; then ok "$u restarted and running."; else err "$u did not stay up. Log:"; fi
  tm_log_since "$u" "$since"
}
tm_toggle_autostart(){
  local u="$1"
  if tm_autostart "$u"; then
    systemctl disable "$u" >/dev/null 2>&1 || true
    warn "Autostart OFF: $u will NOT start after a reboot (it keeps running now)."
  else
    systemctl enable "$u" >/dev/null 2>&1 || true
    ok "Autostart ON: $u starts by itself after a reboot."
  fi
}
tm_follow(){
  info "Live log of $1 — press Ctrl+C to go back to the menu."
  # A no-op INT handler (not "ignore") lets Ctrl+C stop journalctl but not us.
  trap ':' INT
  journalctl -u "$1" -f -n 30 -o cat --no-pager </dev/null || true
  trap - INT
  echo >&2
}

# Desktop editors: on a server over SSH they cannot open (no display) and would
# return at once, which tm_edit would read as "no changes".
TM_GUI_EDITORS=" code codium code-insiders subl sublime_text gedit gnome-text-editor kate kwrite mousepad pluma xed gvim mvim atom geany leafpad featherpad zed xdg-open open notepadqq "

# tm_user_editor [verbose]: the operator's own editor — SUDO_EDITOR, VISUAL,
# EDITOR, in the order sudoedit uses — as a command line, when it is a terminal
# editor present on this server; nothing otherwise. A desktop or missing editor
# is skipped (so VISUAL=code + EDITOR=vim gives vim); with "verbose" each skip is
# explained on stderr. A simple command line only ("vim -u NONE"): it is split
# on spaces, never glob-expanded or eval'd. Installs nothing (safe for labels).
tm_user_editor(){
  local v w0
  local -a words
  for v in "${SUDO_EDITOR:-}" "${VISUAL:-}" "${EDITOR:-}"; do
    [ -n "$v" ] || continue
    read -ra words <<< "$v"
    [ "${#words[@]}" -gt 0 ] || continue
    w0=${words[0]##*/}
    case "$TM_GUI_EDITORS" in
      *" $w0 "*) [ "${1:-}" != verbose ] || info "Your editor setting '$v' is a desktop editor — not usable over SSH; skipping it."
                 continue ;;
    esac
    if ! command -v "${words[0]}" >/dev/null 2>&1; then
      [ "${1:-}" != verbose ] || info "Your editor setting '$v' is not installed here — skipping it."
      continue
    fi
    printf '%s' "$v"; return 0
  done
  return 0
}

# tm_editor: the editor command line for tm_edit — the operator's own (see
# tm_user_editor), else nano (installed on first use), else vi.
tm_editor(){
  local own
  own=$(tm_user_editor verbose)
  if [ -n "$own" ]; then printf '%s' "$own"; return 0; fi
  if command -v nano >/dev/null 2>&1; then echo nano; return 0; fi
  info "Installing nano…"
  DEBIAN_FRONTEND=noninteractive apt-get install -y -q nano </dev/null >/dev/null 2>&1 || true
  if command -v nano >/dev/null 2>&1; then echo nano; elif command -v vi >/dev/null 2>&1; then echo vi; fi
}

# tm_editor_label: the editor's name for the menu (no side effects).
tm_editor_label(){
  local own; local -a w
  own=$(tm_user_editor); read -ra w <<< "$own"      # split exactly as tm_edit does
  if [ "${#w[@]}" -gt 0 ]; then printf '%s' "${w[0]##*/}"; else printf 'nano'; fi
}

# tm_edit_cleanup: remove the private edit directory — the key-bearing copy AND
# whatever the editor left beside it (vim's .swp, emacs's ~ backup / #autosave#),
# which a plain `rm "$tmp"` would leave behind holding the tunnel key. Only ever
# removes a path of the exact shape mktemp gave us.
tm_edit_cleanup(){
  case "${HS2_EDIT_TMP:-}" in "$CFG_DIR"/.hs2-edit.?*) rm -rf -- "$HS2_EDIT_TMP" ;; esac
  HS2_EDIT_TMP=""
}
# tm_validate FILE: full check with `hs2 check` (old binaries: JSON syntax only).
tm_validate(){
  local out rc=0 line
  out=$("$BIN" check -c "$1" 2>&1) || rc=$?
  if printf '%s' "$out" | grep -q "unknown command"; then
    warn "This hs2 binary is too old for the full check (upgrade: option 5). Checking JSON syntax only."
    if command -v python3 >/dev/null 2>&1; then
      out=$(python3 -c 'import json,sys; json.load(open(sys.argv[1]))' "$1" 2>&1) && { ok "JSON syntax OK."; return 0; }
      err "Not valid JSON: $(printf '%s' "$out" | tail -1)"; return 1
    fi
    warn "python3 not found — could not check the file."; return 0
  fi
  while IFS= read -r line; do
    case "$line" in
      ERROR:*) say "  ${C_R}✗ ${line#ERROR: }${C_0}" ;;
      WARN:*)  say "  ${C_Y}! ${line#WARN:  }${C_0}" ;;
      "config OK") say "  ${C_G}✓ config OK${C_0}" ;;
      *) [ -n "$line" ] && say "  $line" ;;
    esac
  done <<<"$out"
  return $rc
}
# tm_bilateral_changed OLDCFG NEWCFG — prints the names of any config fields
# that MUST be identical on the OTHER server (they travel in the hs2:// link or
# decide authentication) and that the edit changed. tm_validate only checks the
# LOCAL file, so a one-sided change to one of these passes validation and
# restarts cleanly here yet silently breaks the tunnel — this surfaces it.
tm_bilateral_changed(){ # oldcfg newcfg
  local spec key getter old new ob nb
  # Fields that must be BYTE-IDENTICAL on both ends (they travel in the link or
  # decide authentication). local_cidr and addr are deliberately NOT here: each
  # side's tun host differs by design (iran base+1, kharej base+2), and addr is
  # a per-side bind/endpoint — telling the operator to copy them to the peer
  # would create a duplicate tun IP or a wrong endpoint.
  for spec in shared_key:jget carrier:jget encap:jget sni:jget mtu:jraw proto:jraw reverse:jraw; do
    key=${spec%:*}; getter=${spec#*:}
    old=$("$getter" "$1" "$key"); new=$("$getter" "$2" "$key")
    [ "$old" = "$new" ] || echo "$key"
  done
  # The /30 BASE is bilateral (it is what travels in the link); the per-side host
  # inside it is not, so compare the base rather than the local_cidr string. Both
  # configs already passed `hs2 check`, so local_cidr is a valid CIDR here.
  old=$(jget "$1" local_cidr); new=$(jget "$2" local_cidr)
  if [ -n "$old" ] && [ -n "$new" ]; then
    ob=$(block_of "${old%/*}"); nb=$(block_of "${new%/*}")
    [ "$ob" = "$nb" ] || echo "tunnel subnet"
  fi
}

# tm_bilateral_warn CHANGED — warn about bilateral fields the edit changed and
# give the operator the safe remediation. CHANGED is the newline list from
# tm_bilateral_changed; empty => nothing to say.
tm_bilateral_warn(){ # changed-list
  [ -n "$1" ] || return 0
  local k
  echo >&2; hr
  warn "You changed setting(s) that MUST be the SAME on the OTHER server:"
  # Iterate line-by-line: a field name can contain a space ("tunnel subnet"), so
  # an unquoted `for k in $1` word-split it into two bogus bullets.
  while IFS= read -r k || [ -n "$k" ]; do
    [ -n "$k" ] && say "     • $k"
  done <<< "$1"
  warn "Until the other side matches, this tunnel will not come up or will not authenticate —"
  warn "the check above only validates THIS server's file, not the pair."
  info "Fix the other server: edit its config to the same value(s), or re-run 'bash install.sh'"
  info "on the LINK-MAKING side to generate a fresh link and paste it there."
  hr
}

# tm_safe_apply UNIT CFG NEWFILE — the editor's save through `hs2 apply`: the
# old config is stored in /var/lib/hs2/history, the new one runs in trial mode
# (restart detached from this SSH session) and rolls back by itself unless
# confirmed within 5 minutes or if the tunnel does not come up healthy.
tm_safe_apply(){ # unit cfg newfile
  local u="$1" cfg="$2" new="$3" a
  cp -p "$cfg" "$cfg.prev"
  if ! "$BIN" apply -u "$u" -c "$cfg" --new "$new" --confirm-within 5m --reason menu-edit; then
    tm_edit_cleanup; err "The change was not kept — $u runs the previous config (see: $BIN config history -u $u)."; return 0
  fi
  tm_edit_cleanup
  read -rp "Keep the new config? (n = roll back now; no answer in 5 min = automatic roll back) [Y/n]: " a </dev/tty || a=n
  case "${a:-y}" in
    n|N|no) "$BIN" rollback -u "$u" -c "$cfg" || true ;;
    *) "$BIN" apply --confirm -u "$u" || warn "Not confirmed — $u rolls back to the previous config by itself." ;;
  esac
  return 0
}

tm_edit(){
  local u="$1" cfg="$2" ed edname d tmp c a since changed erc
  local -a edcmd
  [ -f "$cfg" ] || { err "Config file not found: $cfg"; return 0; }
  ed=$(tm_editor); [ -n "$ed" ] || { err "No text editor available (apt install nano)."; return 0; }
  read -ra edcmd <<< "$ed"; edname=${edcmd[0]##*/}
  # The copy being edited holds the tunnel key, so it lives in a PRIVATE
  # directory (700) beside the config — never in world-namespace /tmp — and the
  # editor's own side files (swap, backup, autosave) land in that same directory
  # and go with it. Every return path below calls tm_edit_cleanup; an abnormal
  # exit (Ctrl+C, SIGTERM, a set -e abort) is covered by on_exit via
  # HS2_EDIT_TMP, and a hard kill by the startup sweep. Deliberately NOT a
  # `trap … RETURN`: a RETURN trap set in a function stays installed after it
  # returns and fires again when the CALLER returns (it killed the menu on Back).
  d=$(mktemp -d "$CFG_DIR/.hs2-edit.$$.XXXXXX"); HS2_EDIT_TMP="$d"; chmod 700 "$d"
  tmp="$d/$(basename "$cfg")"        # the real file name: editors show it and highlight JSON
  cp "$cfg" "$tmp"; chmod 600 "$tmp"
  echo >&2
  info "The config opens in $edname."
  case "$edname" in
    nano)          info "Save: Ctrl+O then Enter  ·  Close: Ctrl+X" ;;
    vi|vim|nvim)   info "Save and close: Esc, then :wq  ·  Close without changes: Esc, then :q!" ;;
  esac
  info "After you close it, the change is checked and $u restarts automatically."
  info "If the new config fails, you can put the old one back with one key."
  read -rp "Press Enter to open the editor… " _ </dev/tty || true
  while :; do
    erc=0; "${edcmd[@]}" "$tmp" </dev/tty >/dev/tty 2>&1 || erc=$?
    if cmp -s "$tmp" "$cfg"; then
      tm_edit_cleanup; info "No changes — $u was not restarted."; return 0
    fi
    if [ "$erc" != 0 ]; then
      # A non-zero exit is how an editor says "abort" (vim's :cq) — or it hit an
      # error. Either way, do not apply a change the operator may not mean.
      warn "The editor exited with an error (status $erc)."
      read -rp "  Apply your changes anyway? [y/N]: " a </dev/tty || a=n
      case "$a" in
        y|Y|yes) ;;
        *) tm_edit_cleanup; info "Changes discarded — nothing was applied."; return 0 ;;
      esac
    fi
    say ""; say " Your changes:"
    diff -u "$cfg" "$tmp" 2>/dev/null | tail -n +3 | grep '^[-+]' | sed -e "s/^-/  ${C_R}- /" -e "s/^+/  ${C_G}+ /" -e "s/\$/${C_0}/" >&2 || true
    say ""; info "Checking the new config…"
    if tm_validate "$tmp"; then break; fi
    say ""; say "  The new config has errors, so it was NOT applied. $u is untouched."
    say "    1) Open the editor again to fix it"
    say "    2) Throw away my changes"
    read -rp "  Choose [1]: " c </dev/tty || c=2
    case "${c:-1}" in 2) tm_edit_cleanup; info "Changes thrown away. Nothing was changed."; return 0 ;; esac
  done
  # A binary with safe apply (history, trial mode, automatic rollback) takes
  # over from here; an older one keeps the classic path below.
  if "$BIN" apply --supported >/dev/null 2>&1; then tm_safe_apply "$u" "$cfg" "$tmp"; return 0; fi
  cp -p "$cfg" "$cfg.prev"
  # Capture which bilateral (must-match-the-peer) fields the edit changed, while
  # $cfg is still the OLD file and $tmp holds the NEW one (before the swap).
  changed=$(tm_bilateral_changed "$cfg" "$tmp")
  if ! cfg_put "$tmp" "$cfg"; then
    tm_edit_cleanup; err "Could not save $cfg (disk full?) — it is unchanged and $u was not restarted."; return 0
  fi
  tm_edit_cleanup
  ok "Saved. The previous version is kept as $cfg.prev"
  since=$(date '+%Y-%m-%d %H:%M:%S')
  info "Restarting $u to apply the change…"
  systemctl restart "$u" 2>/dev/null || true
  if tm_healthy "$u"; then
    ok "Applied — $u is running with the new config."
    tm_log_since "$u" "$since"
    tm_bilateral_warn "$changed"
    return 0
  fi
  err "$u did not come up with the new config. Log:"
  tm_log_since "$u" "$since"
  read -rp "Put the previous config back and restart? [Y/n]: " a </dev/tty || a=y
  case "${a:-y}" in
    n|N|no) warn "Left the new config in place. Fix it with Edit, or restore $cfg.prev."
            tm_bilateral_warn "$changed" ;;
    *)
      cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."
      since=$(date '+%Y-%m-%d %H:%M:%S')
      systemctl restart "$u" 2>/dev/null || true
      if tm_healthy "$u"; then ok "Previous config restored — $u is running again."
      else err "$u is still not running with the previous config. Log:"; tm_log_since "$u" "$since"; fi ;;
  esac
}

# tm_apply_restart restarts a tunnel after a config change and rolls back to
# $cfg.prev if it does not come up — the same safety net as the editor.
tm_apply_restart(){ # unit cfg
  local u="$1" cfg="$2" since
  since=$(date '+%Y-%m-%d %H:%M:%S')
  info "Restarting $u to apply the change…"
  if restart_unit "$u"; then ok "Applied — $u is running with the change."; tm_log_since "$u" "$since"; return 0; fi
  err "$u did not come up with the change. Rolling back."
  if [ -f "$cfg.prev" ]; then cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."; fi
  if restart_unit "$u"; then ok "Rolled back — $u is running again."; else err "$u is still down. Check the log."; tm_log_since "$u" "$since"; fi
  # Always 0: the outcome is reported above, and callers use this as the last
  # command of an && list — a non-zero status there would end the whole menu
  # under set -e.
  return 0
}

# tm_cfgset writes one config key via the binary (JSON-aware, validated). It
# refuses cleanly on an old binary that has no `config` command.
tm_cfgset(){ # cfg key value
  local out; out=$("$BIN" config -c "$1" set "$2" "$3" 2>&1) || { err "$out"; return 1; }
  return 0
}

# tm_tune is the tuning screen: it shows exactly what hs2 will apply on this
# server (so nothing is a mystery) and lets the operator choose auto / manual /
# off and the congestion control and qdisc. Changes are written to the config
# and applied with the rollback safety net.
tm_tune(){
  local u="$1" cfg="$2" c v out
  # Capture first, THEN grep: piping `"$BIN" tune` straight into `grep -q` lets
  # pipefail return the binary's own non-zero (an old binary exits non-zero on
  # the unknown subcommand) even though grep matched, so the old-binary guard was
  # skipped and the menu fell through to a tune loop that cannot work.
  out=$("$BIN" tune -c "$cfg" 2>&1) || true
  if printf '%s' "$out" | grep -q "unknown command"; then
    warn "This hs2 binary is too old for tuning control. Upgrade first (menu → 5)."; pause; return 0
  fi
  while :; do
    echo >&2; hr; say " ${C_B}Kernel tuning${C_0} — $u"; hr
    "$BIN" tune -c "$cfg" 2>/dev/null | sed 's/^/  /' >&2 || true
    hr
    say "  hs2 sizes kernel tuning from this server's RAM and CPU cores and"
    say "  re-applies it every time the service starts."
    say "  1) Auto (recommended)  — sized automatically from RAM & CPU"
    say "  2) Manual              — auto values plus your own buffer sizes"
    say "  3) Off                 — do not touch system sysctls (you tune it yourself)"
    say "  4) Congestion control  — bbr (default) / cubic / …"
    say "  5) Queue discipline    — fq_codel (default) / fq / cake"
    say "  6) Link pool (advanced) — min / max links and users-per-link step"
    say "  0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      1) cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
         tm_cfgset "$cfg" tuning.mode auto && tm_apply_restart "$u" "$cfg" ;;
      2) tm_tune_manual "$u" "$cfg" ;;
      3) cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
         tm_cfgset "$cfg" tuning.mode off && tm_apply_restart "$u" "$cfg" ;;
      4) read -rp "Congestion control [bbr]: " v </dev/tty; v=${v:-bbr}
         cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
         tm_cfgset "$cfg" tuning.congestion "$v" && tm_apply_restart "$u" "$cfg" ;;
      5) read -rp "Queue discipline [fq_codel]: " v </dev/tty; v=${v:-fq_codel}
         cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
         tm_cfgset "$cfg" tuning.qdisc "$v" && tm_apply_restart "$u" "$cfg" ;;
      6) tm_tune_links "$u" "$cfg" ;;
      0|b|B|"") return 0 ;;
      *) warn "Invalid choice." ;;
    esac
  done
}

# tm_live_ceiling CFG prints the tunnel's effective link-pool ceiling exactly as
# the running daemon renders it (`hs2 status` shows the same line): the number,
# the side that sets it, and both servers' own ceilings where they matter. The
# daemon learns the other server's ceiling over the link itself, so this works
# on either server, direct or reverse. Silent when the tunnel is not running.
tm_live_ceiling(){ # cfg
  local sp txt
  sp=$(status_path "$1")
  status_fresh "$sp" || return 0
  txt=$(jget "$sp" ceiling_text 2>/dev/null || true)
  [ -n "$txt" ] && say "  ${C_Y}Now:${C_0} $txt"
  return 0
}

# tm_tune_links: adjust the adaptive parallel-link pool — the min/max link count
# and the users-per-link growth step. The pool still sizes itself live between
# min and max; this only moves the envelope (previously only editable by hand in
# the JSON — U7). These are config keys the binary itself validates; an empty
# answer keeps the current value, and all three are applied as a unit with a
# rollback to .prev if any fails, like manual tuning.
tm_tune_links(){ # unit cfg
  local u="$1" cfg="$2" cur_min cur_max cur_per mn mx pl v
  cur_min=$(jraw "$cfg" min_links); cur_max=$(jraw "$cfg" max_links); cur_per=$(jraw "$cfg" per_link)
  echo >&2
  say "  Adaptive link pool — hs2 grows and shrinks links live between min and max."
  # Which side's values actually count (as the engine sizes the pool — the
  # stream link pool and the datagram tun pool alike): the Iran side (edge)
  # always decides the count. Direct: Iran dials, Kharej only accepts — Kharej's
  # values do nothing. Reverse: Kharej dials and clamps Iran's target to ITS OWN
  # min/max, so the effective ceiling is the lower of the two maxes.
  case "$(jget "$cfg" carrier)" in
    mtcp|l3mtcp|l3|dgtun) ;;
    tls) say "  ${C_Y}This tunnel's 'tls' mode always uses exactly ONE link — these values have no effect on it.${C_0}"
         pause; return 0 ;;
    *)   say "  ${C_Y}This tunnel's transport is a single session, not a link pool — these values have no effect on it.${C_0}"
         pause; return 0 ;;
  esac
  if cfg_is_dial "$cfg"; then
    if cfg_is_reverse "$cfg"; then
      say "  This Iran server decides how many links to use. In reverse mode the Kharej server"
      say "  opens them and caps the count at ITS OWN min/max — to go above that, raise max on"
      say "  the Kharej server too (upgrade hs2 there and set its max to 'auto')."
    else
      say "  This Iran server decides the link count (direct mode) — these are the values that count."
    fi
  elif cfg_is_reverse "$cfg"; then
    say "  The Iran server decides how many links to use; this Kharej server opens them and only"
    say "  enforces its min/max as limits (the users-per-link value has no effect on this side)."
  else
    say "  ${C_Y}In direct mode the Iran server alone decides the link count — these values have NO${C_0}"
    say "  ${C_Y}effect on this Kharej server. Change them on the Iran server instead.${C_0}"
    tm_live_ceiling "$cfg"
    pause; return 0
  fi
  # max_links 0 = AUTO: the ceiling follows this server's RAM/cores (one link
  # per 32 MB of RAM, up to 500), re-derived at every start — a resized server gets the
  # matching ceiling on its next start by itself. A number is a fixed ceiling
  # that never moves on its own. No max_links at all = the historical fixed 32
  # (Enter keeps exactly that). The binary is the single source of truth for
  # the RAM/core -> ceiling mapping.
  local rec recwhy auto_now curmx keepmx
  # With -c the number includes what the carrier adds (dgtun's cap on its
  # auto ceiling); an older binary rejects -c, so fall back to the bare form.
  rec=$(recommend_links -c "$cfg" | awk 'NR==1{print $1}')
  [ -n "$rec" ] || rec=$(recommend_links | awk 'NR==1{print $1}')
  recwhy=$(recommend_links --why -c "$cfg")
  [ -n "$recwhy" ] || recwhy=$(recommend_links --why)
  case "$rec" in ''|*[!0-9]*) rec="" ;; esac
  auto_now="auto — the installed hs2 predates it and runs it as 32 until upgraded"
  [ -n "$rec" ] && auto_now="auto, now $rec"
  case "${cur_max:-}" in
    '') curmx="32 (default — not set)"; keepmx=32 ;;
    0)  curmx="$auto_now"; keepmx=0 ;;
    *)  curmx="$cur_max"; keepmx="$cur_max" ;;
  esac
  local icmp=0
  [ "$(jget "$cfg" carrier)" = dgtun ] && [ "$(jget "$cfg" encap | tr 'A-Z' 'a-z' | tr -d ' ')" = icmp ] && icmp=1
  if [ "$icmp" = 1 ]; then
    [ -n "$recwhy" ] && say "  Auto ceiling for this tunnel: max $recwhy."
  else
    [ -n "$recwhy" ] && say "  This server's hardware: max $recwhy."
  fi
  # The note follows the ceiling that applies: a fixed number as written,
  # auto as this server's hardware gives it.
  local effmx="$rec"
  case "$keepmx" in 0|'') ;; *) effmx="$keepmx" ;; esac
  if [ -n "$effmx" ] && [ "$effmx" -gt 64 ]; then
    local unit="parallel TLS connections"
    [ "$(jget "$cfg" carrier)" = dgtun ] && unit="parallel carriers (flows of the dgtun encapsulation)"
    say "  ${C_D}Note: at peak this means up to $effmx $unit between the two servers —"
    say "  more unusual to an outside observer than a handful. Opened only under load, closed in"
    say "  quiet hours; a lower max trades peak capacity for a smaller pattern (your call).${C_0}"
  fi
  if [ -n "$rec" ] && [ "$keepmx" != 0 ] && [ "$keepmx" != "$rec" ]; then
    if [ "$icmp" = 1 ]; then
      say "  ${C_Y}The ceiling is fixed at $keepmx; auto gives $rec over icmp (more carriers add no bandwidth there). Enter 'auto' for $rec.${C_0}"
    else
      say "  ${C_Y}The ceiling is fixed at $keepmx; this server's hardware gives $rec. Enter 'auto' to follow the hardware from now on (or $rec to fix it there).${C_0}"
    fi
  fi
  tm_live_ceiling "$cfg"
  say "  Current: min=${cur_min:-2} · max=$curmx · ~${cur_per:-8} active users per link (per_link: the autopilot adds a link for every this many connections moving data)"
  say "  (Max links: a number fixes the ceiling; 'auto' follows this server's hardware at every start.)"
  read -rp "  Min links [${cur_min:-2}]: " mn </dev/tty;         mn=${mn:-${cur_min:-2}}
  read -rp "  Max links [$curmx]: " mx </dev/tty;                mx=${mx:-$keepmx}
  read -rp "  Active users per link [${cur_per:-8}]: " pl </dev/tty;    pl=${pl:-${cur_per:-8}}
  case "$mx" in auto|AUTO|Auto|a|A) mx=0 ;; esac
  for v in "$mn" "$pl"; do
    valid_uint "$v" 1 1024 || { warn "Each value must be a whole number 1-1024."; return 0; }
  done
  if [ "$mx" != 0 ]; then
    valid_uint "$mx" 1 1024 || { warn "Max links must be a whole number 1-1024, or 'auto'."; return 0; }
    [ "$mn" -le "$mx" ] || { warn "Min links ($mn) cannot be more than max links ($mx)."; return 0; }
  fi
  cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
  # The binary re-validates min<=max after EACH set (an auto max of 0 never
  # constrains min), so the order matters: when the new max is auto, or the new
  # floor is above the current fixed ceiling, set max FIRST (else `set
  # min_links` is rejected against the old smaller max); otherwise set min first
  # (so lowering max below the old min is not rejected either). The guards
  # above make one of the two orders valid end-to-end.
  local ok=1 curlim="${cur_max:-0}"
  [ "$curlim" = 0 ] && curlim=1024
  if [ "$mx" = 0 ] || [ "$mn" -gt "$curlim" ]; then
    tm_cfgset "$cfg" max_links "$mx" && tm_cfgset "$cfg" min_links "$mn" && tm_cfgset "$cfg" per_link "$pl" || ok=0
  else
    tm_cfgset "$cfg" min_links "$mn" && tm_cfgset "$cfg" max_links "$mx" && tm_cfgset "$cfg" per_link "$pl" || ok=0
  fi
  if [ "$ok" != 1 ]; then
    warn "Could not apply all values — restoring the previous config."
    [ -f "$cfg.prev" ] && { cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."; }
    return 0
  fi
  tm_apply_restart "$u" "$cfg"
}

# tm_has_ports CFG: the tunnel's transport forwards user ports to a panel (tcp,
# and tun over TLS or datagrams); udp/auto/noise/reality are IP tunnels only.
tm_has_ports(){ case "$(jget "$1" carrier)" in mtcp|l3mtcp|l3|tls|dgtun) return 0 ;; esac; return 1; }

# tm_ports_set CFG ARGS…: one `hs2 ports` change (validated by the binary,
# written atomically). On a refusal it says why and returns 1.
tm_ports_set(){ # cfg args...
  local cfg="$1" out; shift
  out=$("$BIN" ports -c "$cfg" "$@" 2>&1) || { err "${out#ERROR: }"; return 1; }
  ok "${out% — restart the tunnel to apply it}"
  return 0
}

# tm_ports is the Ports screen: the user ports and where each one goes, as the
# running tunnel knows it (both servers' halves — the binary renders it, the
# same lines `hs2 status` prints), and this server's half to edit. The Iran
# server OPENS the user ports (and switches UDP on them); the kharej server
# DECIDES where each one goes: a port with its own target (port_map) goes
# there, every other one to the default panel (expose). Every change is
# validated by the binary, then applied with the usual restart + rollback, and
# followed by what — if anything — has to change on the OTHER server.
# tm_ports_backup CFG: keep the config as .prev before a Ports change (what
# the rollback restores). If it cannot be written, the change is not made — an
# older .prev must never be restored over a newer config.
tm_ports_backup(){ # cfg
  # (a .prev that is not a plain file would take the copy INSIDE it)
  if { [ ! -e "$1.prev" ] || [ -f "$1.prev" ]; } && cp -p "$1" "$1.prev" 2>/dev/null; then return 0; fi
  err "Cannot save a backup of $1 (as $1.prev) — nothing changed."
  return 1
}

# tm_ports_undo CFG DONE: one entry of a multi-port change was refused: put the
# config back as it was, and say so (DONE are the entries already applied).
tm_ports_undo(){ # cfg done
  if [ -n "$2" ]; then
    if [ -f "$1.prev" ] && cfg_put "$1.prev" "$1"; then
      warn "Nothing was changed: $2 was undone too (restored the previous config) — fix the refused entry and try again."
    else
      err "Could not restore $1 from $1.prev: $2 stays saved (not applied until the tunnel restarts)."
    fi
  else
    warn "Nothing was changed."
  fi
}

tm_ports(){ # unit cfg
  local u="$1" cfg="$2" c v p e ps tport added changed udp list
  if ! tm_has_ports "$cfg"; then
    say "  ${C_Y}This tunnel's transport ($(tm_transport "$cfg")) is an IP tunnel: it has no user ports.${C_0}"
    pause; return 0
  fi
  if ! bin_has_ports; then
    warn "This hs2 binary predates per-port routing. Upgrade it first (u) in this tunnel's menu) — on BOTH servers to give ports their own targets."
    pause; return 0
  fi
  while :; do
    echo >&2; hr; say " ${C_B}Ports${C_0} — $u  ($(tm_role "$cfg") · $(tm_dir "$cfg"))"; hr
    "$BIN" ports -c "$cfg" 2>&1 | sed 's/^/  /' >&2 || true
    hr
    if cfg_is_dial "$cfg"; then
      udp=$(jraw "$cfg" udp)
      say "  This Iran server OPENS the user ports; the Kharej server decides where each one goes."
      say "  1) Add user port(s)"
      say "  2) Remove user port(s)"
      if [ "$udp" = true ]; then say "  3) UDP on the user ports: ON → turn it off"; else say "  3) UDP on the user ports: OFF → turn it on"; fi
      say "  0) Back"
      read -rp "Choose: " c </dev/tty || return 0
      case "$c" in
        1) read -rp "  Port(s) to open, comma-separated (e.g. 2053,2083): " ps </dev/tty || ps=""
           ps=${ps// /}; IFS=, read -ra list <<< "$ps"; [ ${#list[@]} -gt 0 ] || continue
           tport=""; cfg_is_reverse "$cfg" && tport=$(jget "$cfg" addr) && tport=${tport##*:}
           for p in ${list[@]+"${list[@]}"}; do
             [ -n "$p" ] || continue
             valid_uint "$p" 1 65535 || { warn "'$p' is not a port (1-65535)."; continue 2; }
             [ "$p" != "$tport" ] || { warn "$p is this tunnel's own port (the Kharej server dials it) — pick another."; continue 2; }
             port_free "$p" || { warn "TCP port $p is already in use on this server (Backhaul, a panel, another tunnel?) — pick another."; continue 2; }
             if [ "$udp" = true ]; then udp_port_free "$p" || { warn "UDP port $p is already in use on this server — pick another."; continue 2; }; fi
           done
           tm_ports_backup "$cfg" || continue
           added=""
           for p in ${list[@]+"${list[@]}"}; do
             [ -n "$p" ] || continue
             if tm_ports_set "$cfg" add "$p"; then added="${added:+$added,}$p"
             else tm_ports_undo "$cfg" "$added"; added=""; break; fi
           done
           [ -n "$added" ] || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Kharej server:${C_0} nothing to do if $added should reach its default panel."
           say "  To give a port its OWN inbound there: Kharej → hs2-menu → 3) Tunnel manager → $u"
           say "  → p) Ports → 1) and enter the port (Enter = the same port on 127.0.0.1)."
           pause ;;
        2) read -rp "  Port(s) to close, comma-separated: " ps </dev/tty || ps=""
           ps=${ps// /}; IFS=, read -ra list <<< "$ps"; [ ${#list[@]} -gt 0 ] || continue
           tm_ports_backup "$cfg" || continue
           changed=""
           for p in ${list[@]+"${list[@]}"}; do
             [ -n "$p" ] || continue
             if tm_ports_set "$cfg" remove "$p"; then changed="${changed:+$changed,}$p"
             else tm_ports_undo "$cfg" "$changed"; changed=""; break; fi
           done
           [ -n "$changed" ] || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Kharej server:${C_0} nothing has to change. If it has its own target for $changed,"
           say "  that target is simply unused now (remove it there if you like: Ports → 2)."
           pause ;;
        3) if [ "$udp" != true ]; then
             for p in $(jget "$cfg" forward_ports | tr ',' ' '); do
               udp_port_free "$p" || { warn "UDP port $p is already in use on this server — free it first."; continue 2; }
             done
             v=on
           else v=off; fi
           tm_ports_backup "$cfg" || continue
           tm_ports_set "$cfg" udp "$v" || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Kharej server:${C_0} nothing to change — it delivers each port's UDP to the same"
           say "  target as its TCP; the panel inbound there must accept UDP on that port."
           if [ "$(jget "$cfg" carrier)" = dgtun ]; then
             say "  (tun/datagram: a Kharej server on an hs2 build older than this one forwards UDP only"
             say "  with \"udp\": true in its config — upgrade it, or set that there.)"
           fi
           pause ;;
        0|b|B|"") return 0 ;;
        *) warn "Invalid choice." ;;
      esac
    else
      v=$(jget "$cfg" expose)
      say "  This Kharej server decides where each Iran user port goes: a port with its own target"
      say "  goes there, every other port to the default panel."
      say "  1) Give user port(s) their own target (default: the same port on 127.0.0.1)"
      say "  2) Remove a port's own target (it goes to the default panel again)"
      say "  3) Default panel: ${v:-none} → change"
      say "  0) Back"
      read -rp "Choose: " c </dev/tty || return 0
      case "$c" in
        1) read -rp "  Port(s), comma-separated (2053 = 127.0.0.1:2053 · 2053=host:port for another target): " ps </dev/tty || ps=""
           ps=${ps// /}; IFS=, read -ra list <<< "$ps"; [ ${#list[@]} -gt 0 ] || continue
           if [ ${#list[@]} -eq 1 ] && [ "${ps//[,=]/}" = "$ps" ] && valid_uint "$ps" 1 65535; then
             read -rp "  Target for $ps [127.0.0.1:$ps]: " e </dev/tty || e=""
             e=${e// /}; [ -z "$e" ] || list=("$ps=$e")
           fi
           tm_ports_backup "$cfg" || continue
           changed=""
           for e in ${list[@]+"${list[@]}"}; do
             [ -n "$e" ] || continue
             if tm_ports_set "$cfg" add "$e"; then changed="${changed:+$changed,}${e%%=*}"
             else tm_ports_undo "$cfg" "$changed"; changed=""; break; fi
           done
           [ -n "$changed" ] || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Iran server:${C_0} $changed must be OPEN there for users to reach it (the table above"
           say "  shows the ports it opens once a link is up). If not: Iran → hs2-menu → 3) Tunnel manager"
           say "  → $u → p) Ports → 1) Add."
           pause ;;
        2) read -rp "  Port(s) to remove the own target of, comma-separated: " ps </dev/tty || ps=""
           ps=${ps// /}; IFS=, read -ra list <<< "$ps"; [ ${#list[@]} -gt 0 ] || continue
           tm_ports_backup "$cfg" || continue
           changed=""
           for p in ${list[@]+"${list[@]}"}; do
             [ -n "$p" ] || continue
             if tm_ports_set "$cfg" remove "$p"; then changed="${changed:+$changed,}$p"
             else tm_ports_undo "$cfg" "$changed"; changed=""; break; fi
           done
           [ -n "$changed" ] || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Iran server:${C_0} nothing to change — $changed now reach the default panel here"
           say "  (or are refused, if there is no default panel)."
           pause ;;
        3) read -rp "  Default panel host:port, or 'none' [${v:-none}]: " e </dev/tty || e=""
           e=${e// /}; e=${e:-${v:-none}}
           [ "$e" != "${v:-none}" ] || { info "Unchanged."; continue; }
           [ "$e" = none ] || valid_hostport "$e" || { warn "Enter host:port (e.g. 127.0.0.1:8443) or 'none'."; continue; }
           tm_ports_backup "$cfg" || continue
           tm_ports_set "$cfg" default "$e" || continue
           tm_apply_restart "$u" "$cfg"
           say ""
           say "  ${C_B}On the Iran server:${C_0} nothing to change."
           pause ;;
        0|b|B|"") return 0 ;;
        *) warn "Invalid choice." ;;
      esac
    fi
  done
}

# tm_tune_manual offers RAM/CPU-tier presets (examples the operator asked for),
# switches the config to manual mode and applies them.
tm_tune_manual(){ # unit cfg
  local u="$1" cfg="$2" c m r w b s
  echo >&2
  say "  Manual presets (a good starting point for the server's size):"
  say "   1) Low    — ~1 GB RAM / 1 core     · buffers 8 MB,  backlog 2048, somaxconn 1024"
  say "   2) Medium — 2–4 GB RAM             · buffers 16 MB, backlog 8192, somaxconn 4096"
  say "   3) High   — ≥4 GB RAM (or ≥2 GB, ≥4 cores) · buffers 32 MB, backlog 16384, somaxconn 8192"
  say "   4) Custom — enter the send/receive buffer size in MB"
  say "   0) Back"
  read -rp "Choose: " c </dev/tty || return 0
  case "$c" in
    1) r=8388608;  w=8388608;  b=2048;  s=1024 ;;
    2) r=16777216; w=16777216; b=8192;  s=4096 ;;
    3) r=33554432; w=33554432; b=16384; s=8192 ;;
    4) read -rp "Buffer size in MB (e.g. 24): " m </dev/tty
       case "$m" in ''|*[!0-9]*) warn "Not a number."; return 0 ;; esac
       r=$((10#$m*1024*1024)); w=$r; b=8192; s=4096 ;;
    0|b|B|"") return 0 ;;
    *) warn "Invalid choice."; return 0 ;;
  esac
  cp -p "$cfg" "$cfg.prev" 2>/dev/null || true
  # Apply all five as one unit: if any set fails partway, roll the config back to
  # .prev instead of leaving it half-tuned (a mix of old and new values).
  if ! { tm_cfgset "$cfg" tuning.mode manual \
      && tm_cfgset "$cfg" tuning.rmem_max "$r" \
      && tm_cfgset "$cfg" tuning.wmem_max "$w" \
      && tm_cfgset "$cfg" tuning.netdev_backlog "$b" \
      && tm_cfgset "$cfg" tuning.somaxconn "$s"; }; then
    warn "Could not apply all tuning values — restoring the previous config."
    [ -f "$cfg.prev" ] && { cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."; }
    return 0
  fi
  tm_apply_restart "$u" "$cfg"
}

# tm_delete UNIT: remove one tunnel from this server after the operator types
# its name (a destructive step deserves more than a y). Everything is backed up
# first; the other tunnels keep running untouched. 0 = deleted.
tm_delete(){ # unit
  local u="$1" a v
  echo >&2; hr
  warn "Delete ${u}: its service, config and tun interface are removed from this server."
  say "     $u — $(unit_desc "$u")"
  info "The other tunnels keep running untouched. A backup is saved first (restore: bash install.sh restore)."
  info "The other server keeps its side of this tunnel — delete it there too if the tunnel is gone for good."
  hr
  read -rp "Type the service name to delete it ($u), or Enter to cancel: " a </dev/tty || a=""
  v=$(norm_unit "$a" 2>/dev/null || true)
  if [ -z "$a" ] || [ "$v" != "$u" ]; then info "Not deleted."; return 1; fi
  auto_backup
  info "Deleting $u…"
  remove_tunnel "$u"
  if unit_exists "$u"; then err "$u could not be removed completely — check $UNIT_DIR/$u.service"; return 1; fi
  ok "$u deleted."
  return 0
}

# tm_doctor runs `hs2 doctor` for one tunnel: a read-only health check (config,
# endpoint reachability, certificate, TUN device, kernel tuning, clock). Like
# tm_tune it captures first, THEN greps for the old-binary marker — piping
# straight into grep -q would let pipefail surface the binary's own non-zero
# (doctor exits 1 when it finds a problem) and mis-fire the guard. `|| true`
# keeps the capture safe under set -e even on that exit-1.
tm_doctor(){ # unit cfg
  local u="$1" cfg="$2" out
  if [ -z "$cfg" ]; then warn "Cannot find $u's config path (its service file may be hand-edited)."; pause; return 0; fi
  info "Checking this tunnel and the server (about 10 s, read-only)…"
  # --deep adds the server checks (NIC/softirq, CPU pressure, path quality
  # without the tunnel, Reality dest, x-ui churn, hs2 health); an older
  # binary rejects the flag, so fall back to the plain doctor.
  doctor_lang >/dev/null
  out=$("$BIN" doctor -c "$cfg" --deep --lang "$HS2_DOCTOR_LANG" 2>&1) || true
  if printf '%s' "$out" | grep -q "flag provided but not defined"; then
    out=$("$BIN" doctor -c "$cfg" 2>&1) || true
  fi
  if printf '%s' "$out" | grep -q "unknown command"; then
    warn "This hs2 binary is too old for 'doctor'. Upgrade first (menu → 5, or 'u' here)."; pause; return 0
  fi
  echo >&2; hr; say " ${C_B}Diagnose${C_0} — $u"; hr
  printf '%s\n' "$out" | sed 's/^/  /' >&2
  hr
  pause
}

# doctor_lang: sets and prints the deep doctor's language (HS2_DOCTOR_LANG) —
# HS2_LANG=fa (or en) when set, else asked once per run. Call it outside $(…)
# so the answer is kept.
doctor_lang(){
  if [ -z "${HS2_DOCTOR_LANG:-}" ]; then
    case "${HS2_LANG:-}" in
      fa|en) HS2_DOCTOR_LANG="$HS2_LANG" ;;
      *) local a; read -rp "  Report language — 1) English  2) Persian [1]: " a </dev/tty || a=1
         case "$a" in 2|fa|FA) HS2_DOCTOR_LANG=fa ;; *) HS2_DOCTOR_LANG=en ;; esac ;;
    esac
  fi
  printf '%s' "$HS2_DOCTOR_LANG"
}

# server_doctor: `hs2 doctor --deep` for the whole server (every running
# tunnel, NIC/softirq, CPU pressure, paths, Reality dest, x-ui). Read-only.
server_doctor(){
  local out
  if [ ! -x "$BIN" ]; then warn "hs2 is not installed yet."; return 0; fi
  info "Inspecting this server (about 10 s, read-only — nothing is changed)…"
  doctor_lang >/dev/null
  out=$("$BIN" doctor --deep --lang "$HS2_DOCTOR_LANG" 2>&1) || true
  if printf '%s' "$out" | grep -q "unknown command\|flag provided but not defined"; then
    warn "This hs2 binary is too old for the server doctor. Upgrade first (menu → 5)."; return 0
  fi
  echo >&2; hr; say " ${C_B}Server doctor${C_0}"; hr
  printf '%s\n' "$out" | sed 's/^/  /' >&2
  hr
}

# tm_cert_side CFG: true on the side that holds and serves the certificate
# (the side that ACCEPTS the TLS connection: direct exit, reverse edge).
tm_cert_side(){ [ -n "$(jget "$1" cert_file)" ] && ! tm_dials "$1"; }

# tm_cert_line CFG: the " Certificate:" line of tm_details — expiry AND how it
# renews, so a certificate that is going to expire silently is visible every
# time the tunnel is opened (see the note above cert_lineage for why it is
# silent). Prints nothing on a side without a certificate.
tm_cert_line(){
  local cfg="$1" cf secs days until m rb
  tm_cert_side "$cfg" || return 0
  cf=$(jget "$cfg" cert_file); [ -f "$cf" ] || return 0
  secs=$(cert_secs_left "$cf"); [ -n "$secs" ] || return 0
  days=$(( secs / 86400 )); until=$(cert_until "$cf"); m=$(cert_renew_method "$cf")
  if [ "$secs" -le 0 ]; then
    say " Certificate: ${C_R}EXPIRED on $until${C_0} — the tunnel still works, but visitors see an expired certificate · c) to renew"
    return 0
  fi
  case "$m" in
    manual)
      if [ "$days" -le 30 ]; then say " Certificate: ${C_Y}$days day(s) left — DNS-01 does NOT renew by itself: renew it now with c)${C_0}"
      else say " Certificate: valid until $until ($days days) · DNS-01: renew it by hand before then (c)"; fi ;;
    unmanaged)
      if [ "$days" -le 30 ]; then say " Certificate: ${C_Y}$days day(s) left — your own certificate: replace its files before $until${C_0}"
      else say " Certificate: valid until $until ($days days) · your own certificate (you renew it)"; fi ;;
    noconf|off)
      say " Certificate: ${C_Y}valid until $until ($days days) — automatic renewal is NOT set up (c)${C_0}" ;;
    *)
      rb=$(cert_renew_before_days "$cf")
      # certbot renews once fewer than rb days remain, twice a day; two days
      # past that without a renewal means renewal is failing.
      if [ "$days" -lt $(( rb - 2 )) ]; then
        say " Certificate: ${C_Y}$days day(s) left — automatic renewal is overdue (failing?) · check it with c)${C_0}"
      elif [ "$m" = standalone ] && ! cert_port_ok "$cf"; then
        say " Certificate: ${C_Y}valid until $until ($days days) — port $(cert_http01_port "$cf") is in use: the next automatic renewal will likely fail · test it with c)${C_0}"
      else
        say " Certificate: valid until $until ($days days) · renews automatically"
      fi ;;
  esac
}

# tm_cert UNIT CFG: the tunnel's certificate — expiry, how it renews, and the
# action that fits it: test the automatic renewal (a dry run: the certificate is
# not replaced, but certbot's pre/post hooks do run), renew now, or — for
# DNS-01, which certbot cannot renew unattended — renew by
# hand with a fresh TXT record. A renewed certificate reaches the running tunnel
# with no restart (the deploy hook signals hs2, which also re-reads changed
# files within a minute).
tm_cert(){ # unit cfg
  local u="$1" cfg="$2" cf ln m doms c d a rc
  if ! tm_cert_side "$cfg"; then
    info "This side of $u uses no certificate — only the side that accepts the TLS connection does."
    pause; return 0
  fi
  cf=$(jget "$cfg" cert_file)
  [ -f "$cf" ] || { err "Certificate file not found: $cf"; pause; return 0; }
  ln=$(cert_lineage "$cf"); m=$(cert_renew_method "$cf"); doms=$(cert_domains "$cf")
  echo >&2; hr; say " ${C_B}Certificate${C_0} — $u"; hr
  say " File:        $cf"
  say " Domain:      ${doms:-?}"
  tm_cert_line "$cfg"
  say " Renewal:     $(cert_method_label "$m")"
  hr
  case "$m" in
    unmanaged)
      info "To renew your own certificate, replace these two files with the new ones:"
      info "  $cf"
      info "  $(jget "$cfg" key_file)"
      info "hs2 notices the change within a minute and switches to it — no restart."
      pause; return 0 ;;
    noconf|off)
      warn "certbot will not renew this certificate automatically."
      info "Re-run the setup for this tunnel to issue a certificate with renewal configured."
      pause; return 0 ;;
  esac
  if ! command -v certbot >/dev/null 2>&1; then
    err "certbot is not installed, so this certificate cannot be renewed from here."; pause; return 0
  fi
  if [ "$m" = manual ]; then
    say "  1) Renew now — certbot shows a TXT record: add it at your DNS provider, wait ~1 min, continue"
  else
    say "  1) Test the automatic renewal (dry run against Let's Encrypt's test server — the"
    say "     certificate is not replaced; certbot's pre/post hooks, if any, do run)"
    say "  2) Renew now (a fresh certificate immediately)"
  fi
  say "  0) Back"
  read -rp "Choose: " c </dev/tty || return 0
  case "$c" in
    1|2) ;;
    *) return 0 ;;
  esac
  if [ "$m" = manual ] && [ "$c" = 2 ]; then return 0; fi
  if [ "$m" = standalone ] && ! cert_port_ok "$cf"; then
    # Busy port, and no pre-hook we can see to free it. The dry run is the real
    # test (a hook we cannot see may still free the port), so it runs; a real
    # renewal is offered only with a warning and a default of No.
    d=$(cert_http01_port "$cf")
    warn "Port $d is in use right now, and certbot needs it for a moment to renew:"
    ss -Hltnp "sport = :$d" 2>/dev/null | sed 's/^/    /' >&2 || true
    if [ "$c" = 2 ]; then
      warn "A renewal now will most likely fail. Run the test (1) first, or free port $d."
      read -rp "  Renew anyway? [y/N]: " a </dev/tty || a=n
      case "$a" in y|Y|yes) ;; *) return 0 ;; esac
    else
      warn "The test below will most likely fail unless something frees port $d."
    fi
  fi
  rc=0
  if [ "$m" = manual ]; then
    [ -n "$doms" ] || { err "Could not read the certificate's domain names."; pause; return 0; }
    local -a dlist=() dargs=()
    read -ra dlist <<< "$doms"            # no glob expansion of *.example.com
    for d in "${dlist[@]}"; do dargs+=(-d "$d"); done
    install_cert_hook
    certbot certonly --manual --preferred-challenges dns --cert-name "$ln" "${dargs[@]}" \
      --force-renewal --agree-tos --register-unsafely-without-email --deploy-hook "$CERT_HOOK" </dev/tty >&2 || rc=$?
  elif [ "$c" = 1 ]; then
    info "Testing the renewal (dry run)…"
    certbot renew --cert-name "$ln" --dry-run </dev/null >&2 2>&1 || rc=$?
    if [ "$rc" = 0 ]; then ok "The automatic renewal works — certbot will renew this certificate on time."
    else err "The renewal test FAILED — the certificate will not renew automatically until this is fixed (see the output above)."; fi
    pause; return 0
  else
    certbot renew --cert-name "$ln" --force-renewal </dev/null >&2 2>&1 || rc=$?
  fi
  if [ "$rc" = 0 ]; then
    configure_renewal "$ln"
    ok "Renewed — now valid until $(cert_until "$cf"). hs2 switches to it without a restart."
  else
    err "Renewal failed (certbot exit $rc) — the current certificate stays in use. See the output above."
  fi
  pause
}

# ---------- Load balancing (lb) menu -----------------------------------------
# The "lb" section spreads a tunnel's links over several (Iran IP, Kharej IP)
# paths by weight (see lb-spec.md). This screen edits it as a pending copy
# (LB_EN, LB_MODE, LB_ROWS), checks it, then applies it with a .prev backup
# and a rollback if the tunnel does not come up. The primary address of each
# side (from addr / bind_local_ip, as the binary derives it) is always a
# member and cannot be removed. JSON is read and written with python3; the
# binary's `hs2 check` has the last word on the result.
#
# LB_ROWS entries: side|ip|weight|sni|cert_file|key_file (side: iran|kharej).
LB_EN=false; LB_MODE=fixed; LB_ROWS=(); LB_PRIM_IR=""; LB_PRIM_KH=""; LB_DIRTY=0; LB_NUM=(); LB_PICK=""

lb_supported(){ case "$(jget "$1" carrier)" in mtcp|l3mtcp|l3) return 0 ;; esac; return 1; }
lb_is_ip4(){
  local o IFS=.; local -a p
  [[ "$1" =~ ^[0-9]{1,3}(\.[0-9]{1,3}){3}$ ]] || return 1
  read -ra p <<< "$1"
  for o in "${p[@]}"; do [ "$((10#$o))" -le 255 ] || return 1; done
  [ "$1" != 0.0.0.0 ]
}
# lb_is_ip ADDR: a usable IPv4 or IPv6 address (not unspecified); lb_norm_ip
# prints it in canonical form (IPv6 compressed, lower case), as hs2 does.
lb_is_ip(){
  lb_is_ip4 "$1" && return 0
  case "$1" in *:*) ;; *) return 1 ;; esac
  python3 -c 'import ipaddress,sys
a=ipaddress.ip_address(sys.argv[1]); sys.exit(1 if a.is_unspecified or a.is_multicast or a.version!=6 else 0)' "$1" 2>/dev/null
}
lb_norm_ip(){
  case "$1" in *:*) python3 -c 'import ipaddress,sys; print(ipaddress.ip_address(sys.argv[1]))' "$1" 2>/dev/null || echo "$1" ;; *) echo "$1" ;; esac
}
# lb_own_side CFG: the side this server is (Iran = mode dial).
lb_own_side(){ if cfg_is_dial "$1"; then echo iran; else echo kharej; fi; }
# lb_listen_side CFG: the side that LISTENS (and so serves per-address certs):
# Iran in reverse, Kharej in direct.
lb_listen_side(){ if cfg_is_reverse "$1"; then echo iran; else echo kharej; fi; }
lb_side_label(){ if [ "$1" = iran ]; then echo Iran; else echo Kharej; fi; }

# lb_prims CFG: the primary IP of each side, the same rule as the binary's
# lbPrimaries: addr's host is the listening side's address (or the address
# dialed), bind_local_ip the dialer's source. "" = not a fixed IP (default
# route / wildcard listen): it is then an unlisted member with an equal share.
lb_prims(){
  local cfg="$1" a host bind
  a=$(jget "$cfg" addr); host=${a%:*}; host=${host#[}; host=${host%]}
  lb_is_ip "$host" && host=$(lb_norm_ip "$host") || host=""
  bind=$(jget "$cfg" bind_local_ip); lb_is_ip "$bind" && bind=$(lb_norm_ip "$bind") || bind=""
  if cfg_is_dial "$cfg"; then
    if cfg_is_reverse "$cfg"; then LB_PRIM_IR=$host; LB_PRIM_KH=""
    else LB_PRIM_IR=$bind; LB_PRIM_KH=$host; fi
  else
    if cfg_is_reverse "$cfg"; then LB_PRIM_IR=$host; LB_PRIM_KH=$bind
    else LB_PRIM_IR=""; LB_PRIM_KH=$host; fi
  fi
}
lb_prim_of(){ if [ "$1" = iran ]; then echo "$LB_PRIM_IR"; else echo "$LB_PRIM_KH"; fi; }

lb_field(){ # row field(1..6)
  local IFS='|'; local -a f; read -ra f <<< "$1|"; printf '%s' "${f[$(( $2 - 1 ))]:-}"
}
lb_row_set(){ # index field value
  local IFS='|'; local -a f; read -ra f <<< "${LB_ROWS[$1]}|"
  while [ "${#f[@]}" -lt 6 ]; do f+=(""); done
  f[$(( $2 - 1 ))]="$3"
  LB_ROWS[$1]="${f[0]}|${f[1]}|${f[2]}|${f[3]}|${f[4]}|${f[5]}"
}
# lb_side_idx SIDE: the LB_ROWS indexes of one side, in order.
lb_side_idx(){ local i; for i in "${!LB_ROWS[@]}"; do [ "$(lb_field "${LB_ROWS[$i]}" 1)" = "$1" ] && echo "$i"; done; return 0; }
lb_count(){ lb_side_idx "$1" | grep -c . || true; }
lb_find(){ # side ip -> index (or nothing)
  local i; for i in $(lb_side_idx "$1"); do [ "$(lb_field "${LB_ROWS[$i]}" 2)" = "$2" ] && { echo "$i"; return 0; }; done; return 0
}
# lb_pseudo SIDE: the equal share the side's unknown primary ("") joins with,
# or nothing when the side's primary is a listed IP.
lb_pseudo(){ [ -z "$(lb_prim_of "$1")" ] && echo $(( 100 / ($(lb_count "$1") + 1) )); return 0; }
lb_sum(){
  local s=0 i p
  for i in $(lb_side_idx "$1"); do s=$(( s + $(lb_field "${LB_ROWS[$i]}" 3) )); done
  p=$(lb_pseudo "$1"); echo $(( s + ${p:-0} ))
}

# lb_load CFG: read the lb section into the pending copy and make each known
# primary a listed member (with the share the binary would give it).
lb_load(){
  local cfg="$1" out line side ip n p
  out=$(python3 - "$cfg" <<'PY'
import json, sys
m = json.load(open(sys.argv[1]))
lb = m.get("lb") or {}
print(("true" if lb.get("enabled") else "false") + "|" + (lb.get("mode") or "fixed"))
for side in ("iran", "kharej"):
    for e in lb.get(side) or []:
        print("|".join([side, str(e.get("ip", "")), str(int(e.get("weight", 0) or 0)),
                        e.get("sni", "") or "", e.get("cert_file", "") or "", e.get("key_file", "") or ""]))
PY
) || { err "Cannot read $cfg as JSON."; return 1; }
  LB_ROWS=()
  line=${out%%$'\n'*}; LB_EN=${line%%|*}; LB_MODE=${line#*|}
  while IFS= read -r line; do [ -n "$line" ] && LB_ROWS+=("$line"); done < <(printf '%s\n' "$out" | tail -n +2)
  lb_prims "$cfg"
  for side in iran kharej; do
    p=$(lb_prim_of "$side"); [ -n "$p" ] || continue
    [ -n "$(lb_find "$side" "$p")" ] && continue
    n=$(lb_count "$side")
    LB_ROWS=("$side|$p|$(( 100 / (n + 1) ))|||" "${LB_ROWS[@]}")
  done
  LB_DIRTY=0
  return 0
}

# lb_write CFG OUT: CFG with its lb section replaced by the pending copy (lb
# goes last, so the installer's grep readers keep finding the top-level keys).
lb_write(){
  local rows; rows=$(printf '%s\n' "${LB_ROWS[@]}")
  LB_ROWS_TXT="$rows" python3 - "$1" "$2" "$LB_EN" "$LB_MODE" <<'PY'
import json, os, sys
src, out, en, mode = sys.argv[1:5]
m = json.load(open(src))
# What this screen does not show (direction, TCP/UDP, Reality of an address, the
# UDP port, …) stays as it is.
old = m.pop("lb", None) or {}
lb = {k: v for k, v in old.items() if k not in ("enabled", "mode", "iran", "kharej")}
lb.update({"enabled": en == "true", "mode": mode, "iran": [], "kharej": []})
keep = {(s, e.get("ip")): {k: v for k, v in e.items() if k not in ("ip", "weight", "sni", "cert_file", "key_file")}
        for s in ("iran", "kharej") for e in old.get(s) or []}
for line in os.environ.get("LB_ROWS_TXT", "").splitlines():
    if not line:
        continue
    side, ip, w, sni, cf, kf = (line.split("|") + [""] * 6)[:6]
    e = {"ip": ip, "weight": int(w or 0), **keep.get((side, ip), {})}
    if sni: e["sni"] = sni
    if cf: e["cert_file"] = cf
    if kf: e["key_file"] = kf
    lb[side].append(e)
m["lb"] = lb
with open(out, "w") as f:
    json.dump(m, f, indent=2)
    f.write("\n")
PY
}
# lb_block CFG: the lb section of CFG as JSON, to copy to the other server.
lb_block(){ python3 -c 'import json,sys; print("\"lb\": " + json.dumps(json.load(open(sys.argv[1])).get("lb"), indent=2))' "$1"; }

# lb_split SIDE: equal shares (the remainder to the first addresses); an
# unknown primary keeps the share the binary gives it.
lb_split(){
  local side="$1" n p base r i k=0
  n=$(lb_count "$side"); [ "$n" -gt 0 ] || return 0
  p=$(lb_pseudo "$side"); p=${p:-0}
  base=$(( (100 - p) / n )); r=$(( 100 - p - base * n ))
  for i in $(lb_side_idx "$side"); do
    if [ "$k" -lt "$r" ]; then lb_row_set "$i" 3 $(( base + 1 )); else lb_row_set "$i" 3 "$base"; fi
    k=$(( k + 1 ))
  done
  LB_DIRTY=1
}

lb_local_ips(){ ip -o addr show 2>/dev/null | awk '$3=="inet" || ($3=="inet6" && $4 !~ /^fe80/) {print $4}' | cut -d/ -f1; }
# lb_port_busy IP PORT: something other than hs2 listens on IP:PORT (or on the
# wildcard of PORT). hs2 itself (this tunnel, already on lb) is fine.
lb_port_busy(){
  local a="$1:$2"; case "$1" in *:*) a="[$1]:$2" ;; esac
  ss -Hltnp "sport = :$2" 2>/dev/null | awk -v a="$a" -v p="$2" \
    '($4==a || $4=="0.0.0.0:"p || $4=="*:"p || $4=="[::]:"p) && $0 !~ /"hs2/ {f=1} END{exit !f}'
}
lb_hs2_on80(){ ss -Hltnp "sport = :80" 2>/dev/null | grep -q '"hs2'; }

# lb_check CFG NEWCFG: everything that must hold before the change is applied.
# Prints each problem; returns 1 if any.
lb_check(){
  local cfg="$1" new="$2" bad=0 side s i row ip cf kf secs own lis port locals
  if [ "$LB_EN" = true ]; then
    for side in iran kharej; do
      s=$(lb_sum "$side")
      [ "$s" = 100 ] || { say "  ${C_R}✗ $(lb_side_label "$side") shares add up to $s%, must be 100% (use 'Split equally').${C_0}"; bad=1; }
    done
    own=$(lb_own_side "$cfg"); lis=$(lb_listen_side "$cfg")
    locals=$(lb_local_ips)
    port=$(jget "$cfg" addr); port=${port##*:}
    for i in $(lb_side_idx "$own"); do
      row=${LB_ROWS[$i]}; ip=$(lb_field "$row" 2)
      if ! printf '%s\n' "$locals" | grep -qxF "$ip"; then
        say "  ${C_R}✗ $ip is not an address of this server (ip addr) — add it to the network interface first.${C_0}"; bad=1; continue
      fi
      if [ "$own" = "$lis" ] && [ "$ip" != "$(lb_prim_of "$own")" ] && lb_port_busy "$ip" "$port"; then
        say "  ${C_R}✗ Port $port on $ip is already in use by another program:${C_0}"
        ss -Hltnp "sport = :$port" 2>/dev/null | sed 's/^/      /' >&2 || true
        bad=1
      fi
    done
    if [ "$own" = "$lis" ]; then
      for i in $(lb_side_idx "$own"); do
        row=${LB_ROWS[$i]}; ip=$(lb_field "$row" 2); cf=$(lb_field "$row" 5); kf=$(lb_field "$row" 6)
        [ -n "$cf$kf" ] || continue
        if [ ! -f "$cf" ] || [ ! -f "$kf" ]; then
          say "  ${C_R}✗ $ip: certificate or key file missing ($cf, $kf).${C_0}"; bad=1; continue
        fi
        secs=$(cert_secs_left "$cf")
        if [ -z "$secs" ]; then say "  ${C_R}✗ $ip: $cf is not a readable certificate.${C_0}"; bad=1
        elif [ "$secs" -le 0 ]; then say "  ${C_R}✗ $ip: certificate $cf has EXPIRED — get a new one (option 7).${C_0}"; bad=1; fi
      done
    fi
  fi
  [ "$bad" = 0 ] || return 1
  info "Checking the new config with hs2 check…"
  tm_validate "$new" || return 1
  return 0
}

# lb_can_reload CFG: the running hs2 reloads its lb section on SIGHUP (stage 6:
# its status says lb_reload) and lb stays on (turning it on or off, or an older
# hs2, needs the restart).
lb_can_reload(){
  local sf; sf=$(status_path "$1")
  [ "$LB_EN" = true ] || return 1
  status_fresh "$sf" || return 1
  [ "$(jraw "$sf" lb_reload)" = true ]
}

# reload_unit UNIT: SIGHUP to the tunnel — `systemctl reload` when the unit
# has ExecReload, else kill -HUP to its main process.
reload_unit(){
  local u="$1" pid
  if systemctl show -p ExecReload "$u" 2>/dev/null | grep -q 'path='; then
    systemctl reload "$u" 2>/dev/null && return 0
  fi
  pid=$(tm_prop "$u" MainPID)
  [ "${pid:-0}" != 0 ] || return 1
  kill -HUP "$pid" 2>/dev/null
}

# lb_reloaded CFG SINCE: the daemon took the new lb section (its status shows
# a load at or after SINCE, unix seconds) within ~8 s.
lb_reloaded(){
  local sf i at; sf=$(status_path "$1")
  for i in $(seq 1 16); do
    at=$(jraw "$sf" lb_loaded_at)
    [ -n "$at" ] && [ "$at" -ge "$2" ] 2>/dev/null && return 0
    sleep 0.5
  done
  return 1
}

# lb_apply UNIT CFG: check, back up as .prev, write, then reload this tunnel
# (SIGHUP: no restart, no link closed) when the running hs2 can, else restart
# it; if it does not take the change, put .prev back. Then: the other server
# needs the same only when it does not read announcements (older hs2).
lb_apply(){
  local u="$1" cfg="$2" new since reload=0 t0 sf
  lb_can_reload "$cfg" && reload=1
  new=$(mktemp "$CFG_DIR/.hs2-lb.XXXXXX"); chmod 600 "$new"
  if ! lb_write "$cfg" "$new"; then rm -f "$new"; err "Could not write the new config."; return 1; fi
  say ""; info "Checking the change before applying it…"
  if ! lb_check "$cfg" "$new"; then
    rm -f "$new"; warn "Not applied — fix the problems above. $u is untouched."; return 1
  fi
  tm_ports_backup "$cfg" || { rm -f "$new"; return 1; }
  if ! cfg_put "$new" "$cfg"; then rm -f "$new"; err "Could not save $cfg (disk full?) — it is unchanged."; return 1; fi
  rm -f "$new"
  ok "Saved. The previous version is kept as $cfg.prev"
  since=$(date '+%Y-%m-%d %H:%M:%S')
  if [ "$reload" = 1 ]; then
    t0=$(date +%s)
    info "Reloading $u (no restart — links stay up; shares move as links are replaced)…"
    if reload_unit "$u" && lb_reloaded "$cfg" "$t0"; then
      ok "Applied without a restart — $u is running with the new load-balancing settings."
    else
      err "$u did not take the change. Restoring the previous config."
      tm_log_since "$u" "$since"
      cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."
      reload_unit "$u" || true
      lb_load "$cfg" >/dev/null 2>&1 || true
      return 1
    fi
  else
  info "Restarting $u to apply the change…"
  if ! restart_unit "$u"; then
    err "$u did not come up with the change. Restoring the previous config."
    tm_log_since "$u" "$since"
    cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."
    if restart_unit "$u"; then ok "Previous config restored — $u is running again."
    else err "$u is still not running with the previous config. Check the log."; fi
    lb_load "$cfg" >/dev/null 2>&1 || true
    return 1
  fi
  ok "Applied — $u is running with the new load-balancing settings."
  fi
  LB_DIRTY=0
  sf=$(status_path "$cfg")
  if status_fresh "$sf" && [ "$(jraw "$sf" lb_peer_advert)" = true ]; then
    info "The other server reads this server's announcement: nothing to repeat there. (Its own addresses are changed on that server.)"
    return 0
  fi
  echo >&2; hr
  if [ "$(lb_own_side "$cfg")" = "$(lb_listen_side "$cfg")" ] && [ -n "$(lb_prim_of "$(lb_listen_side "$cfg")")" ]; then
    # This server listens (on a fixed primary IP) and announces its
    # addresses: the dialing server takes them from that announcement and
    # needs no address of its own. (A wildcard listen announces nothing.)
    if [ "$LB_EN" = true ]; then
      warn "On the OTHER server of this tunnel, load balancing only needs to be ON:"
      info "there: open this tunnel → l) Load balancing → 1 (turn ON) → 8 (apply). If it is already ON, nothing to do."
      info "No addresses to add there — it reads this server's announcement and dials the addresses listed here."
    else
      info "Load balancing is OFF here; the other server goes back to the primary address by itself."
    fi
    say "  ${C_D}(Only if that server runs an hs2 too old to read announcements: put this section in its config instead.)${C_0}"
  else
    warn "Make the SAME change on the OTHER server of this tunnel, or the paths will not match."
    info "Open this tunnel there → l) Load balancing, or put this section in its config:"
  fi
  hr
  lb_block "$cfg" >&2
  hr
  return 0
}

# lb_get_cert UNIT CFG INDEX: a certificate for one address's subdomain (its A
# record must point at that address), via hs2's own ACME responder when
# acme_webroot is on. Offers to turn acme_webroot on when hs2 holds port 80.
lb_get_cert(){
  local u="$1" cfg="$2" i="$3" row ip sni a out cf kf
  row=${LB_ROWS[$i]}; ip=$(lb_field "$row" 2); sni=$(lb_field "$row" 4)
  if [ -z "$sni" ]; then
    read -rp "  Subdomain for $ip (its A record — AAAA for an IPv6 address — must point at $ip): " sni </dev/tty || return 0
    [ -n "$sni" ] || return 0
    lb_row_set "$i" 4 "$sni"; LB_DIRTY=1
  fi
  if [ -z "$(cfg_acme_webroot "$cfg")" ] && lb_hs2_on80; then
    warn "Port 80 is held by hs2 (a user port), so certbot cannot use it directly."
    info "hs2 can answer the certificate check itself (\"acme_webroot\")."
    read -rp "  Turn acme_webroot on now? This restarts $u. [Y/n]: " a </dev/tty || a=n
    case "${a:-y}" in
      n|N|no) warn "No certificate requested."; return 0 ;;
    esac
    tm_ports_backup "$cfg" || return 0
    if ! python3 -c 'import json,os,sys; m=json.load(open(sys.argv[1])); m["acme_webroot"]="on"; t=sys.argv[1]+".put"; f=open(t,"w"); os.chmod(t,0o600); f.write(json.dumps(m, indent=2)+"\n"); f.close(); os.replace(t,sys.argv[1])' "$cfg"; then
      err "Could not write acme_webroot."; return 0
    fi
    if ! tm_validate "$cfg"; then cfg_put "$cfg.prev" "$cfg" || true; warn "Not changed."; return 0; fi
    if ! restart_unit "$u"; then
      err "$u did not come up with acme_webroot on. Restoring the previous config."
      cfg_put "$cfg.prev" "$cfg" || err "Could not restore $cfg from $cfg.prev (disk full?)."; restart_unit "$u" || true; return 0
    fi
    ok "acme_webroot is on — $u answers certificate checks on port 80."
    cert_offer_webroot_switch "$cfg" </dev/tty || true
  fi
  # cert_get_webroot dies on failure: run it in a subshell so the menu stays.
  out=$(cert_get_webroot "$cfg" "$sni") || { err "No certificate for $sni."; return 0; }
  out=$(printf '%s' "$out" | tail -n1)
  cf=${out%%|*}; kf=${out#*|}
  lb_row_set "$i" 5 "$cf"; lb_row_set "$i" 6 "$kf"; LB_DIRTY=1
  ok "$ip now uses $cf (apply with 8 to put it into use)."
}

# lb_live_render UNIT STATUSFILE [VIEW] [CUTSFILE] [CFG]: one screen of the live load-balancing
# view from the status file (lb_paths / lb_pairs / lb_total / lb_report, see
# cmd/hs2/status.go), parsed with python3's json, so no JSON escape (>) reaches
# the screen. VIEW: main (default: a 2-line header, one table per Iran IP,
# the cut / idle IPs on one line, the Kharej IPs, at most 2 verdicts), paths
# (the full per-path table), matrix (Iran IP x Kharej IP), kharej (the full
# Kharej-IP table) or help (main + the legend). CUTSFILE (4th): `hs2 lb
# history` output for the CUTS column. Width: $COLUMNS, else the
# terminal's; under 100 columns RTT and then UP are left out. A locale that is
# not UTF-8 gets ASCII ('*' dots, '#' bars). An older hs2 without lb_paths
# gets its one-line summary and a note.
lb_live_render(){
  LB_VIEW="${3:-main}" LB_CUTS="${4:-}" LB_CFG="${5:-}" LB_PARK="${HS2_PARK_DIR:-/var/lib/hs2}/lb-park-${1%.service}.json" \
  LB_COLS="${COLUMNS:-}" LB_LOC="${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" \
  C_R="$C_R" C_Y="$C_Y" C_G="$C_G" C_B="$C_B" C_D="$C_D" C_0="$C_0" python3 - "$1" "$2" <<'PY' >&2
import ipaddress, json, os, re, sys, time, datetime
unit, path = sys.argv[1], sys.argv[2]
view = os.environ.get("LB_VIEW") or "main"
R, Y, G, B, D, Z = (os.environ.get(k, "") for k in ("C_R", "C_Y", "C_G", "C_B", "C_D", "C_0"))
# the locale as the shell has it (python coerces a C locale to UTF-8)
loc = os.environ.get("LB_LOC", "")
UTF = bool(re.search(r"utf-?8", loc, re.I)) and not os.environ.get("HS2_ASCII")
try:
    COLS = int(os.environ.get("LB_COLS") or 0) or os.get_terminal_size(2).columns
except Exception:
    COLS = 100
COLS = max(60, COLS)
ASCII = str.maketrans({"·": "|", "→": "->", "—": "-", "–": "-", "…": "~", "✓": "ok", "✗": "no",
                       "●": "*", "↓": "dn", "↑": "up", "×": "x", "─": "-", "▏": "#"})
_print = print
def print(*a):
    s = " ".join(str(x) for x in a)
    _print(s if UTF else s.translate(ASCII).encode("ascii", "replace").decode())
try:
    st = json.load(open(path))
except Exception:
    print("  (the status file is unreadable right now)")
    sys.exit(0)
paths, tot = st.get("lb_paths") or [], st.get("lb_total")
# l494: during a ZDU drain the rows include the draining old process; TOTAL adds the
# bytes carried from the processes since the last cold start (lb_since)
drain, since = st.get("lb_drain"), st.get("lb_since")
if st.get("lb_paths") and st.get("lb_paths_all") and st.get("lb_total_all"):
    paths, tot = st["lb_paths_all"], st["lb_total_all"]
side = st.get("lb_side", "")
iran_side = st.get("role") == "Iran side"
rep = st.get("lb_report") or {}
auto = st.get("lb_mode") == "auto"

def ago(t, short=False):
    d = max(0, int(time.time()) - int(t))
    if d < 60: s = "%ds" % d
    elif d < 3600: s = "%dm" % (d // 60)
    elif d < 86400: s = "%dh %dm" % (d // 3600, d % 3600 // 60)
    else: s = "%dd" % (d // 86400)
    return s if short else s + " ago"

def gotime(s):
    # Go's RFC 3339 with nanoseconds -> unix seconds (None if unparsable)
    try:
        m = re.match(r"(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)(\.\d+)?(Z|[+-]\d\d:\d\d)$", s or "")
        if not m: return None
        tz = "+00:00" if m.group(3) == "Z" else m.group(3)
        return datetime.datetime.fromisoformat(m.group(1) + tz).timestamp()
    except Exception:
        return None

def vlen(s):  # visible length (no colour codes)
    return len(re.sub(r"\033\[[0-9;]*m", "", s))

# ---- header: what, how, the other server ---------------------------------
# the dialing side's path report (listening side): its age, and stale when
# older than the engine's 15 s (lbReportFresh) or when the edge says so
# (auto_reason "report stale": it steers by the shares as set meanwhile)
RT = gotime(rep.get("at")) if rep else None
STALE = (RT is not None and (st.get("updated") or time.time()) - RT > 15) or any(
    (p.get("auto_reason") or "") == "report stale" for p in (paths or []) + (st.get("lb_pairs") or []))
def header():
    who = []
    if st.get("role"): who.append(st["role"])
    if side: who.append({"dial": "dials", "listen": "listens"}.get(side, side))
    parts = [B + unit + Z, ", ".join(who) or "?"]
    if st.get("lb_mode"):
        m = st["lb_mode"]
        if auto and st.get("lb_auto2"): m += " (fast)"
        parts.append("mode " + m)
    if st.get("lb_reload"):
        pa = st.get("lb_peer_advert")
        peer = ("peer " + (G + "✓ " + Z if UTF else "") + "reads announcements") if pa else \
               ("peer " + Y + "✗" + Z + " does not read announcements") if pa is False else "peer: not known yet"
        if STALE:
            peer += " · " + Y + "report stale" + (" (" + ago(RT) + ")" if RT else "") + Z
        elif RT:
            peer += " · report " + ago(RT)
        elif st.get("lb_peer_at"):
            peer += " · exchange " + ago(st["lb_peer_at"])
        parts.append(peer)
    print("  " + " · ".join(parts))

if not paths:
    header()
    print()
    txt = st.get("lb_text", "")
    if txt:
        print("  " + txt)
        print("  %s(this hs2 reports only this summary: update hs2 for the per-path table)%s" % (D, Z))
    elif st.get("lb_reload") or st.get("lb_source"):
        print("  Load balancing is on, but the running hs2 is too old to report each path.")
        print("  %sUpdate hs2 on this server to see links, users, traffic, loss and RTT per path here.%s" % (D, Z))
    else:
        print("  (load balancing is not active in the running tunnel)")
    sys.exit(0)

def mbit(x):
    return "%.1f" % x if x < 1000 else "%.0f" % x

# ---- path MTU (mt135: pmtu_down / pmtu_up per path, as `hs2 lb show`) -------
# per reading: the median and its lowest link; low = a median under 1280
# (red), a link under 1280 or a drop in the last 10 min (pmtuRecent: yellow)
def pmtu(p):
    """(median: the lower of the two directions, lowest link when lower than
    that median or 0, level 0/1/2, "d/u" medians) or None without a reading"""
    xs = [x for x in (p.get("pmtu_down"), p.get("pmtu_up")) if x]
    if not xs: return None
    med = min(x.get("pmtu_med", 0) for x in xs)
    lows = [x.get("pmtu_min", 0) for x in xs if 0 < x.get("pmtu_min", 0) < x.get("pmtu_med", 0)]
    lo = min(lows) if lows else 0
    lvl = 2 if med and med < 1280 else 0
    if not lvl and ((lo and lo < 1280) or any(x.get("pmtu_drops") and x.get("last_drop_s", 10**9) < 600 for x in xs)):
        lvl = 1
    f = lambda x: str(x.get("pmtu_med", 0)) if x else "-"
    return med, lo, lvl, f(p.get("pmtu_down")) + "/" + f(p.get("pmtu_up"))
def mtu_txt(med, lo, hi=0):
    if med and hi > med: return "%d-%d" % (med, hi)  # a Kharej IP over TCP and UDP paths
    return "-" if not med else str(med) + (" (min %d)" % lo if lo else "")

# ---- cuts in the last 24 h: `hs2 lb history` (the judge's journal lines,
# per "local>remote" pair as the dialing side names it), cached by lb_live
# every 60 s in LB_CUTS; no file = no CUTS column
CUTS = None
try:
    if os.environ.get("LB_CUTS"):
        CUTS = {}
        for ln in open(os.environ["LB_CUTS"]):
            m = re.match(r"^(\S+)>(\S+)\s+cuts:\s+(\d+)\s*$", ln)
            if m: CUTS[(m.group(1), m.group(2))] = CUTS.get((m.group(1), m.group(2)), 0) + int(m.group(3))
except Exception:
    CUTS = None
def cuts_of(a, b):
    """cuts of every pair a row covers (either side may list several IPs;
    the journal names the pair from the dialing side: both orders count)"""
    if CUTS is None: return None
    n = 0
    for x in (a or "").split(","):
        for y in (b or "").split(","):
            x, y = x.strip(), y.strip()
            n += CUTS.get((x, y), 0) + (CUTS.get((y, x), 0) if x != y else 0)
    return n

# ---- parked IPs (`hs2 lb park`: weight 0 until a time, restored by a timer)
try:
    PARKS = [q for q in json.load(open(os.environ.get("LB_PARK", ""))) if q.get("ip")]
except Exception:
    PARKS = []

# ---- per Iran IP / per Kharej IP, from the (Iran IP, Kharej IP) pairs ------
pairs = list(st.get("lb_pairs") or paths)
iran_dials = (iran_side and side == "dial") or (not iran_side and side == "listen")
def ik(p):
    l, r = p.get("local", ""), p.get("remote", "")
    if l == "*": l = "(default)"
    return (l, r) if iran_side else (r, l)
# every address is counted once: one that only lb_paths names, or that the config
# lists and nothing reports, is not in lb_pairs and used to vanish from the view
try: CFG = json.load(open(os.environ.get("LB_CFG") or os.devnull))
except Exception: CFG = {}
def nip(ip):
    try: return str(ipaddress.ip_address(ip.strip("[]")))
    except ValueError: return ip
_has = {nip(x.strip()) for p in pairs for x in ik(p)[0].split(",")}
for p in paths:
    if any(nip(x.strip()) not in _has for x in ik(p)[0].split(",") if x):
        pairs.append(p); _has |= {nip(x.strip()) for x in ik(p)[0].split(",")}
if (CFG.get("lb") or {}).get("enabled"):
    for e in CFG["lb"].get("iran") or []:
        ip = e.get("ip", "")
        if ip and nip(ip) not in _has and not (ip.startswith("auto6") and any(":" in x for x in _has)):
            _has.add(nip(ip)); pairs.append({"local" if iran_side else "remote": ip, "unused": True, "via": e.get("via"), "dir": e.get("dir") or "reverse"})
# ---- the UDP / GRE carriers: which are blocked, since when, and where they go
TOU = st.get("lb_tou") or []
def hm(t):
    a, b = time.localtime(t), time.localtime()
    return time.strftime("%H:%M" if a[:3] == b[:3] else "%m-%d %H:%M", a)
def blocked(ip, vset):
    """(proto, since or 0) of a set carrier that does not get through now"""
    for q in ("gre", "udp"):
        if vset not in (q, "auto"): continue
        ts = [x for x in TOU if (x.get("proto") or "udp") == q and nip(x.get("path", "").split(" > ")[0 if iran_side else -1].strip()) == nip(ip)]
        if ts and not any(x.get("state") == "up" for x in ts) and any(x.get("state") in ("down", "connecting") for x in ts):
            return q.upper(), max([x.get("at") or 0 for x in ts if re.match(r"(?i)%s does not get through" % q, x.get("why") or "")] or [0])
    return None
# the dialing side's report (listening side): its sender loss and cuts per pair
rp = {}
for q in [] if STALE else rep.get("paths") or []:  # a stale report: none of its figures
    a, b = q.get("local", ""), q.get("remote", "")
    rp[(a, b) if iran_dials else (b, a)] = q
def sloss(p, i, k):
    """the sender's down loss of a pair: (value or None, estimate?)"""
    v = p.get("loss_down_pct")
    if v is not None and p.get("loss_down_src") != "receiver":
        return v, False
    q = rp.get((i, k))
    if q and (q.get("raw_pct", 0) >= 0 or q.get("loss_pct")):
        return q.get("loss_pct", 0), False
    m = re.search(r"loss (\d+(?:\.\d+)?)%", p.get("auto_reason", ""))
    if m:
        return float(m.group(1)), False
    return (v, True) if v is not None else (None, False)
def is_cut(p, i, k):
    q = rp.get((i, k))
    return (p.get("auto_reason") or "").startswith("cut") or bool(q and q.get("cut"))

# l689: who dials a path: what is set, and what runs when it differs. An hs2
# without directions reports no "dir": no DIR column then.
HASDIR = any(p.get("dir") for p in list(paths) + list(pairs))
ARW = "→" if UTF else ">"
dirset = {}
for p in list(paths) + list(pairs):
    if p.get("dir"):
        a, b = p.get("local", ""), p.get("remote", "")
        dirset.setdefault(a if iran_side else b, p["dir"])
def dir_txt(d, n, links):
    live = "direct" if n else "reverse"
    if not d: return live if links else "-"
    if 0 < n < links: return "%s %d/%d" % ("direct" if d == "direct" else d + ARW + "direct", n, links)
    return d if not links or d == live else d + ARW + live
# What a path's links run in: TCP, or TCP inside UDP or GRE (hs2 lb via). An hs2
# without "via" runs TCP only. "udp>TCP": set udp, nothing runs in UDP now.
# g: how many of the n are in GRE ("auto" picks between TCP, UDP and GRE itself).
def via_txt(v, n, links, g=0):
    if not links: return {"udp": "UDP", "gre": "GRE", "auto": "auto"}.get(v, "TCP")
    w = "GRE" if v == "gre" or n and g == n else "UDP+GRE" if g else "UDP"
    live = w if n == links else "%s %d/%d" % (w, n, links) if n else "TCP"
    if v == "auto" or v in ("udp", "gre") and not n: return v + ARW + live
    return live
def via_col(v, n, links):
    return Y if v in ("udp", "gre") and links and not n else ""
def dir_col(d, n, links):
    if d == "direct" and links and not n: return Y   # set direct, running reverse
    return ""
def agg(keyf, skip=()):
    """rows per IP; pairs whose Iran IP is in skip (cut as a whole) do not
    colour the row (a Kharej IP is not to blame for a cut Iran IP)"""
    out, order = {}, []
    for p in pairs:
        i, k = ik(p)
        key = keyf(i, k)
        if not key: continue
        if key not in out:
            out[key] = []; order.append(key)
        out[key].append((p, i, k))
    rows = []
    for key in order:
        ps = out[key]
        r = {"ip": key, "n": len(ps), "links": 0, "tgt": 0, "users": 0, "dn": 0.0, "up": 0.0, "share": 0.0,
             "mtu": 0, "mtulo": 0, "mtulvl": 0, "mtulow": 0, "cuts": None if CUTS is None else 0}
        lw, ls, est, rw, rs, ncut, cutl = 0.0, 0.0, False, 0, 0.0, 0, []
        ulw, uls = 0.0, 0.0
        red, yel = [], []
        for p, i, k in ps:
            r["links"] += p.get("links", 0); r["oldl"] = r.get("oldl", 0) + p.get("old_links", 0); r["users"] += p.get("users", 0); r["tgt"] += p.get("target", 0)
            m = pmtu(p)
            if m:
                med, lo, ml, _ = m
                r["mtuhi"] = max(r.get("mtuhi", 0), med)
                if med and (not r["mtu"] or med < r["mtu"]): r["mtu"] = med
                if lo and (not r["mtulo"] or lo < r["mtulo"]): r["mtulo"] = lo
                r["mtulvl"] = max(r["mtulvl"], min(ml, 1)); r["mtulow"] += ml == 2
            if CUTS is not None:
                r["cuts"] += cuts_of(i if i != "(default)" else "", k)
            r["dn"] += p.get("down_mbit", 0); r["up"] += p.get("up_mbit", 0)
            r["dl"] = r.get("dl", 0) + p.get("direct_links", 0); r.setdefault("dirs", set()).add(p.get("dir") or dirset.get(i, ""))
            r["ul"] = r.get("ul", 0) + p.get("udp_links", 0); r["gl"] = r.get("gl", 0) + (p.get("gre_links", 0) or (p.get("udp_links", 0) if p.get("via") == "gre" else 0)); r.setdefault("vias", set()).add(p.get("via") or "tcp")
            r["share"] += (p.get("eff_pct") if auto and p.get("eff_pct") is not None else p.get("share_pct", 0)) or 0
            if p.get("loss_up_pct") is not None:   # ↑: the Iran side's resends (where it reads them)
                uw = max(p.get("up_mbit", 0), 0.01); ulw += uw; uls += p["loss_up_pct"] * uw
            v, e = sloss(p, i, k)
            if v is not None:
                w = max(p.get("down_mbit", 0), 0.01)
                lw += w; ls += v * w; est = est or e
            if p.get("rtt_p50_ms"):
                w = max(p.get("links", 0), 1); rw += w; rs += p["rtt_p50_ms"] * w
            stt = p.get("state", "ok")
            if p.get("unused"): red.append("not in use"); continue
            if i in skip: continue
            if is_cut(p, i, k):
                ncut += 1
                if v is not None: cutl.append(v)
            elif stt == "cooling": red.append("cooling %ds" % p.get("cooled_s", 0))
            elif stt == "no-peer": red.append("no lb on peer")
            elif stt == "probing": yel.append("probing")
            elif stt == "draining": yel.append("old process" if p.get("old_only") else "removed")  # l494
            elif (p.get("auto_reason") or "") == "recovering": yel.append("recovering")
            elif p.get("auto_factor") and p["auto_factor"] < 0.9: yel.append("lowered")
            if p.get("degraded") or p.get("suspect"):
                yel.append("replacing %d" % (p.get("degraded", 0) + p.get("suspect", 0)))
            if p.get("fails"): yel.append("dial fails %d" % p["fails"])
        if r["mtulo"] and r["mtu"] and r["mtulo"] >= r["mtu"]: r["mtulo"] = 0
        ds = r.get("dirs") or {""}
        r["dset"] = list(ds)[0] if len(ds) == 1 else "mixed"
        r["dir"] = dir_txt(r["dset"], r.get("dl", 0), r["links"]) if len(ds) == 1 else "%d/%d direct" % (r.get("dl", 0), r["links"])
        vs = r.get("vias") or {"tcp"}
        r["vset"] = list(vs)[0] if len(vs) == 1 else ""
        r["via"] = via_txt(r["vset"], r.get("ul", 0), r["links"], r.get("gl", 0))
        if len(vs) > 1 and 0 < r.get("ul", 0) < r["links"]:   # its paths differ: some run in UDP, the rest in TCP
            r["via"] = "TCP+UDP %d/%d" % (r["ul"], r["links"])
        if len(vs) > 1 and r.get("gl", 0):
            w = (["TCP"] if r["ul"] < r["links"] else []) + (["UDP"] if r["gl"] < r["ul"] else []) + ["GRE"]
            r["via"] = "+".join(w) + ("" if r["ul"] == r["links"] else " %d/%d" % (r["ul"], r["links"]))
        r["loss"] = ls / lw if lw else None
        r["uloss"] = uls / ulw if ulw else None
        r["est"] = est
        r["rtt"] = rs / rw if rw else None
        r["cut"] = ncut == len(ps)
        # a set carrier that is blocked: the reason, before what it does to the path
        r["blk"] = blocked(key, r["vset"]) if keyf("i", "k") == "i" else None
        if r["blk"] and r["vset"] == "auto" and not r["cut"] and (r["loss"] or 0) <= 3: r["blk"] = None   # auto does well without it
        r["dead"] = r["cut"] or (red and len(red) == len(ps))
        st_ = []
        if r["blk"]:
            st_.append((2 if r["cut"] else 1, r["blk"][0] + " blocked" + (", parked" if r["cut"] else "")))
        elif ncut == len(ps):
            st_.append((2, "cut %.0f%%" % max(cutl) if cutl else "cut"))
        elif ncut:
            st_.append((1, "cut %d/%d" % (ncut, len(ps))))
        # a state held by only some of a row's pairs says how many (a Kharej IP over
        # 11 Iran IPs: "lowered 1/11", not "lowered")
        cnt = lambda l, s: ("%s %d/%d" % (s, l.count(s), len(ps))) if 1 < len(ps) and l.count(s) < len(ps) else s
        for s in dict.fromkeys(red): st_.append((2, cnt(red, s)))
        for s in dict.fromkeys(yel): st_.append((1, cnt(yel, s)))
        # low MTU (a median under 1280): red when every pair of the row has it, else
        # yellow with how many ("low MTU 1200 1/11" on a Kharej IP)
        if r["mtulow"]:
            if r["mtulow"] == len(ps): r["mtulvl"] = 2
            st_.append((1, "low MTU %d" % r["mtu"] + ("" if r["mtulow"] == len(ps) else " %d/%d" % (r["mtulow"], len(ps)))))
        if (r["uloss"] or 0) > 3 and r["uloss"] > (r["loss"] or 0):   # the upload is the problem
            st_.insert(0, (2 if r["uloss"] > 5 else 1, "↑ loss %.0f%%" % r["uloss"]))
        st_ = st_[:2] or [(0, "ok")]
        r["state"] = ", ".join(s for _, s in st_)
        lvl = max(c for c, _ in st_)
        lo = max(r["loss"] or 0, r["uloss"] or 0)   # the worse direction
        if lo > 5 and r["users"]: lvl = 2
        elif lo > 3: lvl = max(lvl, 1)
        r["lvl"], r["col"] = lvl, (G, Y, R)[lvl]
        rows.append(r)
    rows.sort(key=lambda r: (-r["dn"], -r["users"], -r["share"]))
    if rows and not sum(r["share"] for r in rows):
        nl = sum(r["links"] for r in rows)
        for r in rows: r["share"] = 100.0 * r["links"] / nl if nl else 0
    return rows

single = lambda s: s if s and "," not in s else None
ir_rows = agg(lambda i, k: single(i))
kh_rows = agg(lambda i, k: single(k), {r["ip"] for r in ir_rows if r["dead"]})

def short_ip(ip, w):
    if len(ip) <= w: return ip
    if ":" in ip:
        g = [x for x in ip.split(":")]
        head, tail = ":".join(g[:2]), g[-1]
        s = head + "…:" + tail
        if len(s) <= w: return s
    return ip[:w - 1 - 4] + "…" + ip[-4:]

def bar(pct, top, w=10):
    if top <= 0: top = 100
    f = max(0.0, min(1.0, pct / top))
    if UTF:
        e = int(round(f * w * 8))
        if pct > 0 and e == 0: e = 1
        s = "█" * (e // 8) + ("" if e % 8 == 0 else " ▏▎▍▌▋▊▉"[e % 8])
        return s + D + "·" * (w - len(s)) + Z
    n = int(round(f * w))
    if pct > 0 and n == 0: n = 1
    return "#" * n + D + "." * (w - n) + Z

# ---- the totals (header line 2) -------------------------------------------
t = tot or {}
# per path "users" are user STREAMS on both sides (ou180: with mconn a
# connection rides 2+ subs); the top-level "users" is connections on the
# Kharej side and streams on the Iran side (users_kind), whose connections
# are mconn_open
streams = sum(r["users"] for r in ir_rows) or t.get("users", 0)
if st.get("users_kind") == "streams":
    users = st.get("mconn_open") or 0
    utxt = ("%d connections · %d streams" % (users, st.get("users", 0))) if users else "%d streams" % st.get("users", streams)
else:
    users = st.get("users", 0) if "users" in st else streams
    utxt = "%d users" % users
dn = t.get("down_mbit", sum(r["dn"] for r in ir_rows))
up = t.get("up_mbit", sum(r["up"] for r in ir_rows))
lw = [(r["loss"], max(r["dn"], 0.01)) for r in ir_rows if r["loss"] is not None]
oloss = sum(a * w for a, w in lw) / sum(w for _, w in lw) if lw else t.get("loss_down_pct")
live = [r for r in ir_rows if not r["dead"] and (r["links"] or r["users"])]
# degraded: the overall loss, no live IP, a rejected announcement, or red IPs
# carrying over a quarter of the users or the traffic (a few users left on a
# cut IP are the auto doing its job: watching)
redu = sum(r["users"] for r in ir_rows if r["lvl"] == 2); redd = sum(r["dn"] for r in ir_rows if r["lvl"] == 2)
if (oloss or 0) > 5 or not live or st.get("lb_rejected") or redu > 0.25 * max(streams, 1) or redd > 0.25 * max(dn, 0.01):
    word, wc = "degraded", R
elif (oloss or 0) > 3 or any(r["lvl"] for r in ir_rows) or STALE:
    word, wc = "watching", Y
else:
    word, wc = "healthy", G

def health():
    s = "  %s● %s%s   %s   ↓ %s  ↑ %s Mbit/s" % (
        wc, word, Z, utxt, mbit(dn), mbit(up))
    if oloss is not None:
        s += "   loss %.1f%%" % oloss
    print(s)
    if drain:  # l494: a ZDU's draining old process is counted in the rows and totals
        d = drain
        t = "incl. draining old process (pid %d): %d links, %d users, ↓ %s  ↑ %s Mbit/s" % (d.get("pid", 0), d.get("links", 0), d.get("users", 0), mbit(d.get("down_mbit", 0)), mbit(d.get("up_mbit", 0)))
        if d.get("until"):
            t += ", until " + time.strftime("%H:%M", time.localtime(d["until"]))
        print("  " + Y + t + Z)

# ---- the main table --------------------------------------------------------
# columns in five groups — identity | share, links | traffic | quality: loss,
# RTT, MTU | cuts, state — split by a dim rule; units live in the headers
# (cells are bare numbers). Narrow terminals drop RTT, CUTS, UP, MTU, then
# LINKS, in that order; a column nobody has a reading for is left out.
ipw = min(22, max([15] + [len(r["ip"]) for r in ir_rows + kh_rows]))
GROUP = {"ip": 0, "dir": 0, "via": 0, "share": 1, "links": 1, "dn": 2, "up": 2, "users": 2, "loss": 3, "rtt": 3, "mtu": 3, "cuts": 4, "state": 4}
anyr = ir_rows + kh_rows
mtuw = max([4] + [len(mtu_txt(r["mtu"], r["mtulo"], r.get("mtuhi", 0))) for r in anyr])
dirw = max([7] + [len(r["dir"]) for r in anyr])
viaw = max([5] + [len(r["via"]) for r in anyr])
def cols_for(width):
    cs = [("ip", ipw), ("dir", dirw), ("via", viaw), ("share", 15), ("links", 7), ("dn", 7), ("up", 7), ("users", 7),
          ("loss", 6), ("rtt", 6), ("mtu", mtuw), ("cuts", 4), ("state", 12)]
    if view not in ("all", "kharej"):   # the main view: what one looks for first; the rest in [a] and [p]
        cs = [("ip", ipw), ("via", viaw), ("links", max([5] + [len("%d/%d" % (r["links"], r["tgt"])) for r in anyr])), ("dn", 7), ("up", 7), ("loss", 6), ("rtt", 6), ("state", 8)]
    if all(r["rtt"] is None for r in anyr): cs = [c for c in cs if c[0] != "rtt"]
    if all(r["loss"] is None and r["uloss"] is None for r in anyr): cs = [c for c in cs if c[0] != "loss"]
    if all(not r["mtu"] for r in anyr): cs = [c for c in cs if c[0] != "mtu"]
    if CUTS is None: cs = [c for c in cs if c[0] != "cuts"]
    if not HASDIR: cs = [c for c in cs if c[0] not in ("dir", "via")]
    def need(cs):
        g = len({GROUP[k] for k, _ in cs})
        return 4 + sum(w + 1 for _, w in cs) + 2 * (g - 1)
    for drop in ("rtt", "cuts", "up", "mtu", "links"):
        if need(cs) <= width: break
        cs = [c for c in cs if c[0] != drop]
    return cs
COLSET = cols_for(COLS)
SEP = D + ("│" if UTF else "|") + Z
def joincols(parts):
    """the cells of COLSET joined, a rule between groups"""
    out, last = "", None
    for (key, _), c in zip(COLSET, parts):
        if last is not None:
            out += (" " + SEP + " ") if GROUP[key] != last else " "
        out += c; last = GROUP[key]
    return out
def cell(r, key, w, top):
    if key == "ip": return short_ip(r["ip"], w).ljust(w)
    if key == "dir":
        c = r["dir"].ljust(w); k = dir_col(r["dset"], r.get("dl", 0), r["links"])
        return k + c + Z if k else c
    if key == "via":
        c = r["via"].ljust(w); k = via_col(r["vset"], r.get("ul", 0), r["links"])
        return k + c + Z if k else c
    if key == "share": return bar(r["share"], top) + ("%4.0f%%" % r["share"])
    if key == "links":
        c = ("%d/%d" % (r["links"], r["tgt"])).rjust(w)
        nl = r["links"] - r.get("oldl", 0)  # l494: the target is the new process's alone
        off = r["tgt"] > 0 and abs(nl - r["tgt"]) > max(1, round(0.1 * r["tgt"]))
        return (Y + c + Z) if off else c
    if key == "users": return str(r["users"]).rjust(w)
    if key == "dn": return mbit(r["dn"]).rjust(w)
    if key == "up": return mbit(r["up"]).rjust(w)
    if key == "loss":
        # the worse of ↓ and ↑; ↑ marked (an upload problem: Iran → Kharej resends)
        d, u = r["loss"], r["uloss"]
        if d is None and u is None: return "-".rjust(w)
        # ↑ only when it is the worse and at least 1 % (a smaller ↑ resend rate is
        # noise next to ↓; [p] shows both)
        up = u is not None and u >= 1 and (d is None or u > d)
        if d is None and not up: return "-".rjust(w)
        v = u if up else d
        t_ = "%.1f" % v + ("↑" if up else "")
        if r["est"] and not up and len(t_) < w: t_ = "~" + t_
        c = t_.rjust(w)
        return (R + c + Z) if v > 5 else (Y + c + Z) if v > 3 else c
    if key == "rtt": return ("-" if r["rtt"] is None else "%.0f" % r["rtt"]).rjust(w)
    if key == "mtu":
        c = mtu_txt(r["mtu"], r["mtulo"], r.get("mtuhi", 0)).ljust(w)
        return (R + c + Z) if r["mtulvl"] == 2 else (Y + c + Z) if r["mtulvl"] == 1 else c
    if key == "cuts":
        c = ("-" if r["cuts"] is None else str(r["cuts"])).rjust(w)
        return (Y + c + Z) if r["cuts"] else c
    if key == "state":
        c = r["col"] if r["state"] != "ok" else G
        return c + r["state"] + Z
TITLES = {"dir": "DIR", "via": "PROTO", "share": "SHARE %", "links": "LINKS", "users": "STREAMS", "dn": "↓Mbit/s", "up": "↑Mbit/s",
          "loss": "LOSS %", "rtt": "RTT ms", "mtu": "MTU", "cuts": "CUTS", "state": "STATE"}
LEFT = ("ip", "dir", "via", "share", "mtu", "state")
def title_row(label):
    out = []
    for key, w in COLSET:
        t_ = label if key == "ip" else TITLES[key]
        if not UTF and key in ("dn", "up"): t_ = {"dn": "DN Mb/s", "up": "UP Mb/s"}[key]
        out.append(B + (t_.ljust(w) if key in LEFT else t_.rjust(w)) + Z)
    print("    " + joincols(out))
def row(r, top):
    cs = [cell(r, k, w, top) for k, w in COLSET]
    line = "  " + r["col"] + "●" + Z + " " + joincols(cs)
    over = vlen(line) - (COLS - 1)
    if over > 0 and COLSET[-1][0] == "state" and len(r["state"]) > 4:   # the state is last: cut it to fit
        s = r["state"][:max(4, len(r["state"]) - over - 1)] + "…"
        cs[-1] = (r["col"] if r["state"] != "ok" else G) + s + Z
        line = "  " + r["col"] + "●" + Z + " " + joincols(cs)
    print(line)

def main_table():
    shown = [r for r in ir_rows if not (r["dead"] and not r["users"]) and (r["links"] or r["users"] or r["dn"] >= 0.05) or r["blk"]]
    rest = [r for r in ir_rows if r not in shown]
    top = max([r["share"] for r in ir_rows] or [100])   # each table scaled to its largest
    title_row("IRAN IP")
    for r in shown: row(r, top)
    if rest:
        cut = [r for r in rest if r["dead"]]
        idle = [r for r in rest if not r["dead"]]
        what = []
        if cut: what.append("%d cut" % len(cut))
        if idle: what.append("%d without links" % len(idle))
        un = [r for r in cut if r["state"] == "not in use"]
        if un: what[0:1] = (["%d cut" % (len(cut) - len(un))] if len(cut) > len(un) else []) + ["%d not in use" % len(un)]
        ips = [short_ip(r["ip"], ipw) for r in cut + idle]
        ls = [r["loss"] for r in rest if r["loss"] is not None]
        tail = ""
        if ls:
            lo, hi = min(ls), max(ls)
            tail = " — loss %.0f%%" % lo if round(lo) == round(hi) else " — loss %.0f–%.0f%%" % (lo, hi)
        head = "  " + D + "○ " if UTF else "  " + D + "o "
        head += ", ".join(what) + " (no traffic): "
        room = COLS - vlen(head) - len(tail) - 2
        txt = ""
        for n, ip in enumerate(ips):
            add = (" · " if txt else "") + ip
            if len(txt) + len(add) > room:
                txt += " +%d" % (len(ips) - n); break
            txt += add
        print(head + txt + tail + Z)
    if kh_rows and (len(kh_rows) > 1 or len(ir_rows) > 1):
        print()
        title_row("KHAREJ IP")
        ktop = max([r["share"] for r in kh_rows] or [100])
        for r in kh_rows[:3]: row(r, ktop)
        if len(kh_rows) > 3:
            print("  " + D + "  +%d more Kharej IPs: [k]" % (len(kh_rows) - 3) + Z)
    go = {}
    for x in TOU:
        if x.get("udp"): go.setdefault((x.get("proto") or "udp").upper(), [])
        if x.get("udp") and x["udp"] not in go[(x.get("proto") or "udp").upper()]: go[(x.get("proto") or "udp").upper()].append(x["udp"])
    ul = (CFG.get("lb") or {}).get("udp_listen") or {}
    if not go and ul and not iran_side:
        a = ul.get("ip") or ul.get("ip6") or "each path's own address"
        go["UDP"] = ["%s port %s" % (a, ul.get("port") or "of the tunnel")]
        if ul.get("gre"): go["GRE"] = [a]
    if go:
        s = "carriers go to: " + " · ".join("%s %s" % (k, ", ".join(v[:3]) + (" +%d" % (len(v) - 3) if len(v) > 3 else "")) for k, v in sorted(go.items()))
        print("  " + D + (s if len(s) < COLS - 3 else s[:COLS - 4] + "…") + Z)
    if PARKS:
        now = time.time()
        ps = ["%s until %s" % (q["ip"], time.strftime("%H:%M", time.localtime(q.get("until", 0)))) +
              (" (restore failed %d×: hs2 lb unpark)" % q["tries"] if q.get("tries", 0) >= 3 else "")
              for q in PARKS if q.get("until", 0) > now - 3600]
        if ps:
            print("  " + Y + "parked: " + " · ".join(ps) + Z)

# ---- verdicts: at most 2 short lines, deduplicated -------------------------
def verdicts():
    out = []
    # a blocked protocol is the cause, so it is said instead of "replace the IP"
    bl = {}
    for r in ir_rows:
        if r["blk"]:
            p_, at = r["blk"]
            live_ = "on TCP" if r["links"] and not r.get("ul") else "no links" if not r["links"] else "links on " + r["via"]
            bl.setdefault((p_, at // 300, live_, bool(r["cut"])), []).append((r, at))
    for (p_, _, live_, cut_), rs in bl.items():
        ls = [r["loss"] for r, _ in rs if r["loss"] is not None]
        lt = "" if not ls or live_ != "on TCP" else " (%.0f%% loss)" % ls[0] if round(min(ls)) == round(max(ls)) else " (%.0f–%.0f%% loss)" % (min(ls), max(ls))
        at = min([a for _, a in rs if a] or [0])
        txt = p_ + " blocked" + (" since " + hm(at) if at else "") + ", " + live_ + lt + (", parked" if cut_ else "")
        out.append((R if cut_ else Y, "%s: %s" % (rs[0][0]["ip"], txt) if len(rs) == 1 else "%d IPs: %s: %s" % (len(rs), txt, " · ".join(short_ip(r["ip"], 18) for r, _ in rs))))
    nblk = len(out); why_known = {r["ip"] for r in ir_rows if r["blk"]}
    if st.get("lb_rejected"):
        out.append((R, "The other server's announcement was rejected: " + st["lb_rejected"]))
    vs = list(dict.fromkeys((st.get("lb_verdicts") or []) + (rep.get("verdicts") or [])))
    grp, other = {}, []
    for v in vs:
        m = re.match(r"(\w+) IP (\S+) lossy on every (\w+) IP", v)
        if m:
            if m.group(2) not in why_known: grp.setdefault((m.group(1).capitalize(), m.group(3).capitalize()), []).append(m.group(2))
        else:
            other.append(v)
    byip = {r["ip"]: r for r in ir_rows + kh_rows}
    for (a, b), ips in grp.items():
        ips = list(dict.fromkeys(ips))
        ls = [byip[i]["loss"] for i in ips if i in byip and byip[i]["loss"] is not None]
        lt = ""
        if ls:
            lo, hi = min(ls), max(ls)
            lt = " (%.0f%%)" % lo if round(lo) == round(hi) else " (%.0f–%.0f%%)" % (lo, hi)
        if len(ips) == 1:
            out.append((R, "%s IP %s lossy on every %s IP%s: the IP, not the paths — replace it" % (a, ips[0], b, lt)))
        elif len(ips) >= 3 and len(ips) * 2 > len(ir_rows if a == "Iran" else kh_rows):
            # most of them at once: what they share, not each address
            out.append((R, "%d of %d %s IPs lossy at once%s: the route between the two countries, not these IPs — no need to replace them" % (
                len(ips), len(ir_rows if a == "Iran" else kh_rows), a, lt)))
        else:
            out.append((R, "%d %s IPs lossy on every %s IP%s: the IPs, not the paths — replace them" % (len(ips), a, b, lt)))
    for v in other: out.append((Y, v))
    if not out: return
    print()
    top = max(2, min(nblk, 3))
    for n_, (c, v) in enumerate(out[:top]):
        s = "→ " + v
        if n_ < nblk:   # the whole sentence, over as many lines as it needs
            cur = ""
            for w_ in s.split(" "):
                if cur and len(cur) + 1 + len(w_) > COLS - 4: print("  " + c + cur + Z); cur = "  " + w_
                else: cur += (" " if cur else "") + w_
            s = cur
        elif len(s) > COLS - 4: s = s[:COLS - 5] + "…"
        print("  " + c + s + Z)
    if len(out) > top:
        print("  " + D + "  +%d more: [h]" % (len(out) - top) + Z)

# ---- details on demand: the full per-path table (p) ------------------------
def size(mb):
    if mb >= 1e6: return "%.1fT" % (mb / 1e6)
    if mb >= 1e3: return "%.1fG" % (mb / 1e3)
    return "%.0fM" % mb
def ploss(p, up=True):
    d, u = p.get("loss_down_pct"), p.get("loss_up_pct")
    if not up: u = None
    if d is None and u is None: return "-", False
    f = lambda v: "-" if v is None else ("%.1f" % v)
    mark = "~" if p.get("loss_down_src") == "receiver" else ""
    return mark + f(d) + ("/" + f(u) if up else ""), (d or 0) > 5 or (u or 0) > 5
def prtt(p):
    if not p.get("rtt_p50_ms"): return "-"
    return "%.0f/%.0f" % (p["rtt_p50_ms"], p.get("rtt_p99_ms", 0))
def pstate(p):
    s, col = [], ""
    stt = p.get("state", "ok")
    if stt == "cooling":
        s.append("cooled %ds" % p.get("cooled_s", 0)); col = R
    elif stt == "no-peer":
        s.append("cooled, other server lacks lb"); col = R
    elif stt == "probing":
        s.append("probing"); col = Y
    elif stt == "draining" and p.get("old_only"):
        s.append("old process only, draining"); col = Y
    elif stt == "draining":
        s.append("removed, draining"); col = Y
    why = p.get("auto_reason", "")
    if why and why != "ok":
        s.append(why); col = R if why.startswith("cut") else (col or Y)
    for k in ("degraded", "draining", "suspect"):
        if p.get(k):
            s.append("%s %d" % (k, p[k])); col = col or Y
    if p.get("fails"):
        s.append("%d failed dial%s" % (p["fails"], "" if p["fails"] == 1 else "s")); col = col or Y
    if p.get("primary"):
        s.append("primary")
    if not s or s == ["primary"]:
        s.insert(0, "ok"); col = col or G
    return ", ".join(s), col
def paths_view():
    nlinks = sum(p.get("links", 0) for p in paths)
    # LOSS U only when some path has it (the exit has no up reading)
    up = any(p.get("loss_up_pct") is not None for p in paths)
    def pmt(p):
        m = pmtu(p)
        if not m: return "-", 0
        med, lo, lvl, du = m
        ld = [x.get("last_drop_s") for x in (p.get("pmtu_down"), p.get("pmtu_up")) if x and x.get("pmtu_drops") and x.get("last_drop_s", 10**9) < 600]
        return du + (" (min %d)" % lo if lo else "") + (" drop %ds ago" % min(ld) if ld else ""), lvl
    mw = max([9] + [len(pmt(p)[0]) for p in paths])
    W = (15, 15, 7 if auto else 5, 8, 4, 5, 4, 7, 7, 7, 11 if up else 8, 8, mw, 4, 11, max([7] + [len(dir_txt(p.get("dir"), p.get("direct_links", 0), p.get("links", 0))) for p in paths]),
         max([5] + [len(via_txt(p.get("via"), p.get("udp_links", 0), p.get("links", 0), p.get("gre_links", 0))) for p in paths]))
    def cells_of(p, total):
        links, target = p.get("links", 0), p.get("target", 0)
        lo, hi = ("total", "") if total else (p.get("local", ""), p.get("remote", ""))
        if len(lo) > 15: lo = short_ip(lo, 15)
        if len(hi) > 15: hi = hi[:14] + "…" if "," in hi else short_ip(hi, 15)
        share = p.get("eff_pct") or p.get("share_pct", 0)
        now = ("%.0f" % (100.0 * links / nlinks)) if (nlinks and not total) else ""
        l, lbad = ploss(p, up)
        f, n = p.get("auto_factor"), p.get("new_pct")
        sh = ("%.0f/%.0f" % (p.get("share_pct", 0), share)) if auto and not total else "%.0f" % share
        return [lo, hi, sh, "%d/%d" % (links, target), now,
                "" if total else ("%.2f" % f if f else "-"),
                "" if total else ("-" if n is None else "%.0f" % n), str(p.get("users", 0)),
                mbit(p.get("down_mbit", 0)), mbit(p.get("up_mbit", 0)), l, prtt(p),
                "" if total else pmt(p)[0],
                "" if total else ("-" if cuts_of(p.get("local", ""), p.get("remote", "")) is None
                                  else str(cuts_of(p.get("local", ""), p.get("remote", "")))),
                size(p.get("down_mb", 0)) + "/" + size(p.get("up_mb", 0)),
                "" if total else dir_txt(p.get("dir"), p.get("direct_links", 0), p.get("links", 0)),
                "" if total else via_txt(p.get("via"), p.get("udp_links", 0), p.get("links", 0), p.get("gre_links", 0))], lbad
    # AUTO and NEW only when some path has them; MTU / CUTS only with readings
    drop = {i for i, key in ((5, "auto_factor"), (6, "new_pct")) if all(p.get(key) is None for p in paths)}
    if all(pmtu(p) is None for p in paths): drop.add(12)
    if CUTS is None: drop.add(13)
    if not HASDIR: drop |= {15, 16}
    ORDER = [0, 1, 15, 16] + list(range(2, 15))
    J = lambda cells, start=0: " ".join(cells[i] for i in ORDER if i >= start and i not in drop)
    def pad(cells):
        return [c.ljust(W[i]) if i < 2 or i in (12, 15, 16) else c.rjust(W[i]) for i, c in enumerate(cells)]
    print("  " + B + J(pad(["THIS SERVER", "OTHER SERVER", "SHARE", "LINKS", "NOW", "AUTO", "NEW", "STREAMS", "DOWN", "UP", "LOSS D/U" if up else "LOSS D", "RTT ms", "MTU D/U", "CUTS", "TOTAL D/U", "DIR", "PROTO"])) + "  STATE" + Z)
    print("  " + D + J(pad(["", "", "set/eff %" if auto else "set %", "live/tgt", "%", "factor", "conns %", "", "Mbit/s", "Mbit/s", "%", "p50/p99", "median", "24h", (time.strftime("%m-%d %H:%M", time.localtime(since)) if since else "bytes"), "set%snow" % ARW, ""])) + Z)
    for p in paths:
        c, lbad = cells_of(p, False)
        c = pad(c)
        links, target, share = p.get("links", 0) - p.get("old_links", 0), p.get("target", 0), p.get("share_pct", 0)
        if (target > 0 and abs(links - target) > max(1, round(0.1 * target))) or (target == 0 and links > 0 and share > 0):
            c[3], c[4] = Y + c[3], c[4] + Z
        f = p.get("auto_factor")
        if f and f < 0.5: c[5] = R + c[5] + Z
        if lbad: c[10] = R + c[10] + Z
        ml = pmt(p)[1]
        if ml: c[12] = (R if ml == 2 else Y) + c[12] + Z
        k = dir_col(p.get("dir"), p.get("direct_links", 0), p.get("links", 0))
        if k: c[15] = k + c[15] + Z
        k = via_col(p.get("via"), p.get("udp_links", 0), p.get("links", 0))
        if k: c[16] = k + c[16] + Z
        if c[13].strip() not in ("", "-", "0"): c[13] = Y + c[13] + Z
        s, sc = pstate(p)
        print("  " + J(c) + "  " + sc + s + Z)
    if tot:
        c, lbad = cells_of(tot, True)
        c = pad(c)
        if lbad: c[10] = R + c[10] + Z
        extra = ["%s %d" % (k, tot[k]) for k in ("degraded", "draining", "suspect") if tot.get(k)]
        print("  " + D + "─" * sum(w + 1 for i, w in enumerate(W) if i not in drop) + Z)
        print("  " + B + c[0] + Z + " " + J(c, 1) + "  " + ", ".join(extra))
    print()
    # the legend names only the columns shown
    l1 = ["SHARE = " + ("set/effective" if auto else "set") + " share", "LINKS = live/target", "NOW = its actual share of the links"]
    if 5 not in drop: l1.append("AUTO = quality factor (1 = full)")
    l2 = ["NEW = share of new connections placed here"] if 6 not in drop else []
    l2.append(("LOSS D/U" if up else "LOSS D") + " = data resent by the sender" +
              (" (~ = this server's estimate)" if any(p.get("loss_down_src") == "receiver" for p in paths) else ""))
    l3 = ["MTU = path MTU median down/up (min = lowest link, red under 1280)"] if 12 not in drop else []
    if 13 not in drop: l3.append("CUTS = auto cuts in 24 h")
    l3.append("TOTAL = " + (("since " + time.strftime("%Y-%m-%d %H:%M", time.localtime(since)) + " (last cold start; kept across zero-downtime upgrades)") if since else "since start"))
    print("  " + D + " · ".join(l1) + Z)
    print("  " + D + " · ".join(l2) + Z)
    print("  " + D + " · ".join(l3) + Z)
    if HASDIR: print("  " + D + "DIR = who opens the connection: reverse = Kharej, direct = Iran, auto = chosen by itself (set%snow; n/m = links turned so far)" % ARW + Z)
    if HASDIR: print("  " + D + "PROTO = TCP, or UDP / GRE: the same encrypted TCP inside UDP or GRE (n/m = links in it, the rest are TCP spares; auto%snow = chosen by itself; TCP+UDP = a Kharej IP whose Iran IPs differ, MTU low-high then)" % ARW + Z)
    if side == "listen":
        print("  " + D + "Rows are the addresses this server is reached on; " +
              ("targets and shares as the Kharej server reports them." if rep else "targets split the live links by its shares.") + Z)

# ---- the matrix (m) and the full Kharej-IP table (k) -----------------------
cellm, ips_i, ips_k = {}, [], []
for p in pairs:
    i, k = ik(p)
    if not i or not k or "," in k or "," in i: continue
    if i not in ips_i: ips_i.append(i)
    if k not in ips_k: ips_k.append(k)
    cellm[(i, k)] = p
def matrix_view():
    if not ips_k:
        print("  (no per-pair readings: the matrix needs this hs2 to report each Iran IP x Kharej IP pair)")
        return
    order = [r["ip"] for r in ir_rows if r["ip"] in ips_i]
    cw = 13
    print("  " + B + "%-22s " % "LOSS ↓ · AUTO" + " ".join(short_ip(k, cw).rjust(cw) for k in ips_k) + Z)
    print("  " + D + "%-22s " % "Iran \\ Kharej" + Z)
    bad = lambda p: p is not None and (sloss(p, *ik(p))[0] or 0) > 3
    for i in order:
        cs = []
        for k in ips_k:
            p = cellm.get((i, k))
            if p is None:
                cs.append(D + "-".rjust(cw) + Z); continue
            lo, f = sloss(p, i, k)[0], p.get("auto_factor")
            t_ = ("-" if lo is None else "%.1f" % lo) + ("·%.2f" % f if f else "")
            col = R if (lo or 0) > 5 or (f and f < 0.5) else (Y if (lo or 0) > 3 or (f and f < 0.9) else G)
            cs.append(col + t_.rjust(cw) + Z)
        print("  %-22s " % short_ip(i, 22) + " ".join(cs))
    allp = list(cellm.values())
    if allp and not all(bad(p) for p in allp):
        for name, ips, other, get in (("Iran", order, ips_k, lambda a, b: cellm.get((a, b))),
                                      ("Kharej", ips_k, order, lambda a, b: cellm.get((b, a)))):
            lossy = [a for a in ips if len([get(a, b) for b in other if get(a, b)]) >= 2 and
                     all(bad(get(a, b)) for b in other if get(a, b))]
            if lossy:
                print("  %s→ %s IP%s lossy (over 3%%) on every other-side IP: %s%s" % (
                    R, name, "s" if len(lossy) > 1 else "", ", ".join(short_ip(x, 22) for x in lossy), Z))
    print()
    print("  " + D + "each cell: the sender's ↓ loss % · the auto quality factor (1 = full share, cut 0.05–0.1)" + Z)

def kharej_view():
    if not kh_rows:
        print("  (no per-Kharej-IP readings yet)")
        return
    top = max([r["share"] for r in kh_rows] or [100])
    title_row("KHAREJ IP")
    for r in kh_rows: row(r, top)
    print()
    print("  " + D + "each Kharej IP over every Iran IP it pairs with" + Z)

def legend():
    print()
    print("  " + D + "● green ok · yellow: loss over 3%, lowered, recovering, probing · red: cut, cooled or loss over 5%" + Z)
    print("  " + D + "SHARE = " + ("effective share of the links (auto: after the quality factor)" if auto else "set share of the links") + "; bar relative to the largest" + Z)
    print("  " + D + "↓ = Kharej to Iran, ↑ = Iran to Kharej, Mbit/s over the last 10 s · RTT ms = p50 over its links" + Z)
    print("  " + D + "LOSS % = data its sender resent, the worse of ↓ and ↑ (N↑ = the ↑ upload, when worse and 1 % or more; ~ = this server's estimate; [p] shows both)" + Z)
    print("  " + D + "cut N% = auto took it out at N% loss and keeps probing it · cut a/b = a of its b paths cut" + Z)
    print("  " + D + "STREAMS = user streams on its links (a connection rides 2+) · LINKS = live/target · CUTS = auto cuts in the last 24 h" + Z)
    print("  " + D + "MTU = path MTU median, the lower direction (min = its lowest link) · red under 1280, yellow a link under 1280 or a drop in 10 min" + Z)
    if HASDIR: print("  " + D + "DIR = who opens the connection: reverse = Kharej, direct = Iran, auto = chosen by itself (set%snow; n/m = links turned so far)" % ARW + Z)
    if HASDIR: print("  " + D + "PROTO = TCP, or UDP / GRE: the same encrypted TCP inside UDP or GRE (n/m = links in it, the rest are TCP spares; auto%snow = chosen by itself; TCP+UDP = a Kharej IP whose Iran IPs differ, MTU low-high then)" % ARW + Z)
    more = []
    src = {"advert": "the other server's announcement", "local": "this config",
           "announces": "this config (announced to the other server)"}.get(st.get("lb_source", ""), "")
    if src: more.append("Addresses: from " + src)
    if st.get("lb_loaded_at"):
        more.append("last load " + time.strftime("%Y-%m-%d %H:%M:%S", time.localtime(st["lb_loaded_at"])) + " (" + ago(st["lb_loaded_at"]) + ")")
    if st.get("dir"): more.append("tunnel " + st["dir"])
    if st.get("lb_mode_from") == "peer": more.append("mode as the dialing side reports it")
    if more: print("  " + D + " · ".join(more) + Z)
    vs = list(dict.fromkeys((st.get("lb_verdicts") or []) + (rep.get("verdicts") or [])))
    for v in vs: print("  " + D + "verdict: " + v + Z)
    if st.get("lb_note"): print("  " + D + "note: " + st["lb_note"] + Z)

header()
health()
print()
if view == "paths": paths_view()
elif view == "matrix": matrix_view()
elif view == "kharej": kharej_view()
else:
    main_table()
    verdicts()
    if view == "help": legend()
keys = [("p", "paths", "paths"), ("m", "matrix", "matrix"), ("k", "kharej", "Kharej IPs"), ("h", "help", "help")]
if COLS >= 96 or view == "all": keys.insert(0, ("a", "all", "all columns"))
foot = "  ".join(("%s[%s] %s%s" % (B, k, n, Z + D)) if v == view else "[%s] %s" % (k, n) for k, v, n in keys)
print()
print("  " + D + foot + "  [Enter] back" + Z + "  " + B + ("[e] protocol, direction" if COLS >= 96 else "[e] set") + Z)
PY
}

# ---- the small drawing kit of the classic screens ---------------------------
# A head line, a dim rule, groups of keys and one status mark, all through say
# (so NO_COLOR and a non-UTF-8 terminal are handled in one place). Nothing is
# wider than the terminal: 80 columns is enough for every screen.
ui_cols(){
  local c="${COLUMNS:-}"
  case "$c" in ''|*[!0-9]*) c=$(stty size </dev/tty 2>/dev/null | cut -d' ' -f2) || true ;; esac
  case "$c" in ''|*[!0-9]*) c=80 ;; esac
  [ "$c" -ge 60 ] || c=60
  [ "$c" -le 200 ] || c=200
  echo "$c"
}
# ui_fold: long lines of stdin broken between words, the rest under the value.
ui_fold(){
  local w l v out word n
  w=$(ui_cols)
  while IFS= read -r l || [ -n "$l" ]; do
    v=$(printf '%s' "$l" | sed 's/\x1b\[[0-9;]*m//g')
    if [ "${#v}" -lt "$w" ]; then printf '%s\n' "$l"; continue; fi
    out=""; n=0
    while [ -n "$l" ]; do
      word=${l%% *}; if [ "$word" = "$l" ]; then l=""; else l=${l#* }; word="$word "; fi
      v=$(printf '%s' "$word" | sed 's/\x1b\[[0-9;]*m//g')
      if [ $((n + ${#v})) -gt "$w" ] && [ "$n" -gt 14 ]; then printf '%s\n' "${out% }"; out="              "; n=14; fi
      out="$out$word"; n=$((n + ${#v}))
    done
    printf '%s\n' "$out"
  done
}
ui_rule(){ local w l; w=$(ui_cols); [ "$w" -le 100 ] || w=100; printf -v l '%*s' $((w - 4)) ''; say "  ${C_D}${l// /─}${C_0}"; }
ui_head(){ # title [right-hand text]
  local w pad t="$1" r="${2:-}"
  w=$(ui_cols); [ "$w" -le 100 ] || w=100
  pad=$((w - 4 - ${#t} - ${#r})); [ "$pad" -ge 2 ] || pad=2
  echo >&2; say "  ${C_B}$t${C_0}$(printf '%*s' "$pad" '')${C_D}$r${C_0}"; ui_rule
}
ui_group(){ say "  ${C_B}$1${C_0}"; }
ui_key(){ # key text [dim note]; a key with its text, one per line
  say "   $(printf '%3s' "$1")  $2${3:+  ${C_D}$3${C_0}}"
}
ui_pair(){ # key text key text: two keys on a line
  say "   $(printf '%3s  %-32s %3s  %s' "$1" "$2" "${3:-}" "${4:-}")"
}

# ---- Paths: direction and protocol of each address (key e in the live view
# and in both load-balancing screens; p in the tunnel's menu) -----------------
# lb_py MODE CFG STATUS [IP]: everything these screens know, read from the
# config and the running tunnel's status file, never guessed:
#   table   the numbered table, a line for every path with a problem
#   ips     the addresses, in the table's order
#   detail  one address: the three ways with what was measured
#   probe   the same as key=value lines, for the steps of a change
#   home    "links|users|down|up|paths ok|paths" for the first screen
# A dash means not measured; it is never shown as 0%.
lb_py(){
  LB_COLS=$(ui_cols) LB_UTF=$([ -n "$UI_ASCII" ] || echo 1) LB_PARK="${HS2_PARK_DIR:-/var/lib/hs2}/lb-park-${LB_UNIT:-hs2}.json" \
  C_R="$C_R" C_Y="$C_Y" C_G="$C_G" C_B="$C_B" C_D="$C_D" C_0="$C_0" python3 - "$@" <<'PY'
import ipaddress, json, os, re, sys, time
mode, cfgf, stf = sys.argv[1:4]
want = sys.argv[4] if len(sys.argv) > 4 else ""
R, Y, G, B, D, Z = (os.environ.get(k, "") for k in ("C_R", "C_Y", "C_G", "C_B", "C_D", "C_0"))
UTF, COLS = bool(os.environ.get("LB_UTF")), int(os.environ.get("LB_COLS") or 80)
ASCII = str.maketrans({"·": "|", "→": ">", "—": "-", "–": "-", "…": "~", "●": "*", "○": "o", "↓": "dn ", "↑": "up ", "─": "-"})
def out(s):
    s = re.sub(r"hs2://\S+", "hs2://(hidden)", s)
    print(s if UTF else s.translate(ASCII).encode("ascii", "replace").decode())
def load(f):
    try: return json.load(open(f))
    except Exception: return {}
cfg, st = load(cfgf), load(stf)
lb = cfg.get("lb") or {}
now = time.time()
age = now - st["updated"] if st.get("updated") else None
fresh = age is not None and age <= 7
if not fresh: st = {}
iran = cfg.get("mode") == "dial"
paths, pairs, tou = st.get("lb_paths") or [], st.get("lb_pairs") or [], st.get("lb_tou") or []
note, dirs, rep = st.get("lb_tou_note") or "", st.get("lb_dirs") or {}, st.get("lb_report") or {}
def norm(ip):
    try: return str(ipaddress.ip_address(ip.strip("[]")))
    except ValueError: return ip
def hm(t):
    a, b = time.localtime(t), time.localtime(now)
    return time.strftime("%H:%M" if a[:3] == b[:3] else "%m-%d %H:%M", a)
parks = {}
try:
    for q in json.load(open(os.environ["LB_PARK"])):
        if q.get("ip"): parks[norm(q["ip"])] = q.get("until", 0)
except Exception: pass
# the rows: the Iran addresses. On the Iran server its own list; on Kharej the
# ones its paths go to (the list of Iran may not be known there)
if iran:
    rows = [(x.get("ip", ""), x.get("dir") or "reverse", x.get("via") or "tcp") for x in lb.get("iran") or []]
else:
    rows, seen = [], set()
    for p in paths + pairs:
        for ip in (p.get("remote") or "").split(","):
            ip = norm(ip.strip())
            if ip and ip != "*" and ip not in seen:
                seen.add(ip); rows.append((ip, p.get("dir") or "", p.get("via") or ""))
mine, theirs = ("local", "remote") if iran else ("remote", "local")
listed = {norm(r[0]) for r in rows}
def is_mine(ip, a):
    a = norm(a)
    return a == norm(ip) or ip.startswith("auto6") and ":" in a and a not in listed
num = lambda x: x if isinstance(x, (int, float)) and not isinstance(x, bool) else None
def first(path): return path.split(" > ")[0 if iran else -1].strip()

def look(ip, dset, vset):
    m = {"ip": ip, "dset": dset, "vset": vset}
    ps = [p for p in paths if is_mine(ip, p.get(mine, ""))] or [p for p in pairs if is_mine(ip, p.get(mine, ""))]
    s = lambda k: sum(p.get(k, 0) or 0 for p in ps)
    m["seen"], m["links"], m["target"], m["direct"], m["inc"], m["gre"], m["users"] = bool(ps), s("links"), s("target"), s("direct_links"), s("udp_links"), s("gre_links"), s("users")
    if vset == "gre" and not m["gre"]: m["gre"] = m["inc"]
    m["udp"], m["tcp"] = max(0, m["inc"] - m["gre"]), max(0, m["links"] - m["inc"])
    m["runvia"] = next((p["via"] for p in ps if p.get("via")), ""); m["rundir"] = next((p["dir"] for p in ps if p.get("dir")), "")
    # --- the two carriers, as the running tunnel reports them
    for proto in ("udp", "gre"):
        ts = [t for t in tou if is_mine(ip, first(t.get("path", ""))) and (t.get("proto") or "udp") == proto]
        c = {"n": len(ts), "state": "", "loss": None, "rtt": None, "to": "", "since": 0, "why": "", "clock": 0, "up": 0}
        if ts:
            ups = [t for t in ts if t.get("state") == "up"]
            c["up"] = len(ups)
            b = ups[0] if ups else ts[0]
            c["state"] = b.get("state", ""); c["to"] = b.get("udp", ""); c["clock"] = b.get("clock_off_s", 0)
            if ups:
                c["loss"], c["rtt"] = max(num(t.get("udp_loss_pct")) or 0.0 for t in ups), max(num(t.get("rtt_ms")) or 0.0 for t in ups)
            for t in ts:
                c["now"] = t.get("now") or ""
                # the time of the block: only when the last change is the block itself
                if t.get("state") in ("down", "connecting") and t.get("at") and re.match(r"(?i)%s does not get through" % proto, t.get("why") or ""):
                    c["since"] = max(c["since"], t["at"])
                if t.get("why"): c["why"], c["at"] = t["why"], t.get("at") or 0
        m["c" + proto] = c
    # --- plain TCP: of links on plain TCP only. A path inside a carrier has a
    # TCP figure only when hs2 measures one beside it (tcp_loss_pct).
    m["tcploss"], m["tcpest"] = None, False
    xs = [num(float(t["tcp_loss_pct"])) for t in tou if is_mine(ip, first(t.get("path", ""))) and re.match(r"^\d+(\.\d+)?$", str(t.get("tcp_loss_pct") or ""))]
    if xs: m["tcploss"] = max(xs)
    elif ps and m["inc"] == 0:
        ds = [(num(p.get("loss_down_pct")), p.get("loss_down_src") == "receiver") for p in ps]
        rs = [num(q.get("loss_pct")) for q in rep.get("paths") or [] if is_mine(ip, q.get("remote", "")) or is_mine(ip, q.get("local", ""))]
        sure = [v for v, e in ds if v is not None and not e] + [v for v in rs if v is not None] + [v for v in (num(p.get("loss_up_pct")) for p in ps) if v is not None]
        est = [v for v, e in ds if v is not None and e]
        cut = [float(x.group(1)) for x in (re.search(r"loss (\d+(?:\.\d+)?)%", p.get("auto_reason") or "") for p in ps) if x]
        if sure or cut: m["tcploss"] = max(sure + cut)
        elif est: m["tcploss"], m["tcpest"] = max(est), True
    m["cut"] = bool(ps) and all((p.get("auto_reason") or "").startswith("cut") for p in ps)
    m["reason"] = next((p["auto_reason"] for p in ps if p.get("auto_reason") not in (None, "", "ok")), "")
    m["pstate"] = next((p["state"] for p in ps if p.get("state") not in (None, "", "ok")), "")
    m["cooled"] = max([p.get("cooled_s", 0) or 0 for p in ps] or [0])
    m["park"] = parks.get(norm(ip), 0)
    m["dirtext"] = next((v for k, v in dirs.items() if any(is_mine(ip, a) for a in k.split(">"))), "")
    # --- set -> now
    n, i = m["links"], m["inc"]
    w = "GRE" if m["gre"] and not m["udp"] else "UDP" if m["udp"] and not m["gre"] else "UDP+GRE" if i else ""
    V = {"tcp": "TCP", "udp": "UDP", "gre": "GRE", "auto": "auto"}.get(vset, vset or "?")
    runs = "" if not n else "TCP" if not i else w if i == n else "%s %d/%d" % (w, i, n)
    m["now"] = runs
    if not runs: m["proto"] = V
    elif runs == V: m["proto"] = V
    elif vset in ("udp", "gre") and runs == "TCP": m["proto"] = V + " → TCP (backup)"
    elif w == V: m["proto"] = "%s (%d/%d)" % (V, i, n)
    else: m["proto"] = V + " → " + runs
    d = m["direct"]; live = "" if not n else "reverse" if not d else "direct" if d == n else "direct %d/%d" % (d, n)
    m["dnow"] = live
    m["dirc"] = (dset or live or "?") if not live or live == dset or not dset else "%s → %s" % (dset, live)
    # --- state: 0 ok, 1 watch, 2 bad
    lv, s = 0, "ok"
    probs = []
    for proto, c in (("udp", m["cudp"]), ("gre", m["cgre"])):
        if vset not in (proto, "auto") or not c["n"] or c["state"] == "up": continue
        P = proto.upper()
        t = {"down": P + " blocked", "connecting": P + ": no answer from Kharej yet", "no-service": P + ": its service does not run here",
             "mtu": P + ": large packets do not pass", "clock": P + " refused: the servers' clocks differ by %d s" % abs(c["clock"])}.get(c["state"], P + ": " + c["state"])
        if c["since"]: t = P + " blocked since " + hm(c["since"])
        probs.append(t)
    m["probs"] = probs
    bad = (m["tcploss"] or 0) if m["tcp"] else 0
    if not fresh: lv, s = 1, "no live data"
    elif m["park"] > now: lv, s = 1, "parked until " + hm(m["park"])
    elif not ps: lv, s = 2, "not in use"
    elif m["cut"]: lv, s = 2, "parked" if probs else "cut by auto"
    elif m["pstate"] == "cooling": lv, s = 2, "cooling %ds" % m["cooled"]
    elif m["pstate"] in ("no-peer", "probing", "draining"): lv, s = 1, m["pstate"]
    elif not n: lv, s = 2, "no links"
    elif vset in ("udp", "gre") and not i: lv, s = 1, "on TCP"
    elif bad > 5: lv, s = 2, "loss %.0f%%" % bad
    elif bad > 3: lv, s = 1, "loss %.0f%%" % bad
    elif m["target"] and n < m["target"] / 2: lv, s = 1, "few links"
    m["lv"], m["state"] = lv, s
    return m
ms = [look(*r) for r in rows]

def tcell(m):
    v = m["tcploss"]
    return "–" if v is None else ("~" if m["tcpest"] else "") + ("%.0f%%" % v if v >= 10 else "%.1f%%" % v)
def ccell(c):
    if not c["n"]: return "–"
    if c["state"] == "up": return "%.1f%%" % c["loss"] + ("" if c["up"] == c["n"] else " %d/%d" % (c["up"], c["n"]))
    return {"down": "blocked", "connecting": "no reply", "no-service": "stopped", "mtu": "mtu", "clock": "clock"}.get(c["state"], c["state"] or "–")
# --- what Kharej offers, as far as this side can know it
def offers():
    o = {"udp": "", "gre": "", "to": []}
    if not iran:
        u = lb.get("udp_listen") or {}
        o["udp"], o["gre"] = ("on" if u else "off"), ("on" if u.get("gre") else "off")
        if u: o["to"] = [(u.get("ip") or u.get("ip6") or "each path's own address") + ":%s" % (u.get("port") or "")]
        return o
    for t in tou:
        o[t.get("proto") or "udp"] = o["udp"] = "on"      # Kharej offers GRE only beside its UDP port
        if t.get("udp") and t["udp"] not in o["to"]: o["to"].append(t["udp"])
    if "no UDP port open" in note: o["udp"] = o["gre"] = "off"
    # "does not take GRE ... or still ends the links of the former carrier":
    # the second is a path that still has its other carrier, so not a no
    x = re.match(r"(.*?): the Kharej server does not take GRE", note)
    if x and not o["gre"]:
        ips = [norm(i.strip()) for i in x.group(1).split(",")]
        if not any(norm(first(t.get("path", ""))) in ips for t in tou): o["gre"] = "off"
    return o
of = offers()
def offtext():
    w = lambda v: v or "not known"
    if of["udp"] == of["gre"] == "": return "Kharej carriers: not known until one is used"
    return "Kharej: GRE %s · UDP %s" % (w(of["gre"]), w(of["udp"]))

vlen = lambda s: len(re.sub(r"\033\[[0-9;]*m", "", s))
def shortip(ip, w):
    if len(ip) <= w: return ip
    g = ip.split(":")
    return (":".join(g[:2]) + "…:" + g[-1])[:w] if ":" in ip else ip[:w - 1] + "…"
def wrap(s, ind, first_ind=None):
    w, cur, lines = COLS - 1, first_ind if first_ind is not None else ind, []
    empty = True
    for word in s.split(" "):
        if not empty and len(cur) + 1 + len(word) > w: lines.append(cur); cur = ind + word
        else: cur += ("" if empty else " ") + word
        empty = False
    return lines + [cur]

if mode == "ips":
    for m in ms: print(m["ip"])
elif mode == "home":
    t = st.get("lb_total") or {}
    print("|".join(str(x) for x in (st.get("links", ""), st.get("mconn_open") if st.get("users_kind") == "streams" and st.get("mconn_open") else st.get("users", ""),
                                    t.get("down_mbit", ""), t.get("up_mbit", ""), sum(m["lv"] == 0 for m in ms) if fresh and lb.get("enabled") else "", len(ms) if fresh and lb.get("enabled") else "")))
elif mode == "table":
    title = "PATHS · " + want
    pad = max(2, min(COLS, 120) - 4 - len(title) - len(offtext()))
    out("  " + B + title + Z + " " * pad + D + offtext() + Z)
    compact = [False]
    def cells(m):
        pr, di = m["proto"], m["dirc"]
        if compact[0]: pr, di = pr.replace(" (backup)", "").replace(" → ", "→"), di.replace(" → ", "→")
        return {"ip": shortip(m["ip"], 18 if compact[0] else 39), "dir": di, "proto": pr, "tcp": tcell(m), "udp": ccell(m["cudp"]), "gre": ccell(m["cgre"]),
                "links": "%d/%d" % (m["links"], m["target"]) if m["seen"] else "–", "state": m["state"]}
    T = {"ip": "IRAN IP", "dir": "DIRECTION", "proto": "PROTOCOL", "tcp": "TCP", "udp": "UDP", "gre": "GRE", "links": "LINKS", "state": "STATE"}
    cols = list(T)
    def widths(): return {k: max([len(T[k])] + [len(cells(m)[k]) for m in ms]) for k in cols}
    def need(): w = widths(); return 5 + sum(w[k] + 2 for k in cols) + 2
    same = {m["dirc"] for m in ms}
    dropped = ""
    for step in ("compact", "dir", "state", "links", "stop"):
        if need() < COLS: break
        if step == "compact": compact[0] = True
        elif step == "dir" and len(same) == 1: cols.remove("dir"); dropped = same.copy().pop()
        elif step == "state": cols.remove("state")      # the dot stays; the lines below say why
        elif step == "links": cols.remove("links")
    w = widths()
    right = ("tcp", "udp", "gre", "links")
    J = lambda c: "  ".join(c[k].rjust(w[k]) if k in right else c[k].ljust(w[k]) for k in cols if k != "state")
    out("    #  " + B + J(T) + ("    STATE" if "state" in cols else "") + Z)
    for n, m in enumerate(ms, 1):
        c, k = cells(m), (G, Y, R)[m["lv"]]
        line = J(c)
        if m["inc"] and m["seen"] or m["vset"] == "tcp": pass
        out("  %3d  " % n + line + "  " + k + ("●" if m["lv"] < 2 else "○") + Z + (" " + k + c["state"] + Z if "state" in cols else ""))
    if dropped: out("  " + D + "direction of every path: " + dropped + Z)
    if not fresh: out("  " + Y + ("No live data: the tunnel is not running or its status is %ds old." % age if age is not None else "No live data: the tunnel is not running.") + Z)
    shown = 0
    for n, m in enumerate(ms, 1):
        t = list(m["probs"])
        if not t and not (m["lv"] and m["reason"]): continue
        if t and m["links"]:
            l = m["tcploss"]
            t.append("on TCP" + (" (%s loss)" % tcell(m) if l is not None else "") if not m["inc"] else "links run in " + m["now"])
        if t and m["cut"]: t.append("parked until it recovers")
        if not t: t = [m["reason"]]
        shown += 1
        if shown > 6: continue
        for l in wrap(", ".join(t), "       ", "  %3d  " % n): out(Y + l + Z)
    if shown > 6: out("  " + D + "     +%d more: open the address" % (shown - 6) + Z)
    if of["to"]:
        for l in wrap("carriers go to Kharej " + ", ".join(of["to"][:4]) + (" +%d" % (len(of["to"]) - 4) if len(of["to"]) > 4 else ""), "  "): out(D + l + Z)
    if COLS >= 96: out("  " + D + ("loss measured %ds ago · " % age if fresh else "") + "– not measured · set → now when they differ" + Z)
    else: out("  " + D + "– not measured · set → now when they differ" + Z)
else:
    m = next((x for x in ms if x["ip"] == want), None)
    if m is None: sys.exit(1)
    if mode == "probe":
        o = {"fresh": int(fresh), "age": "%d" % age if age is not None else "", "total": st.get("links", 0), "seen": int(m["seen"]), "v6": int(":" in m["ip"] or m["ip"].startswith("auto6"))}
        for k in ("links", "target", "tcp", "udp", "gre", "direct", "runvia", "rundir", "vset", "dset", "now", "dirtext"): o[k] = m[k]
        o["tcploss"] = tcell(m); o["peerold"] = int(st.get("lb_peer_advert") is False)
        for p in ("udp", "gre"):
            c = m["c" + p]
            o[p + "_state"], o[p + "_to"], o[p + "_why"], o[p + "_cell"] = c["state"], c["to"], c["why"], ccell(c)
            o[p + "_loss"] = "" if c["loss"] is None else "%.1f" % c["loss"]; o[p + "_rtt"] = "" if c["rtt"] is None else "%.0f" % c["rtt"]
            o[p + "_clock"] = abs(c["clock"])
        o["note"], o["off_udp"], o["off_gre"] = note, of["udp"], of["gre"]
        for k, v in o.items(): print("%s=%s" % (k, re.sub(r"hs2://\S+", "", str(v)).replace("\n", " ")))
    else:
        ver = {True: "set ", False: ""}[True]
        out("  " + B + m["ip"] + Z + "   " + (G, Y, R)[m["lv"]] + ("●" if m["lv"] < 2 else "○") + " " + m["state"] + Z)
        out("   Protocol    " + m["proto"] + ("   links %d/%d" % (m["links"], m["target"]) if m["seen"] else ""))
        out("   Direction   " + m["dirc"] + ("   (inside UDP or GRE Kharej always dials)" if m["inc"] and m["dset"] in ("direct", "auto") else ""))
        if m["dirtext"]:
            for l in wrap(m["dirtext"], "               "): out(D + l + Z)
        out("")
        out("   " + D + ("measured %ds ago" % age if fresh else "nothing measured: no live data") + Z)
        tc = tcell(m)
        out("   TCP   %-9s %s" % (tc, "" if m["tcploss"] is not None else "not measured" + (" (its links run in %s)" % m["now"] if m["inc"] else "")) + ("this server's estimate" if m["tcpest"] else ""))
        for p in ("udp", "gre"):
            c = m["c" + p]; P = p.upper()
            if not c["n"]: t = "not measured (only paths set to %s or auto are)" % P
            elif c["state"] == "up": t = "ping %.0f ms · to %s" % (c["rtt"], c["to"])
            else:
                t = ("since %s · " % hm(c["since"]) if c["since"] else "") + {"down": "its packets do not get through", "connecting": "no answer from Kharej", "no-service": "the carrier service does not run here", "mtu": "large packets do not pass", "clock": "the clocks differ by %d s" % abs(c["clock"])}.get(c["state"], "") + " · to " + (c["to"] or "?")
            for i_, l in enumerate(wrap(t, "                   ", "")): out("   %-5s %-9s %s" % (P, ccell(c), l) if not i_ else l)
        c = m["cgre"] if m["cgre"]["why"] else m["cudp"]
        if c.get("why") and c.get("at"):
            for l in wrap("last change %s: %s" % (hm(c["at"]), c["why"]), "   "): out(D + l + Z)
        if note and not m["cgre"]["n"] and m["vset"] in ("gre", "udp", "auto"):
            for l in wrap(note, "   "): out(Y + l + Z)
PY
}

# ---- one change, step by step -------------------------------------------------
# lbc_run UNIT CFG ASK IP via|dir VALUE [HOST]: the eight steps of a change of
# one address, each marked from what really happened (an exit code, the apply's
# state file, systemd, the tunnel's status), never from a fixed wait. ASK=0:
# the keep question comes only when something is not as it should be.
# 0 saved (or already set), 1 not changed, 2 not kept, 130 interrupted. The
# change is a 5-minute trial until step 8, so a lost session undoes it.
LBC_TICK=${LBC_TICK:-1}; LBC_T_APPLY=${LBC_T_APPLY:-90}; LBC_T_SVC=${LBC_T_SVC:-15}
LBC_T_CAR=${LBC_T_CAR:-40}; LBC_T_LINKS=${LBC_T_LINKS:-60}; LBC_T_STEADY=${LBC_T_STEADY:-12}
declare -A P=()
lbc_run(){
  local rc=0
  nm_lock || return 1
  trap ':' INT                                  # the steps below handle it
  ( lbc_steps "$@" ) || rc=$?
  trap - INT
  nm_unlock
  return "$rc"
}
lbc_probe(){ # unit cfg ip -> P[]
  local k v
  P=()
  while IFS='=' read -r k v; do [ -n "$k" ] && P[$k]=$v; done < <(LB_UNIT=$1 lb_py probe "$2" "$(status_path "$2")" "$3" 2>/dev/null)
  [ -n "${P[fresh]:-}" ]
}
lbc_apply_get(){ jget "${HS2_APPLY_DIR:-/var/lib/hs2/apply}/$1.json" "$2"; }   # unit key
lbc_apply_due(){ # unit -> HH:MM the trial ends
  local d; d=$(jraw "${HS2_APPLY_DIR:-/var/lib/hs2/apply}/$1.json" deadline)
  [ -n "$d" ] && date -d "@$d" +%H:%M 2>/dev/null
  return 0
}
lbc_live(){ case "$(lbc_apply_get "$1" state)" in restarting|health|trial) return 0 ;; esac; return 1; }
# lbc_step N TITLE MARK TEXT: MARK run (redrawn in place on a terminal), ok,
# bad, warn, skip. A finished step that is longer than the line goes on below.
lbc_step(){
  local m room w t="$4" head first
  case "$3" in ok) m="${C_G}✓${C_0}" ;; bad) m="${C_R}✗${C_0}" ;; warn) m="${C_Y}!${C_0}" ;; skip) m="${C_D}–${C_0}" ;; *) m="…" ;; esac
  t=$(printf '%s' "$t" | sed 's#hs2://[^ ]*#hs2://(hidden)#g')
  w=$(ui_cols); room=$((w - 40)); head="$(printf '   [%s/8] %-26s' "$1" "$2")$m  "
  if [ "$3" = run ]; then
    [ -t 2 ] || return 0
    [ "${#t}" -le "$room" ] || t="${t:0:$((room - 1))}…"
    ui_text "$head$t"; printf '\r\033[K%s' "$UI_T" >&2; return 0
  fi
  [ -t 2 ] && printf '\r\033[K' >&2
  first=1
  case "$t" in *' '*) ;; *) if [ "${#t}" -gt "$room" ]; then say "${head% *}"; say "           $t"; return 0; fi ;; esac   # a long path stays whole
  while IFS= read -r m || [ -n "$m" ]; do
    if [ -n "$first" ]; then say "$head${m% }"; first=""; else say "$(printf '%39s' '')$m"; fi
  done < <(printf '%s' "$t" | fold -s -w "$room"; echo)
}
# lbc_back UNIT WHY: undo a running trial now, and say what is true afterwards.
lbc_back(){
  local s i
  if [ "${LBC_LIVE:-0}" != 1 ] || ! lbc_live "$1"; then
    s=$(lbc_apply_get "$1" state)
    if [ "${LBC_LIVE:-0}" = 1 ] && [ "$s" = rolledback ]; then say "   ${C_Y}The old setting is back${C_0} ($(lbc_apply_get "$1" detail))."
    elif [ "${LBC_LIVE:-0}" = 1 ] && [ "$s" = failed ]; then err "Going back failed: $(lbc_apply_get "$1" detail). Check: hs2 config history -u $1"
    else say "   ${C_Y}Nothing was changed.${C_0}"; fi
    return 0
  fi
  lbc_cli rollback -u "$1" || true
  for i in 1 2 3 4 5; do lbc_live "$1" || break; sleep "$LBC_TICK"; done
  s=$(lbc_apply_get "$1" state)
  case "$s" in
    rolledback) say "   ${C_Y}The old setting is back.${C_0} Live connections were not dropped." ;;
    failed) err "Going back failed: $(lbc_apply_get "$1" detail). Check: hs2 config history -u $1" ;;
    *) warn "Could not undo it now; it goes back by itself at $(lbc_apply_due "$1"). At once: hs2 rollback -u $1" ;;
  esac
}
# lbc_cli ARGS: one hs2 command that Ctrl-C does not cut in the middle. It runs
# in the foreground (not in $( )), so bash runs the trap only after it ended and
# what it did is known. LBC_OUT: its output.
lbc_cli(){
  local rc=0
  LBC_TMP=$(umask 077; mktemp "${TMPDIR:-/tmp}/hs2-lbc.XXXXXX") || return 1
  ( trap '' INT TERM HUP; exec "$BIN" "$@" --lang en ) >"$LBC_TMP" 2>&1 </dev/null || rc=$?
  LBC_OUT=$(cat "$LBC_TMP"); rm -f "$LBC_TMP"; LBC_TMP=""
  return "$rc"
}
lbc_fail(){ # unit step title why
  lbc_step "$2" "$3" bad "$4"
  lbc_back "$1"
  exit 1
}
lbc_err(){ # the CLI's own reason, one line, no join code
  local l
  l=$(printf '%s\n' "$1" | { grep -vE '^20[0-9]{2}/|hs2://' || true; } | { grep -iE 'error|✗' || true; } | tail -1 | sed 's/^[[:space:]]*//; s/^✗ *//')
  [ -n "$l" ] || l=$(printf '%s\n' "$1" | { grep -vE '^20[0-9]{2}/|hs2://|^[[:space:]]*$' || true; } | tail -1)
  echo "${l:-hs2 gave no reason}"
}
lbc_steps(){
  local u="$1" cfg="$2" ask="$3" ip="$4" kind="$5" val="$6" host="${7:-}"
  local out rc t0 s b n w a x svcs=() nochg="" wrn="" cmd carriers="" name t had last
  LBC_LIVE=0; LBC_TMP=""
  trap 'trap "" INT TERM HUP; [ -z "$LBC_TMP" ] || rm -f "$LBC_TMP"; say ""; say "   ${C_Y}Interrupted.${C_0}"; lbc_back "'"$u"'"; exit 130' INT TERM HUP
  cmd=("$kind" -u "$u" --ip "$ip"); [ -z "$host" ] || cmd+=(--host "$host"); cmd+=("$val")
  if [ "$kind" = via ]; then case "$val" in udp) carriers="udp" ;; gre) carriers="gre" ;; auto) carriers="udp gre" ;; esac; fi

  # 1. both servers, as they are now
  t="Check both servers"; lbc_step 1 "$t" run "reading the status"
  [ "$(tm_state "$u")" = running ] || lbc_fail "$u" 1 "$t" "the tunnel is not running: start it first"
  lbc_probe "$u" "$cfg" "$ip" || lbc_fail "$u" 1 "$t" "$ip is not in this tunnel's list"
  [ "${P[fresh]}" = 1 ] || lbc_fail "$u" 1 "$t" "the tunnel reports no live status"
  lbc_live "$u" && lbc_fail "$u" 1 "$t" "another change is still on trial: hs2 apply --confirm -u $u, or hs2 rollback -u $u"
  case "$kind:$val" in dir:*) s=lbdir ;; via:gre) s=lbgre ;; *) s=lbvia ;; esac
  lbc_has "$u" "$s" || lbc_fail "$u" 1 "$t" "the running tunnel is an older hs2 without this setting: upgrade it first"
  [ "${P[total]:-0}" -gt 0 ] 2>/dev/null || lbc_fail "$u" 1 "$t" "Kharej is not connected (0 links), so it cannot take the setting"
  [ "$kind" = dir ] || [ "$val" = tcp ] || [ "${P[peerold]:-0}" != 1 ] || lbc_fail "$u" 1 "$t" "Kharej runs an older hs2 that does not know this: upgrade it first"
  if [ -n "$carriers" ]; then
    [ "${P[off_udp]}" != off ] || lbc_fail "$u" 1 "$t" "Kharej has no carrier port open (there: hs2 lb udp-listen), or runs an older hs2"
    [ "$val" != gre ] || [ "${P[off_gre]}" != off ] || lbc_fail "$u" 1 "$t" "Kharej does not take GRE (there: hs2 lb udp-listen --gre), or runs an older hs2"
  fi
  case " $carriers " in *" gre "*) lbc_has "$u" lbgre || carriers=${carriers/ gre/} ;; esac
  x=$(bin_build "$BIN" | sed -n 's/.*\(rc[0-9][0-9a-z]*\).*/\1/p')
  s="${x:+$x here, }Kharej connected (${P[total]} links)"
  for a in $carriers; do
    if [ "${P[off_$a]}" = on ]; then s="$s, ${a^^} open there"; elif [ "${P[off_$a]}" = off ]; then s="$s, ${a^^} closed there"; else s="$s, ${a^^} not known yet"; fi
  done
  lbc_step 1 "$t" ok "$s"
  had=${P[vset]}; [ "$kind" = via ] || had=${P[dset]}

  # 2. a copy of the config, compared after it is written
  t="Back up the config"; b="$BACKUP_DIR/${u}-before-$(date +%Y%m%d-%H%M%S).json"; [ ! -e "$b" ] || b="${b%.json}-$$.json"
  if ! { mkdir -p "$BACKUP_DIR" && chmod 700 "$BACKUP_DIR" && ( umask 077; cp "$cfg" "$b" ) && cmp -s "$cfg" "$b"; } 2>/dev/null; then
    rm -f "$b" 2>/dev/null || true; lbc_fail "$u" 2 "$t" "could not write $b"
  fi
  lbc_step 2 "$t" ok "$b"
  # only this screen's own copies, the newest 30
  ls -1t "$BACKUP_DIR/${u}-before-"*.json 2>/dev/null | tail -n +31 | while IFS= read -r x; do rm -f "$x"; done || true

  # 3. hs2's own validation of the new config, nothing written
  t="Validate the new config"; lbc_step 3 "$t" run ""
  rc=0; lbc_cli lb "${cmd[@]}" --dry-run || rc=$?; out=$LBC_OUT
  [ "$rc" = 0 ] || lbc_fail "$u" 3 "$t" "$(lbc_err "$out")"
  if printf '%s\n' "$out" | grep -qE '^no changes'; then nochg=1; lbc_step 3 "$t" ok "already set so"
  else
    x=$(printf '%s\n' "$out" | { grep -E '^[[:space:]]*WARN' || true; } | { grep -v 'hs2://' || true; } | { grep -F -e "$ip" -e '"via"' -e '"dir"' -e '"lb' || true; } | head -1 | sed 's/^[[:space:]]*//')   # the others are not about this change
    lbc_step 3 "$t" ok "$had → $val${x:+ ($x)}"
  fi

  # 4. the trial: done when the apply's worker says healthy and the running
  # tunnel shows the new setting
  t="Apply as a 5-minute trial"
  if [ -n "$nochg" ]; then
    if [ -n "$carriers" ]; then     # no change, but its service may be missing: this installs it
      rc=0; lbc_cli lb "${cmd[@]}" --yes || rc=$?; out=$LBC_OUT
      [ "$rc" = 0 ] || lbc_fail "$u" 4 "$t" "$(lbc_err "$out")"
    fi
    lbc_step 4 "$t" skip "not needed"
  else
    lbc_step 4 "$t" run "reloading"; LBC_LIVE=1
    rc=0; lbc_cli lb "${cmd[@]}" --yes --confirm-within 5m || rc=$?; out=$LBC_OUT
    [ "$rc" = 0 ] || lbc_fail "$u" 4 "$t" "$(lbc_err "$out")"
    t0=$SECONDS
    while :; do
      s=$(lbc_apply_get "$u" state)
      case "$s" in
        trial) break ;;
        rolledback|failed) lbc_fail "$u" 4 "$t" "the tunnel was not healthy with it: $(lbc_apply_get "$u" detail)" ;;
        confirmed) break ;;
      esac
      [ $((SECONDS - t0)) -lt "$LBC_T_APPLY" ] || lbc_fail "$u" 4 "$t" "no healthy answer in ${LBC_T_APPLY} s (state: ${s:-none})"
      lbc_step 4 "$t" run "${s:-starting}, $((SECONDS - t0)) s"; sleep "$LBC_TICK"
    done
    t0=$SECONDS; x=""
    while [ $((SECONDS - t0)) -le 10 ]; do
      lbc_probe "$u" "$cfg" "$ip" || true
      if [ "$kind" = via ]; then s=${P[runvia]:-}; [ -n "$s" ] || s=tcp; else s=${P[rundir]:-}; [ -n "$s" ] || s=reverse; fi
      if [ "${P[fresh]:-0}" = 1 ] && [ "$s" = "$val" ]; then x=1; break; fi
      sleep "$LBC_TICK"
    done
    [ -n "$x" ] || lbc_fail "$u" 4 "$t" "the running tunnel did not take it (it still reports ${s:-nothing})"
    lbc_step 4 "$t" ok "healthy; goes back by itself at $(lbc_apply_due "$u") unless saved"
  fi

  # 5. the carrier's own service, as systemd sees it
  t="Carrier service"; name=${cfg##*/}; name=${name%.json}
  if [ -z "$carriers" ]; then
    if [ "$kind" = dir ]; then lbc_step 5 "$t" skip "not needed for a direction"; else lbc_step 5 "$t" skip "not needed for TCP"; fi
  else
    s=hs2-tougre; [ "${P[v6]}" != 1 ] || s=hs2-tougre6     # GRE over IPv6 has its own service
    # an hs2 before rc15p34 has no GRE over IPv6: auto is TCP and UDP there (gre it refused in step 3)
    if [ "$s:$val" = hs2-tougre6:auto ] && [ ! -e "$UNIT_DIR/$s@.service" ]; then carriers=${carriers/ gre/}; fi
    for a in $carriers; do if [ "$a" = gre ]; then svcs+=("$s@$name"); else svcs+=("hs2-tou@$name"); fi; done
    t0=$SECONDS
    while :; do
      x=""; for s in "${svcs[@]}"; do systemctl is-active --quiet "$s" 2>/dev/null || x="$x $s"; done
      [ -n "$x" ] || break
      if [ $((SECONDS - t0)) -ge "$LBC_T_SVC" ]; then
        s=${x# }; s=${s%% *}; lbc_fail "$u" 5 "$t" "$s is $(systemctl is-active "$s" 2>/dev/null || true) (see: journalctl -u $s)"
      fi
      lbc_step 5 "$t" run "starting$x, $((SECONDS - t0)) s"; sleep "$LBC_TICK"
    done
    s="${svcs[*]}"; lbc_step 5 "$t" ok "${s// /, } running"
  fi

  # 6. does the carrier get an answer from Kharej: its own state, ping and loss
  t="Carrier reaches Kharej"; local up="" dead=""
  if [ -z "$carriers" ]; then lbc_step 6 "$t" skip "not needed"
  else
    t0=$SECONDS
    while :; do
      up=""; dead=""; s=""; lbc_probe "$u" "$cfg" "$ip" || true
      for a in $carriers; do
        case "${P[${a}_state]:-}" in
          up) up="$up $a"; s="$s${s:+; }${a^^} ping ${P[${a}_rtt]} ms, loss ${P[${a}_loss]}%" ;;
          clock) dead="$dead $a"; s="$s${s:+; }${a^^} refused: the clocks differ by ${P[${a}_clock]} s" ;;
          mtu) dead="$dead $a"; s="$s${s:+; }${a^^}: large packets do not pass" ;;
          down|connecting) dead="$dead $a"; s="$s${s:+; }${a^^} gets no answer" ;;
          *) dead="$dead $a"; s="$s${s:+; }${a^^}: Kharej has not offered it yet" ;;
        esac
      done
      [ -n "$dead" ] || break
      [ $((SECONDS - t0)) -lt "$LBC_T_CAR" ] || break
      lbc_step 6 "$t" run "$s ($((SECONDS - t0)) s)"; sleep "$LBC_TICK"
    done
    if [ -z "$dead" ]; then lbc_step 6 "$t" ok "$s"
    elif [ -n "$up" ]; then lbc_step 6 "$t" ok "$s"     # auto: one way is enough
    else
      wrn=1; [ -z "${P[note]:-}" ] || s="$s. ${P[note]}"
      lbc_step 6 "$t" warn "$s (waited $((SECONDS - t0)) s)"
    fi
  fi

  # 7. links really on it (or, for auto, its measuring really running)
  t="New links use it"; x=""; w=""
  case "$kind:$val" in
    *:auto) t="Measuring started" ;;
  esac
  if [ "$kind" = via ] && [ "$val" != tcp ] && [ -z "$up" ]; then
    a=${P[now]:-}; case "$a" in UDP*|GRE*) a=${a%% *} ;; *) a=TCP ;; esac     # the former carrier goes on meanwhile
    w=${carriers^^}; w=${w# }; lbc_step 7 "$t" warn "no: the path runs on $a until ${w// / or } opens (it is tried again by itself)"
  elif [ "$kind:$val" = via:auto ]; then
    lbc_step 7 "$t" ok "TCP ${P[tcploss]}$(for a in $carriers; do printf ', %s %s' "${a^^}" "${P[${a}_cell]}"; done) (– = no figure yet); links now on ${P[now]:-none}; it changes only for a clearly better way"
  else
    t0=$SECONDS; last=""; local was=-1 chg=$SECONDS
    while :; do
      lbc_probe "$u" "$cfg" "$ip" || true; n=0
      case "$kind:$val" in
        via:gre) n=${P[gre]:-0} ;; via:udp) n=${P[udp]:-0} ;; via:tcp) n=${P[tcp]:-0} ;;
        dir:direct) n=${P[direct]:-0} ;; dir:reverse) n=$((${P[links]:-0} - ${P[direct]:-0})) ;;
        dir:auto) case "${P[dirtext]:-}" in ''|*"first reading"*|*"takes no connection from here yet"*) ;; *) x=1 ;; esac ;;
      esac
      last="$n/${P[links]:-0} links"
      if [ "$kind:$val" != dir:auto ] && [ "$n" -gt 0 ] && [ "$n" -ge "${P[links]:-0}" ]; then x=1; fi
      [ -z "$x" ] || break
      [ "$n" = "$was" ] || { was=$n; chg=$SECONDS; }
      [ "$n" = 0 ] || [ $((SECONDS - chg)) -lt "$LBC_T_STEADY" ] || break    # the live links keep their way until they end
      [ $((SECONDS - t0)) -lt "$LBC_T_LINKS" ] || break
      if [ "$kind:$val" = dir:auto ]; then lbc_step 7 "$t" run "waiting for the first reading, at most $((LBC_T_LINKS - SECONDS + t0)) s left"; else lbc_step 7 "$t" run "$last ($((SECONDS - t0)) s)"; fi
      sleep "$LBC_TICK"
    done
    if [ "$kind:$val" = dir:auto ]; then
      if [ -n "$x" ]; then lbc_step 7 "$t" ok "${P[dirtext]}"; else wrn=1; lbc_step 7 "$t" warn "${P[dirtext]:+${P[dirtext]}; }no reading yet after $((SECONDS - t0)) s; links stay ${P[direct]:-0} direct of ${P[links]:-0}"; fi
    elif [ -n "$x" ]; then lbc_step 7 "$t" ok "$last"
    elif [ "$n" -gt 0 ]; then lbc_step 7 "$t" ok "$last after $((SECONDS - t0)) s; the rest follow as links are renewed"
    else
      wrn=1; lbc_step 7 "$t" warn "none yet after $((SECONDS - t0)) s ($last)"
    fi
  fi

  # 8. keep it
  t="Save"
  if [ -n "$nochg" ]; then lbc_step 8 "$t" skip "nothing to save, it was already set"; [ -z "$wrn" ] || exit 1; exit 0; fi
  if [ -n "$wrn" ]; then
    read -rp "   Keep it anyway? (n or Enter = back to $had now) [y/N]: " a </dev/tty || a=n
    case "$a" in [yY]*) ;; *) a=n ;; esac
  elif [ "$ask" = 1 ]; then
    read -rp "   Keep it? (n = back to $had now) [Y/n]: " a </dev/tty || a=n
  else a=y; fi
  case "$a" in [nN]*) lbc_step 8 "$t" skip "not kept"; lbc_back "$u"; exit 2 ;; esac
  rc=0; lbc_cli apply --confirm -u "$u" || rc=$?; out=$LBC_OUT
  s=$(lbc_apply_get "$u" state)
  if [ "$rc" != 0 ] || [ "$s" != confirmed ]; then lbc_fail "$u" 8 "$t" "$(lbc_err "$out")"; fi
  LBC_LIVE=0
  lbc_step 8 "$t" ok "saved"
  exit 0
}
# The running process may be an older hs2 than this command: ask its own file.
lbc_has(){ # unit feature
  local pid x="$BIN"
  pid=$(tm_prop "$1" MainPID)
  case "$pid" in ''|0) ;; *) [ -x "/proc/$pid/exe" ] && x="/proc/$pid/exe" ;; esac
  "$x" version --features 2>/dev/null | grep -qE "^features:.* $2( |\$)"
}

# lb_set UNIT CFG: the Paths screen.
lb_set(){
  local u="$1" cfg="$2" ips=() c sf
  if ! nm_has_dir && ! nm_has_via; then warn "This hs2 is too old for it."; pause; return 0; fi
  command -v python3 >/dev/null 2>&1 || { err "python3 is needed for this screen (apt install python3)."; pause; return 0; }
  if [ "${LB_DIRTY:-0}" = 1 ]; then warn "Apply (8) or drop your other changes first."; pause; return 0; fi
  sf=$(status_path "$cfg")
  while :; do
    mapfile -t ips < <(LB_UNIT=$u lb_py ips "$cfg" "$sf" 2>/dev/null)
    printf '\033[2J\033[H' >&2
    if [ ${#ips[@]} -eq 0 ]; then
      ui_head "PATHS · $u"
      say "  No Iran address is listed in this tunnel's load balancing."
      pause; return 0
    fi
    say ""; LB_UNIT=$u lb_py table "$cfg" "$sf" "$u" >&2 || say "  (could not read the status)"
    say ""
    if [ "$(lb_own_side "$cfg")" != iran ]; then
      say "  They are set on the Iran server, on this same screen."
      say "  Here: the carriers' port and GRE (new menu, 3 Load balancing, o)."
      read -rp "  r refresh, Enter back: " c </dev/tty || return 0
      case "$c" in r|R) continue ;; *) return 0 ;; esac
    fi
    read -rp "  1-${#ips[@]} change one, a all of them, r refresh, Enter back: " c </dev/tty || return 0
    case "$c" in
      '') return 0 ;;
      r|R) ;;
      a|A) lb_set_one "$u" "$cfg" "" "${ips[@]}" || return 0 ;;
      *[!0-9]*) ;;
      *) c=$((10#$c)); if [ "$c" -ge 1 ] && [ "$c" -le ${#ips[@]} ]; then lb_set_one "$u" "$cfg" "${ips[$((c - 1))]}" "${ips[@]}" || return 0; fi ;;
    esac
  done
}
lb_opt(){ # key name text why-not
  if [ -n "$4" ]; then say "   ${C_D}$1  $(printf '%-8s' "$2") not possible: $4${C_0}"
  else say "   ${C_B}$1${C_0}  $(printf '%-8s' "$2") ${C_D}$3${C_0}"; fi
}
# lb_set_one UNIT CFG IP|"" ALL…: one address (or all, IP empty): what it does
# now, the two settings, a preview, then the steps. 1: the terminal is gone.
lb_set_one(){
  local u="$1" cfg="$2" ip="$3" k kind val h="" a i n rc no_gre="" no_udp="" no_dir="" list=() svc name sf
  shift 3; sf=$(status_path "$cfg")
  printf '\033[2J\033[H' >&2; say ""
  if [ -n "$ip" ]; then
    list=("$ip"); LB_UNIT=$u lb_py detail "$cfg" "$sf" "$ip" >&2 || true
    lbc_probe "$u" "$cfg" "$ip" || true
  else
    list=("$@"); ui_head "ALL ${#list[@]} ADDRESSES · $u" "one after the other, stops at the first failure"
    lbc_probe "$u" "$cfg" "${list[0]}" || true
  fi
  if ! nm_has_via; then no_udp="this hs2 has no UDP or GRE"; no_gre=$no_udp; fi
  if [ -z "$no_gre" ] && ! nm_has_gre; then no_gre="this hs2 has no GRE: upgrade it"; fi
  if [ "${P[peerold]:-0}" = 1 ]; then no_udp="Kharej runs an older hs2"; no_gre=$no_udp; fi
  if [ "${P[off_udp]:-}" = off ]; then no_udp="Kharej has no carrier port open, or is an older hs2"; no_gre=$no_udp; fi
  if [ -z "$no_gre" ] && [ "${P[off_gre]:-}" = off ]; then no_gre="GRE is off on Kharej, or it is an older hs2"; fi
  nm_has_dir || no_dir="this hs2 has no direction setting"
  say ""; ui_group "PROTOCOL"
  lb_opt 1 TCP "plain, the default" ""
  lb_opt 2 UDP "the same encrypted TCP inside UDP; TCP while UDP is blocked" "$no_udp"
  lb_opt 3 auto "TCP, and UDP or GRE while TCP is bad" "$no_udp"
  lb_opt 7 GRE "inside GRE, for a route that drops TCP and UDP" "$no_gre"
  ui_group "DIRECTION"
  lb_opt 4 reverse "Kharej connects to Iran, the default" ""
  lb_opt 5 direct "Iran connects to Kharej" "$no_dir"
  lb_opt 6 auto "measures both, changes for a clearly better one" "$no_dir"
  say ""
  read -rp "  Choose (Enter = back): " k </dev/tty || return 1
  case "$k" in
    1) kind=via val=tcp ;; 2) kind=via val=udp ;; 3) kind=via val=auto ;; 7) kind=via val=gre ;;
    4) kind=dir val=reverse ;; 5) kind=dir val=direct ;; 6) kind=dir val=auto ;;
    *) return 0 ;;
  esac
  a=""; case "$k" in 1) nm_has_via || a="this hs2 knows TCP only" ;; 2|3) a=$no_udp ;; 7) a=$no_gre ;; *) a=$no_dir ;; esac
  if [ -n "$a" ]; then warn "Not possible: $a."; pause; return 0; fi
  if [ "$kind" = dir ] && [ "$val" != reverse ]; then
    read -rp "  Domain(s) of the Kharej server, comma separated (Enter = the one already set): " h </dev/tty || return 1
  fi
  # the preview: what changes, what is installed, what users feel
  name=${cfg##*/}; name=${name%.json}; svc=""; n="hs2-tougre@$name"
  if [ -z "$ip" ]; then n="$n (IPv6: hs2-tougre6@$name)"; elif [ "${P[v6]:-0}" = 1 ]; then n="hs2-tougre6@$name"; fi
  case "$kind:$val" in via:udp) svc="hs2-tou@$name" ;; via:gre) svc=$n ;; via:auto) svc="hs2-tou@$name"; ! nm_has_gre || svc="$svc, $n" ;; esac
  say ""; ui_group "THIS WILL"
  if [ "$kind" = via ]; then a="protocol of"; else a="direction of"; fi
  if [ -n "$ip" ]; then
    if [ "$kind" = via ]; then n=${P[vset]:-?}; else n=${P[dset]:-?}; fi
    say "   set the $a $ip: $n → $val"
  else say "   set the $a all ${#list[@]} addresses to $val"; fi
  [ -z "$svc" ] || say "   start $svc on this server, if not running"
  [ "$kind:$val" != via:tcp ] || say "   stop the carrier services once no address needs them"
  say "   reload the tunnel: live connections stay, new links use it"
  say "   go back by itself after 5 minutes if it is not saved"
  read -rp "  Start? [Y/n]: " a </dev/tty || return 1
  case "$a" in [nN]*) say "  Nothing was changed."; pause; return 0 ;; esac
  i=0; rc=0
  for ip in "${list[@]}"; do
    i=$((i + 1)); say ""
    if [ ${#list[@]} -gt 1 ]; then ui_group "$ip ($i of ${#list[@]})"; else ui_group "$ip"; fi
    rc=0; lbc_run "$u" "$cfg" "$([ ${#list[@]} -gt 1 ] && echo 0 || echo 1)" "$ip" "$kind" "$val" "$h" || rc=$?
    [ "$rc" = 0 ] || break
  done
  if [ ${#list[@]} -gt 1 ]; then
    if [ "$rc" = 0 ]; then say ""; ok "All ${#list[@]} addresses done."
    else say ""; warn "Stopped at $ip ($i of ${#list[@]}): the ones before it are saved, this one and the rest are as they were."; fi
  fi
  pause
  return 0
}
# lb_live UNIT CFG: the live view, refreshed every 3 s. One key switches the
# detail (a all columns, p paths, m matrix, k Kharej IPs, h help; the same key again goes
# back to the main table); Enter (or q, or EOF) returns to the menu. The view
# chosen is kept for the session (LB_LIVE_VIEW).
LB_LIVE_VIEW=${LB_LIVE_VIEW:-main}
# lb_live_draw FRAME: one frame over the last, each line ending in "erase to
# end of line" and the rest of the screen erased after it, so nothing of a
# longer earlier frame stays. A frame taller than the terminal ($LINES, else
# the tty's) is cut to fit (it would scroll): its first lines, one "… N more"
# line and its last line (the key hints).
lb_live_draw(){
  local rows n keep i more
  local -a L
  mapfile -t L <<< "$1"
  n=${#L[@]}
  rows=${LINES:-}
  [ -n "$rows" ] || rows=$(stty size </dev/tty 2>/dev/null | cut -d' ' -f1) || true
  case "$rows" in ''|*[!0-9]*) rows=0 ;; esac
  if [ "$rows" -ge 8 ] && [ "$n" -gt $((rows - 1)) ]; then
    keep=$((rows - 3)); more=$((n - keep - 1))
    for ((i = 0; i < keep; i++)); do printf '%s\033[K\n' "${L[$i]}" >&2; done
    if [ "$LB_LIVE_VIEW" != main ]; then
      printf '  %s… %d more lines (the terminal is too short)%s\033[K\n' "$C_D" "$more" "$C_0" >&2
    else
      printf '  %s… %d more lines — [p] for all paths%s\033[K\n' "$C_D" "$more" "$C_0" >&2
    fi
    printf '%s\033[K\n' "${L[$((n - 1))]}" >&2
  else
    for ((i = 0; i < n; i++)); do printf '%s\033[K\n' "${L[$i]}" >&2; done
  fi
  printf '\033[J' >&2
}
# lb_live_cuts UNIT FILE: `hs2 lb history` (the auto's cuts per pair, last
# 24 h, from the journal) into FILE; at most once a minute (a journal read
# every 3 s would cost). An hs2 without it, or no journal: FILE is removed and
# the screen shows no CUTS column.
lb_live_cuts(){
  local now t=0
  now=$(date +%s)
  [ -f "$2" ] && t=$(stat -c %Y "$2" 2>/dev/null || echo 0)
  [ $((now - t)) -ge 60 ] || return 0
  if [ -x "$BIN" ] && timeout 10 "$BIN" lb history -u "$1" --lang en >"$2.new" 2>/dev/null; then
    mv -f "$2.new" "$2"
  else
    rm -f "$2.new" "$2"
  fi
  return 0
}
# lb_live_frame UNIT CFG CUTSFILE: one frame (title + render) on stdout.
lb_live_frame(){
  local sf; sf=$(status_path "$2")
  {
    say " ${C_B}Load balancing — live${C_0}"
    if status_fresh "$sf"; then
      lb_live_render "$1" "$sf" "$LB_LIVE_VIEW" "$3" "$2" || say "  (could not read the status)"
    else
      say "  (the tunnel is not running, or this hs2 is too old to report it)"
      say "  ${C_D}[Enter] back${C_0}"
    fi; } 2>&1
}
lb_live(){
  local cuts
  cuts=$(mktemp -u "${TMPDIR:-/tmp}/hs2-lbcuts.XXXXXX")
  lb_live_loop "$1" "$2" "$cuts" || true
  rm -f "$cuts" "$cuts.new"
}
lb_live_loop(){ # unit cfg cutsfile
  local cfg="$2" cuts="$3" rc k v frame shown=""
  while :; do
    lb_live_cuts "$1" "$cuts"
    frame=$(lb_live_frame "$1" "$cfg" "$([ -f "$cuts" ] && echo "$cuts")")
    # the whole screen once when the view changes, else redraw in place
    if [ "$shown" != "$LB_LIVE_VIEW" ]; then printf '\033[2J\033[H' >&2; else printf '\033[H' >&2; fi
    shown=$LB_LIVE_VIEW
    lb_live_draw "$frame"
    # a key switches the view; a timeout (status > 128) refreshes; EOF returns.
    k=""; rc=0; read -rsn 1 -t 3 k </dev/tty || rc=$?
    if [ "$rc" -gt 128 ]; then continue; fi
    [ "$rc" -eq 0 ] || return 0
    case "$k" in
      p|P) v=paths ;; a|A) v=all ;; m|M) v=matrix ;; k|K) v=kharej ;; h|H|'?') v=help ;;
      e|E) lb_set "$1" "$cfg"; shown=""; continue ;;   # direction and protocol
      q|Q) return 0 ;;
      '') return 0 ;;
      *) continue ;;
    esac
    if [ "$LB_LIVE_VIEW" = "$v" ]; then LB_LIVE_VIEW=main; else LB_LIVE_VIEW=$v; fi
  done
}
# lb_live_cli [UNIT] [--once] [--view main|all|paths|matrix|kharej|help]:
# `hs2-menu lb …` (and the hs2-menu-lb wrapper) — the live screen straight
# from the shell. No UNIT: the only tunnel with load balancing, else a pick.
# --once prints one frame (no terminal needed: scripts, tests, a quick look).
lb_live_cli(){
  local u="" once="" a cfg c n=0 list=()
  while [ $# -gt 0 ]; do
    case "$1" in
      --once) once=1 ;;
      --view) LB_LIVE_VIEW="${2:-main}"; shift ;;
      --view=*) LB_LIVE_VIEW="${1#--view=}" ;;
      -u) u="${2:-}"; shift ;;
      -h|--help) say "Usage: hs2-menu lb [tunnel] [--once] [--view main|all|paths|matrix|kharej|help]"; return 0 ;;
      -*) err "unknown option: $1"; return 2 ;;
      *) u="$1" ;;
    esac
    shift
  done
  case "$LB_LIVE_VIEW" in main|all|paths|matrix|kharej|help) ;; *) err "unknown view: $LB_LIVE_VIEW"; return 2 ;; esac
  if [ -z "$u" ]; then
    for a in $(tm_units); do
      c=$(tm_cfg "$a" 2>/dev/null || true); [ -n "$c" ] || c=$(unit_cfg "$a")
      [ -f "$c" ] || continue
      # balancing: lb on in its config, or the running tunnel reports paths
      # (a listening side that follows the other server's announcement)
      if python3 -c 'import json,sys
c = json.load(open(sys.argv[1]))
try: s = json.load(open(sys.argv[2]))
except Exception: s = {}
sys.exit(0 if (c.get("lb") or {}).get("enabled") or s.get("lb_paths") or s.get("lb_text") else 1)' "$c" "$(status_path "$c")" 2>/dev/null; then
        list+=("$a"); n=$((n + 1))
      fi
    done
    if [ "$n" -eq 1 ]; then u=${list[0]}
    elif [ "$n" -eq 0 ]; then err "No tunnel with load balancing here (name one: hs2-menu lb <tunnel>)."; return 1
    elif [ -n "$once" ]; then err "Several tunnels balance load: ${list[*]} — name one."; return 1
    else
      say "Tunnels with load balancing:"; for a in "${list[@]}"; do say "  $a"; done
      read -rp "Tunnel: " u </dev/tty || return 0
    fi
  fi
  u=${u%.service}
  # a bare name (lab, not hs2-lab) is the hs2-NAME tunnel
  if [ ! -e "$UNIT_DIR/$u.service" ] && [ -e "$UNIT_DIR/hs2-$u.service" ]; then u=hs2-$u; fi
  cfg=$(tm_cfg "$u" 2>/dev/null || true); [ -n "$cfg" ] || cfg=$(unit_cfg "$u")
  [ -f "$cfg" ] || { err "No tunnel '$u' (no $cfg)."; return 1; }
  if [ -n "$once" ]; then
    local cuts; cuts=$(mktemp -u "${TMPDIR:-/tmp}/hs2-lbcuts.XXXXXX")
    lb_live_cuts "$u" "$cuts"
    lb_live_frame "$u" "$cfg" "$([ -f "$cuts" ] && echo "$cuts")"
    rm -f "$cuts"
    return 0
  fi
  lb_live "$u" "$cfg"
}

lb_show(){ # cfg
  local cfg="$1" side i row ip w sni cf secs extra n=0 p own lis
  own=$(lb_own_side "$cfg"); lis=$(lb_listen_side "$cfg")
  LB_NUM=()
  for side in iran kharej; do
    say "  $(lb_side_label "$side") addresses$([ "$side" = "$own" ] && echo " (this server)")$([ "$side" = "$lis" ] && echo " — listens" || echo " — dials")$([ "$side" = "$lis" ] && [ "$own" != "$lis" ] && echo " ${C_D}(this config only — the running tunnel uses the list the other server announces, see below)${C_0}"):"
    p=$(lb_pseudo "$side")
    [ -n "$p" ] && say "        (default address)  ${p}%  primary — always used"
    for i in $(lb_side_idx "$side"); do
      row=${LB_ROWS[$i]}; ip=$(lb_field "$row" 2); w=$(lb_field "$row" 3); sni=$(lb_field "$row" 4); cf=$(lb_field "$row" 5)
      n=$(( n + 1 )); LB_NUM[$n]=$i
      extra=""
      [ "$ip" = "$(lb_prim_of "$side")" ] && extra=" primary — always used"
      [ -n "$sni" ] && extra="$extra · sni $sni"
      if [ -n "$cf" ]; then
        secs=""; [ -f "$cf" ] && secs=$(cert_secs_left "$cf")
        if [ -z "$secs" ]; then extra="$extra · ${C_Y}cert not readable here${C_0}"
        elif [ "$secs" -le 0 ]; then extra="$extra · ${C_R}cert EXPIRED${C_0}"
        else extra="$extra · cert $(( secs / 86400 )) days"; fi
      fi
      say "    $(printf '%2d) %-16s %3s%%' "$n" "$ip" "$w")$extra"
    done
    say "        total: $(lb_sum "$side")%"
  done
}

# lb_effective CFG: the address lists the RUNNING tunnel uses on both sides,
# read-only, from its status (each marked with where it comes from): on the
# dialing side the other server's announced list, on the listening side the
# Kharej source IPs that actually dial in. Shown under the editable rows.
lb_effective(){
  local sf; sf=$(status_path "$1")
  status_fresh "$sf" || { say "  ${C_D}(effective lists: the tunnel is not running)${C_0}"; return 0; }
  C_R="$C_R" C_Y="$C_Y" C_G="$C_G" C_B="$C_B" C_D="$C_D" C_0="$C_0" python3 - "$sf" <<'PY' >&2 || true
import json, os, sys
R, Y, G, B, D, Z = (os.environ.get(k, "") for k in ("C_R", "C_Y", "C_G", "C_B", "C_D", "C_0"))
try:
    st = json.load(open(sys.argv[1]))
except Exception:
    sys.exit(0)
side, iran = st.get("lb_side", ""), st.get("role") == "Iran side"
paths = st.get("lb_paths") or []
pairs = st.get("lb_pairs") or (paths if side == "dial" else [])
if not paths and not st.get("lb_mine") and not st.get("lb_peer_list"):
    print("  %s(effective lists: this hs2 does not report them — update it)%s" % (D, Z)); sys.exit(0)
own, other = ("Iran", "Kharej") if iran else ("Kharej", "Iran")
def agg(key):
    out = {}
    for p in pairs:
        ip = p.get(key, "")
        if not ip or "," in ip: continue
        a = out.setdefault(ip, [0, 0.0, 0])
        a[0] += p.get("links", 0); a[1] += p.get("eff_pct") or 0; a[2] += p.get("users", 0)
    return out
loc, rem = agg("local"), agg("remote")
print("  %sEffective now%s %s(read-only — what the running tunnel uses)%s" % (B, Z, D, Z))
def show(label, rows):
    print("    %s addresses:" % label)
    if not rows:
        print("      %s(none known yet)%s" % (D, Z))
    for ip, w, extra, src in rows:
        print("      %-39s %5s %s %s[%s]%s" % (ip, w, extra, D, src, Z))
# this server's own addresses
mine = st.get("lb_mine") or []
rows = []
if side == "listen" and mine:
    for e in mine:
        a = loc.get(e["ip"], [0, 0, 0])
        rows.append((e["ip"], "%d%%" % e["weight"], "links %-4d users %-5d" % (a[0], a[2]) + (" eff %.0f%%" % a[1] if a[1] else ""), "this config, announced"))
else:
    for ip, a in loc.items():
        rows.append((ip, "", "links %-4d users %-5d" % (a[0], a[2]) + (" eff %.0f%%" % a[1] if a[1] else ""), "this config"))
show(own + " (this server)", rows)
rows = []
peer = st.get("lb_peer_list") or []
if side == "dial" and peer:
    for e in peer:
        a = rem.get(e["ip"], [0, 0, 0])
        rows.append((e["ip"], "%d%%" % e["weight"], "links %-4d users %-5d" % (a[0], a[2]) + (" eff %.0f%%" % a[1] if a[1] else ""), "announced by the other server"))
elif side == "listen":
    for ip, a in rem.items():
        rows.append((ip, "", "links %-4d users %-5d" % (a[0], a[2]) + (" eff %.0f%%" % a[1] if a[1] else ""), "dials in (seen)"))
else:
    for ip, a in rem.items():
        rows.append((ip, "", "links %-4d users %-5d" % (a[0], a[2]) + (" eff %.0f%%" % a[1] if a[1] else ""), "this config"))
show(other + " (the other server)", rows)
PY
}

lb_pick(){ # prompt -> LB_PICK=index (empty if none); a row number or the IP itself
  local c n; LB_PICK=""
  read -rp "  $1 (number or IP): " c </dev/tty || return 0
  c=${c//[[:space:]]/}
  if lb_is_ip "$c"; then
    c=$(lb_norm_ip "$c")
    for n in "${!LB_NUM[@]}"; do
      [ "$(lb_field "${LB_ROWS[${LB_NUM[$n]}]}" 2)" = "$c" ] && { LB_PICK=${LB_NUM[$n]}; return 0; }
    done
    warn "$c is not in the list."; return 0
  fi
  case "$c" in ''|*[!0-9]*) warn "Invalid choice — type the row number or the IP."; return 0 ;; esac
  [ -n "${LB_NUM[$c]:-}" ] || { warn "There is no address $c."; return 0; }
  LB_PICK=${LB_NUM[$c]}
}

lb_add(){ # cfg
  local cfg="$1" s side ip w sni
  read -rp "  Which side? i) Iran  k) Kharej: " s </dev/tty || return 0
  case "$s" in i|I) side=iran ;; k|K) side=kharej ;; *) warn "Invalid choice."; return 0 ;; esac
  if [ "$side" = "$(lb_own_side "$cfg")" ]; then
    read -rp "  $(lb_side_label "$side") address (IPv4 or IPv6, or auto6 = this server's current IPv6): " ip </dev/tty || return 0
  else
    read -rp "  $(lb_side_label "$side") address (IPv4 or IPv6): " ip </dev/tty || return 0
  fi
  case "$ip" in
    auto6|auto6:?*) # b333: hs2 resolves it to this server's current global IPv6 (new one after a reboot: no edit needed)
      [ "$side" = "$(lb_own_side "$cfg")" ] || { warn "auto6 is only for this server's own list."; return 0; } ;;
    *) lb_is_ip "$ip" || { warn "Not a valid IPv4 or IPv6 address: $ip"; return 0; }
       ip=$(lb_norm_ip "$ip") ;;
  esac
  [ -z "$(lb_find "$side" "$ip")" ] || { warn "$ip is already in the list."; return 0; }
  if [ "$side" = "$(lb_own_side "$cfg")" ] && [ "${ip%%:*}" != auto6 ] && ! lb_local_ips | grep -qxF "$ip"; then
    warn "$ip is not on this server (ip addr) — it must be added to the interface before applying."
  fi
  sni=""
  if [ "$side" = "$(lb_listen_side "$cfg")" ]; then
    read -rp "  Subdomain (sni) for $ip — Enter = the tunnel's own sni: " sni </dev/tty || sni=""
  fi
  read -rp "  Share for $ip in % (Enter = split $(lb_side_label "$side") equally): " w </dev/tty || w=""
  if [ -n "$w" ] && ! valid_uint "$w" 0 100; then warn "A share is a whole number 0-100."; return 0; fi
  LB_ROWS+=("$side|$ip|${w:-0}|$sni||")
  LB_DIRTY=1
  [ -n "$w" ] || lb_split "$side"
  ok "Added $ip ($(lb_side_label "$side")). Shares now total $(lb_sum "$side")%."
}

lb_remove(){ # cfg
  local i side ip a
  lb_pick "Remove address"; i=$LB_PICK; [ -n "$i" ] || return 0
  side=$(lb_field "${LB_ROWS[$i]}" 1); ip=$(lb_field "${LB_ROWS[$i]}" 2)
  if [ "$ip" = "$(lb_prim_of "$side")" ]; then warn "$ip is the primary address (addr) — it is always used and cannot be removed."; return 0; fi
  unset "LB_ROWS[$i]"; LB_ROWS=("${LB_ROWS[@]}"); LB_DIRTY=1
  read -rp "  Removed $ip. Split the $(lb_side_label "$side") shares equally again? [Y/n]: " a </dev/tty || a=y
  case "${a:-y}" in n|N|no) ;; *) lb_split "$side" ;; esac
  ok "Shares now total $(lb_sum "$side")%."
}

lb_edit_row(){ # cfg
  local cfg="$1" i side ip w sni
  lb_pick "Edit address"; i=$LB_PICK; [ -n "$i" ] || return 0
  side=$(lb_field "${LB_ROWS[$i]}" 1); ip=$(lb_field "${LB_ROWS[$i]}" 2)
  read -rp "  Share for $ip in % [$(lb_field "${LB_ROWS[$i]}" 3)]: " w </dev/tty || return 0
  if [ -n "$w" ]; then valid_uint "$w" 0 100 || { warn "A share is a whole number 0-100."; return 0; }; lb_row_set "$i" 3 "$w"; LB_DIRTY=1; fi
  if [ "$side" = "$(lb_listen_side "$cfg")" ] && [ "$ip" != "$(lb_prim_of "$side")" ]; then
    read -rp "  Subdomain (sni) [$(lb_field "${LB_ROWS[$i]}" 4)] ('-' = none): " sni </dev/tty || sni=""
    case "$sni" in '') ;; -) lb_row_set "$i" 4 ""; LB_DIRTY=1 ;; *) lb_row_set "$i" 4 "$sni"; LB_DIRTY=1 ;; esac
  fi
  ok "Shares now total $(lb_sum "$side")%."
}

tm_lb(){ # unit cfg
  local u="$1" cfg="$2" c i side a
  if ! lb_supported "$cfg"; then
    say "  ${C_Y}Load balancing works with the tcp transports (mtcp / l3mtcp / l3) only — not with $(tm_transport "$cfg").${C_0}"
    pause; return 0
  fi
  command -v python3 >/dev/null 2>&1 || { err "python3 is needed for this screen (apt install python3)."; pause; return 0; }
  lb_load "$cfg" || { pause; return 0; }
  while :; do
    ui_head "Load balancing — $u"
    if [ "$LB_EN" = true ]; then say "  State: ${C_G}ON${C_0} · mode: $LB_MODE$([ "$LB_MODE" = auto ] && echo " (shares follow path quality around the set values)" || echo " (fixed shares)")"
    else say "  State: OFF (the tunnel uses only its primary address)"; fi
    [ "$LB_DIRTY" = 1 ] && say "  ${C_Y}Unsaved changes — apply them with 8.${C_0}"
    if cfg_is_reverse "$cfg"; then say "  Reverse: Iran listens on every Iran address; Kharej dials them from every Kharej address."
    else say "  Direct: Kharej listens on every Kharej address; Iran dials them from every Iran address."; fi
    lb_show "$cfg"
    say "  ${C_D}── above: the editable config of this server · below: what runs now ──${C_0}"
    lb_effective "$cfg"
    ui_group "ADDRESSES"
    say "   3) Add    4) Remove    5) Edit (share, subdomain)    6) Split equally"
    say "   7) Get a certificate for an address (its own subdomain)"
    ui_group "MODE"
    if [ "$LB_EN" = true ]; then say "   1) Turn load balancing OFF"; else say "   1) Turn load balancing ON"; fi
    if [ "$LB_MODE" = auto ]; then say "   2) Mode: switch to fixed (shares exactly as set)"
    else say "   2) Mode: switch to auto (shares follow path quality)"; fi
    ui_group "APPLY AND WATCH"
    say "   8) Check & apply (backup, reload, rollback on failure)"
    say "   9) Live view (every 3 s; also: hs2-menu lb)"
    say "   e) Paths (protocol and direction of each address, step by step)"
    say "   0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      e|E) lb_set "$u" "$cfg"; [ "$LB_DIRTY" = 1 ] || lb_load "$cfg" || return 0 ;;
      1) if [ "$LB_EN" = true ]; then LB_EN=false; else LB_EN=true; fi; LB_DIRTY=1 ;;
      2) if [ "$LB_MODE" = auto ]; then LB_MODE=fixed; else LB_MODE=auto; fi; LB_DIRTY=1 ;;
      3) lb_add "$cfg" ;;
      4) lb_remove "$cfg" ;;
      5) lb_edit_row "$cfg" ;;
      6) lb_split iran; lb_split kharej; ok "Shares split equally." ;;
      7) lb_pick "Certificate for address"; i=$LB_PICK
         if [ -n "$i" ]; then
           side=$(lb_field "${LB_ROWS[$i]}" 1)
           if [ "$side" != "$(lb_listen_side "$cfg")" ]; then warn "$(lb_side_label "$side") addresses dial out — they need no certificate."
           elif [ "$side" != "$(lb_own_side "$cfg")" ]; then warn "That address belongs to the other server — get its certificate there."
           elif [ "$(lb_field "${LB_ROWS[$i]}" 2)" = "$(lb_prim_of "$side")" ]; then warn "The primary address uses the tunnel's own certificate (c) in the tunnel menu)."
           else lb_get_cert "$u" "$cfg" "$i"; fi
         fi ;;
      8) lb_apply "$u" "$cfg" || true; pause ;;
      9) lb_live "$u" "$cfg"; [ "$LB_DIRTY" = 1 ] || lb_load "$cfg" || return 0 ;;
      0|b|B|"")
         if [ "$LB_DIRTY" = 1 ]; then
           read -rp "  Leave without applying your changes? [y/N]: " a </dev/tty || a=y
           case "$a" in y|Y|yes) ;; *) continue ;; esac
         fi
         return 0 ;;
      *) warn "Invalid choice." ;;
    esac
  done
}

# ---- Alerts (Telegram) ------------------------------------------------------
# `hs2 alert` watches one tunnel (service state, restarts, panics, links, LB
# paths, RTT, CPU pressure, certificate) every 60 s from a systemd timer
# (hs2-alert-<unit>.timer) and writes short alerts to the journal, to
# /var/log/hs2-alert.log and — when a bot token and chat id are set — to
# Telegram. Settings live in /etc/hs2/alert.conf (mode 600: it holds the bot
# token), shared by every tunnel on this server. Read-only toward the tunnel.
ALERT_CONF=/etc/hs2/alert.conf
ALERT_LOG=/var/log/hs2-alert.log
alert_get(){ { sed -n "s/^[[:space:]]*$1[[:space:]]*=[[:space:]]*//p" "$ALERT_CONF" 2>/dev/null || true; } | tail -1 | sed 's/^"\(.*\)"$/\1/'; }
alert_set(){
  local k="$1" v="$2" tmp
  ( umask 077; mkdir -p "$(dirname "$ALERT_CONF")"; [ -f "$ALERT_CONF" ] || : > "$ALERT_CONF" )
  tmp=$(umask 077; mktemp "$ALERT_CONF.XXXXXX") || return 1
  grep -v "^[[:space:]]*$k[[:space:]]*=" "$ALERT_CONF" > "$tmp" 2>/dev/null || true
  [ -n "$v" ] && printf '%s=%s\n' "$k" "$v" >> "$tmp"
  chmod 600 "$tmp"; mv -f "$tmp" "$ALERT_CONF"
}
alert_timer_on(){ systemctl is-enabled "hs2-alert-$1.timer" >/dev/null 2>&1; }
alert_enable(){
  local u="$1" cfg="$2"
  cat > "$UNIT_DIR/hs2-alert-$u.service" <<EOF
[Unit]
Description=hs2 alert check for $u
After=network-online.target

[Service]
Type=oneshot
Nice=10
ExecStart=$BIN alert -c $cfg -u $u
EOF
  cat > "$UNIT_DIR/hs2-alert-$u.timer" <<EOF
[Unit]
Description=hs2 alert check for $u every 60 s

[Timer]
OnBootSec=2min
OnUnitActiveSec=60s
AccuracySec=5s

[Install]
WantedBy=timers.target
EOF
  systemctl daemon-reload
  systemctl enable --now "hs2-alert-$u.timer" >/dev/null 2>&1 && ok "Alerts ON for $u (every 60 s)." || err "Could not start hs2-alert-$u.timer"
}
alert_disable(){
  local u="$1"
  systemctl disable --now "hs2-alert-$u.timer" >/dev/null 2>&1 || true
  rm -f "$UNIT_DIR/hs2-alert-$u.timer" "$UNIT_DIR/hs2-alert-$u.service"
  systemctl daemon-reload
  ok "Alerts OFF for $u."
}
tm_alerts(){
  local u="$1" cfg="$2" c v tok
  while :; do
    echo >&2; hr; say " ${C_B}Alerts (Telegram)${C_0} — $u"; hr
    if alert_timer_on "$u"; then say "  state:    ${C_G}ON${C_0} (hs2-alert-$u.timer, every 60 s)"; else say "  state:    ${C_D}OFF${C_0}"; fi
    tok=$(alert_get bot_token)
    if [ -n "$tok" ]; then say "  bot token: set (hidden)"; else say "  bot token: ${C_D}not set — alerts go to the journal and $ALERT_LOG only${C_0}"; fi
    say "  chat id:   $(alert_get chat_id)"
    v=$(alert_get proxy); say "  proxy:     ${v:-none (direct)}"
    v=$(alert_get lang); say "  language:  ${v:-fa}"
    v=$(alert_get summary_time); say "  daily summary: ${v:-09:00}"
    say ""
    if alert_timer_on "$u"; then say "  1) Turn alerts OFF"; else say "  1) Turn alerts ON"; fi
    say "  2) Set Telegram bot token"
    say "  3) Set Telegram chat id"
    say "  4) Set proxy (Iran servers usually cannot reach Telegram: http://… or socks5://…, empty = none)"
    say "  5) Language (fa / en)"
    say "  6) Daily summary time (HH:MM, or off)"
    say "  7) Send a test message"
    say "  8) Show last alerts"
    say "  9) Check now (shows what would be sent, changes nothing)"
    say "  w) Watchdog checks — probe through the tunnel, other side, disk/RAM/CPU, auto-rollback"
    say "  0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      1) if alert_timer_on "$u"; then alert_disable "$u"; else alert_enable "$u" "$cfg"; fi; pause ;;
      2) read -rsp "Bot token (from @BotFather; input hidden, empty = remove): " v </dev/tty || v=""; echo >&2
         alert_set bot_token "$v"; ok "Saved to $ALERT_CONF (mode 600)." ;;
      3) read -rp "Chat id (e.g. 123456789 or -100…): " v </dev/tty || v=""
         case "$v" in ""|-[0-9]*|[0-9]*|@*) alert_set chat_id "$v"; ok "Saved." ;; *) warn "Not a chat id." ;; esac ;;
      4) read -rp "Proxy URL (empty = none): " v </dev/tty || v=""
         case "$v" in ""|http://*|https://*|socks5://*|socks5h://*) alert_set proxy "$v"; ok "Saved." ;; *) warn "Use http://host:port or socks5://host:port" ;; esac ;;
      5) read -rp "Language [fa/en]: " v </dev/tty || v=""
         case "$v" in fa|en) alert_set lang "$v"; ok "Saved." ;; *) warn "fa or en" ;; esac ;;
      6) read -rp "Daily summary time (HH:MM or off) [09:00]: " v </dev/tty || v=""
         case "${v:-09:00}" in off|[01][0-9]:[0-5][0-9]|2[0-3]:[0-5][0-9]) alert_set summary_time "${v:-09:00}"; ok "Saved." ;; *) warn "HH:MM or off" ;; esac ;;
      7) "$BIN" alert -c "$cfg" -u "$u" -test || true; pause ;;
      8) if [ -f "$ALERT_LOG" ]; then grep -F "/$u]" "$ALERT_LOG" | tail -n 25 >&2 || say "  (no alerts for $u yet)"; else say "  (no alerts yet)"; fi; pause ;;
      9) "$BIN" alert -c "$cfg" -u "$u" -dry || true; pause ;;
      w|W) tm_watch "$u" "$cfg" ;;
      0|b|B|"") return 0 ;;
      *) warn "Invalid choice." ;;
    esac
  done
}

# b352 watchdog keys of the same checker (hs2 alert = hs2 watch). Defaults are
# on for the local checks (stale status, loss, disk/RAM, CPU idle, users drop,
# journal bursts / new error kinds); the probes and auto-rollback are off until
# set here. Every value is validated by `hs2 alert conf set`.
tm_watch(){
  local u="$1" cfg="$2" c v
  while :; do
    echo >&2; hr; say " ${C_B}Watchdog checks${C_0} — $u"; hr
    v=$(alert_get probe_target); say "  probe through the tunnel: ${v:-off}"
    v=$(alert_get peer_probe);   say "  other side's tunnel port: ${v:-off}"
    v=$(alert_get disk_pct);     say "  disk alert above:  ${v:-90}%"
    v=$(alert_get mem_pct);      say "  RAM alert above:   ${v:-92}%"
    v=$(alert_get cpu_idle_pct); say "  CPU idle below:    ${v:-10}% for 10 min (upgrade hint)"
    v=$(alert_get users_drop_skip); say "  users-drop skip:   ${v:-00-06} (UTC minutes; hourly xray restart)"
    v=$(alert_get rollback);     say "  auto-rollback:     ${v:-off}  (drop-in: $(alert_get rollback_dropin))"
    say ""
    say "  1) Probe through the tunnel (host:port reached via the tunnel, e.g. the far side's xray port; off = none)"
    say "  2) Other side's tunnel port (host:port; from Kharej this watches Iran; off = none)"
    say "  3) Disk / RAM / CPU-idle thresholds"
    say "  4) Auto-rollback (off / dry / on) and its ExecStart drop-in"
    say "  5) Show active alerts now"
    say "  0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      1) read -rp "host:port or off: " v </dev/tty || v=""; "$BIN" alert conf set "probe_target=${v:-off}" && ok "Saved." ;;
      2) read -rp "host:port or off: " v </dev/tty || v=""; "$BIN" alert conf set "peer_probe=${v:-off}" && ok "Saved." ;;
      3) read -rp "Disk % [90]: " v </dev/tty || v=""; [ -n "$v" ] && "$BIN" alert conf set "disk_pct=$v"
         read -rp "RAM % [92]: " v </dev/tty || v=""; [ -n "$v" ] && "$BIN" alert conf set "mem_pct=$v"
         read -rp "CPU idle % [10]: " v </dev/tty || v=""; [ -n "$v" ] && "$BIN" alert conf set "cpu_idle_pct=$v"; ok "Done." ;;
      4) say "  off = never; dry = only say it would roll back; on = restore <drop-in>.prev and restart"
         say "  (only a release installed less than rollback_hours ago, default 6, on panic / users with no link / probe p90 3x for 5 min)"
         read -rp "Mode [off/dry/on]: " v </dev/tty || v=""
         case "$v" in off|dry|on) "$BIN" alert conf set "rollback=$v" && ok "Saved." ;; *) warn "off, dry or on" ;; esac
         read -rp "ExecStart drop-in path (empty = keep): " v </dev/tty || v=""; [ -n "$v" ] && "$BIN" alert conf set "rollback_dropin=$v" ;;
      5) "$BIN" alert -c "$cfg" -u "$u" -dry || true; pause ;;
      0|b|B|"") return 0 ;;
      *) warn "Invalid choice." ;;
    esac
  done
}

tm_tunnel_menu(){
  local u="$1" cfg c
  cfg=$(tm_cfg "$u")
  while :; do
    tm_details "$u" "$cfg"
    ui_group "RUN"
    say "   1) Start    2) Stop    3) Restart    7) Turn autostart $(if tm_autostart "$u"; then echo OFF; else echo ON; fi)"
    ui_group "WATCH"
    say "   5) Live log    6) Live links    d) Diagnose (read-only health check)"
    ui_group "PATHS AND PORTS"
    if lb_supported "$cfg"; then
      say "   l) Load balancing (addresses, shares, live view)"
      if cfg_is_reverse "$cfg"; then say "   e) Paths (protocol and direction of each address)"; fi
    fi
    if tm_has_ports "$cfg"; then say "   p) Ports — user ports and where each one goes"; fi
    ui_group "SETTINGS"
    say "   4) Edit config ($(tm_editor_label)), applied when you close it"
    say "   8) Tuning of the kernel's network    a) Alerts (Telegram)"
    if tm_cert_side "$cfg"; then say "   c) Certificate (expiry, renewal check, renew now)"; fi
    ui_group "SERVICE"
    say "   u) Upgrade THIS tunnel (restarts only this one)"
    say "   9) Delete this tunnel (service, config and tun interface)"
    say "   0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      1) tm_start "$u" ;;
      2) tm_stop "$u" ;;
      3) tm_restart "$u" ;;
      4) tm_edit "$u" "$cfg" ;;
      5) tm_follow "$u" ;;
      6) tm_monitor "$u" "$cfg" ;;
      7) tm_toggle_autostart "$u" ;;
      8) tm_tune "$u" "$cfg" ;;
      p|P) tm_ports "$u" "$cfg" ;;
      l|L) tm_lb "$u" "$cfg" ;;
      e|E) if lb_supported "$cfg" && cfg_is_reverse "$cfg"; then LB_DIRTY=0; lb_set "$u" "$cfg"; else warn "Invalid choice."; fi ;;
      d|D) tm_doctor "$u" "$cfg" ;;
      c|C) tm_cert "$u" "$cfg" ;;
      u|U) upgrade "$u"; pause ;;
      a|A) tm_alerts "$u" "$cfg" ;;
      9) if tm_delete "$u"; then pause; return 0; fi ;;
      0|b|B|"") return 0 ;;
      *) warn "Invalid choice." ;;
    esac
  done
}

tunnel_manager(){
  local c
  TM_PEER_CACHE=()          # fresh peer probe on entry
  while :; do
    tm_list
    [ ${#TM_UNITS[@]} -gt 0 ] || { pause; return 0; }
    say ""; say "  Pick a tunnel number to manage it · r) Refresh · 0) Back"
    read -rp "Choose: " c </dev/tty || return 0
    case "$c" in
      0|b|B|q) return 0 ;;
      r|R|"") TM_PEER_CACHE=(); continue ;;          # Refresh: re-probe peers
      *[!0-9]*) warn "Invalid choice." ;;
      *) if [ "$c" -ge 1 ] && [ "$c" -le ${#TM_UNITS[@]} ]; then
           tm_tunnel_menu "${TM_UNITS[$((10#$c-1))]}"; TM_PEER_CACHE=()   # a tunnel action may change peer state
         else warn "There is no tunnel $c."; fi ;;
    esac
  done
}

# Keep a copy of this script as the `hs2-menu` command, so the menu works even
# when GitHub is unreachable (Iran side).
install_self(){
  local tmp; tmp=$(mktemp)
  # Prefer the script that is actually running (a local file we already trust),
  # so there is no network fetch and no window to swap the root-run hs2-menu.
  if [ -f "$0" ] && grep -q 'hs2 v3' "$0" 2>/dev/null; then
    cp "$0" "$tmp"
  elif curl -fsSL --connect-timeout 10 -o "$tmp" "$REPO_RAW/install.sh" 2>/dev/null && grep -q 'hs2 v3' "$tmp"; then
    # Fetched over the network (curl|bash: no local file). hs2-menu runs as
    # root, so verify it against the published install.sh.sha256 and fail CLOSED
    # — the same discipline the binary gets.
    local sraw swant sgot
    sraw=$(curl -fsSL --connect-timeout 10 "$REPO_RAW/install.sh.sha256" 2>/dev/null || true)
    swant=$(printf '%s' "$sraw" | grep -oE '[0-9a-fA-F]{64}' | head -1 | tr 'A-F' 'a-f' || true)
    sgot=$(sha256sum "$tmp" | cut -d' ' -f1)
    if [ -z "$swant" ] || [ "$sgot" != "$swant" ]; then
      rm -f "$tmp"
      warn "install.sh could not be verified against install.sh.sha256 — hs2-menu not installed. Re-run 'bash install.sh' from a trusted copy to add the menu shortcut."
      return 0
    fi
  else
    rm -f "$tmp"; return 0
  fi
  install -m755 "$tmp" "$MENU_BIN"; rm -f "$tmp"
  # hs2-menu-lb: the live load-balancing screen in one word (exec hs2-menu lb)
  printf '#!/bin/bash
# hs2: the live load-balancing screen (hs2-menu lb [tunnel] [--once] [--view V])
exec %s lb "$@"
' "$MENU_BIN" > "$MENU_LB_BIN.tmp" && chmod 755 "$MENU_LB_BIN.tmp" && mv -f "$MENU_LB_BIN.tmp" "$MENU_LB_BIN" || rm -f "$MENU_LB_BIN.tmp"
  return 0
}

# ---------- backup & restore -------------------------------------------------
# A backup is one tar.gz holding everything hs2 installs: config, service unit,
# binary, kernel tuning and the TLS cert the config points to (the whole
# letsencrypt lineage when it is a certbot cert, so renewal keeps working).
BACKUP_DIR=/root/hs2-backups

cfg_field(){ # key -> value of a "key": "value" string field in $CFG
  # Never fails: a missing file or key yields "" (under set -e + pipefail a
  # failing grep here would silently end the whole script, e.g. in restore
  # right after an uninstall).
  { grep -o "\"$1\"[[:space:]]*:[[:space:]]*\"[^\"]*\"" "$CFG" 2>/dev/null || true; } | head -1 | sed 's/.*"\([^"]*\)"$/\1/'
}

backup(){
  local units u c p d q f meta items=()
  units=$(tm_units)
  [ -n "$units" ] || { warn "Nothing to back up (no hs2 tunnel on this server)."; return 0; }
  mkdir -p "$BACKUP_DIR"; chmod 700 "$BACKUP_DIR"
  f="$BACKUP_DIR/hs2-$(hostname -s 2>/dev/null || echo host)-$(date +%Y%m%d-%H%M%S).tar.gz"
  # Every tunnel: its unit, its config (+ the .prev the editor keeps) and the
  # certificate it uses — the whole letsencrypt lineage when it is a certbot
  # cert, so renewal keeps working after a restore.
  for u in $units; do
    [ -f "$UNIT_DIR/$u.service" ] && items+=("${UNIT_DIR#/}/$u.service")
    # its drop-ins too: an ExecStart/-c override there is part of how it runs
    [ -d "$UNIT_DIR/$u.service.d" ] && items+=("${UNIT_DIR#/}/$u.service.d")
    c=$(tm_cfg "$u")
    for p in "$c" "$c.prev"; do [ -n "$c" ] && [ -f "$p" ] && items+=("${p#/}"); done
    for p in "$(jget "$c" cert_file)" "$(jget "$c" key_file)"; do
      [ -n "$p" ] || continue
      case "$p" in
        /etc/letsencrypt/live/*)
          d=$(echo "$p" | cut -d/ -f5)
          for q in "/etc/letsencrypt/live/$d" "/etc/letsencrypt/archive/$d" "/etc/letsencrypt/renewal/$d.conf"; do
            [ -e "$q" ] && items+=("${q#/}")
          done ;;
        *) [ -e "$p" ] && items+=("${p#/}") ;;
      esac
    done
  done
  for p in "$BIN" /etc/sysctl.d/99-hs2.conf; do [ -e "$p" ] && items+=("${p#/}"); done
  [ ${#items[@]} -gt 0 ] || { warn "Nothing to back up."; return 0; }
  # Dedupe (cert and key share a lineage) and write a human-readable summary.
  mapfile -t items < <(printf '%s\n' "${items[@]}" | sort -u)
  meta=$(mktemp -d)
  {
    echo "hs2 backup $(date -Is) on $(hostname)"
    "$BIN" version 2>/dev/null || true
    for u in $units; do
      c=$(tm_cfg "$u")
      echo "$u: $(unit_desc "$u") · iface=$(jget "$c" iface) tun=$(jget "$c" local_cidr) · service $(systemctl is-active "$u" 2>/dev/null || true)"
    done
  } > "$meta/hs2-backup-info.txt"
  tar -czf "$f" -C / "${items[@]}" -C "$meta" hs2-backup-info.txt || { rm -rf "$meta"; die "backup failed"; }
  rm -rf "$meta"; chmod 600 "$f"
  ok "Backup saved: $f"
  tar -tzf "$f" | sed 's/^/     /' >&2
  prune_backups
  echo "$f"
}

# prune_backups keeps the newest $BACKUP_KEEP backups (HS2_KEEP_BACKUPS, default
# 10). Every setup, upgrade and uninstall saves one and each holds the tunnel
# key, so without a limit they pile up (dozens after a few weeks of testing).
BACKUP_KEEP=${HS2_KEEP_BACKUPS:-10}
prune_backups(){
  local n=0 f old=()
  case "$BACKUP_KEEP" in ''|*[!0-9]*|0) return 0 ;; esac
  # mapfile (not `for f in $old`): read whole lines into an array so a backup
  # path with a space or glob char in it (an odd hostname) is never word-split
  # or glob-expanded.
  mapfile -t old < <(ls -1t "$BACKUP_DIR"/hs2-*.tar.gz 2>/dev/null | tail -n +$((BACKUP_KEEP + 1)))
  # Guard the empty case (the normal one: fewer than KEEP backups): expanding an
  # empty array as "${old[@]}" under set -u aborts on bash < 4.4 (CentOS 7 etc.),
  # and backup()/auto_backup run this before every setup. Same guard as tm_list.
  [ ${#old[@]} -gt 0 ] || return 0
  for f in "${old[@]}"; do [ -n "$f" ] && rm -f "$f" && n=$((n + 1)); done
  [ "$n" = 0 ] || info "Removed $n old backup(s); the newest $BACKUP_KEEP are kept in $BACKUP_DIR."
  return 0
}

# restore FILE: put back every tunnel in the backup, exactly as saved. Tunnels
# added after the backup was made are not in it and are left running as they
# are. A backup from before named tunnels holds just "hs2" — same path.
restore(){
  local f="${1:-}" list units u c ifc fails=0 ans=""
  if [ -z "$f" ]; then
    f=$(ls -1t "$BACKUP_DIR"/hs2-*.tar.gz 2>/dev/null | head -1)
    [ -n "$f" ] || die "no backups in $BACKUP_DIR"
    info "Backups (newest first):"; ls -1t "$BACKUP_DIR"/hs2-*.tar.gz | sed 's/^/   /' >&2
    # read -p prints its prompt on stderr, so stderr must stay visible here.
    if [ -r /dev/tty ]; then
      read -rp "Restore which file? (Enter = newest) [$f]: " ans </dev/tty || true
      f=${ans:-$f}
    fi
  fi
  [ -f "$f" ] || die "backup not found: $f"
  list=$(tar -tzf "$f" 2>/dev/null || true)
  # The tunnels in the backup = its hs2 unit files. (Plain sed, never grep -q:
  # an early exit would kill tar with SIGPIPE and pipefail would call a good
  # backup bad.)
  units=$(printf '%s\n' "$list" | sed -n 's#^.*systemd/system/\(hs2[a-z0-9-]*\)\.service$#\1#p' | sort -u)
  if [ -z "$units" ] && printf '%s\n' "$list" | grep -Fx "${CFG_DIR#/}/config.json" >/dev/null; then units=hs2; fi
  [ -n "$units" ] || die "$f is not an hs2 backup (no tunnel inside)."
  # `|| true`: an older backup has no hs2-backup-info.txt, so tar exits non-zero
  # and under pipefail+set -e that would abort the whole restore before it began.
  hr; info "Restoring $f"; { tar -xzOf "$f" hs2-backup-info.txt 2>/dev/null | sed 's/^/   /' >&2; } || true; hr
  info "Tunnels in this backup: $(echo $units)"
  for u in $(tm_units); do
    printf '%s\n' "$units" | grep -Fqx "$u" || info "$u is not in this backup — left as it is."
  done
  # Take the backed-up tunnels down (and their interfaces: the restored config
  # may use another name) before files are replaced; the safety net starts them
  # again if anything below fails.
  for u in $units; do
    unit_exists "$u" || continue
    HS2_STOPPED_UNITS="$HS2_STOPPED_UNITS $u"
    c=$(tm_cfg "$u"); ifc=$(cfg_tun_iface "$c")
    systemctl stop "$u" 2>/dev/null || true
    [ -n "$ifc" ] && ip link del "$ifc" 2>/dev/null || true
  done
  for u in $units; do unit_unmask "$u"; done   # else a restored unit file lands on a /dev/null symlink
  # Clean-break guard: this backup carries the hs2 binary from when it was made.
  # If OTHER tunnels (not in this backup) are on this server and that binary
  # differs from the one installed now, extracting it would DOWNGRADE the shared
  # binary under them and break their link (both ends must match) on the next
  # restart — so keep the installed binary in that case.
  local binex="" tmpbin other=0
  for u in $(tm_units); do printf '%s\n' "$units" | grep -Fqx "$u" || other=1; done
  if [ "$other" = 1 ] && printf '%s\n' "$list" | grep -Fqx "${BIN#/}"; then
    # mktemp must not be a bare command under set -e (a failure would abort the
    # whole restore); on failure skip the check and extract normally.
    tmpbin=$(mktemp 2>/dev/null) || tmpbin=""
    if [ -n "$tmpbin" ] && tar -xzOf "$f" "${BIN#/}" >"$tmpbin" 2>/dev/null && [ -s "$tmpbin" ] \
       && [ -x "$BIN" ] && ! cmp -s "$tmpbin" "$BIN"; then
      warn "This backup's hs2 binary differs from the installed one, and other tunnels here are not"
      warn "in this backup — keeping the installed binary so they are not downgraded (clean break)."
      binex="--exclude=${BIN#/}"
    fi
    [ -n "$tmpbin" ] && rm -f "$tmpbin"
  fi
  if [ -n "$binex" ]; then
    tar -xzf "$f" -C / --exclude=hs2-backup-info.txt "$binex" || die "extract failed"
  else
    tar -xzf "$f" -C / --exclude=hs2-backup-info.txt || die "extract failed"
  fi
  systemctl daemon-reload
  # An old backup can carry the static /etc/sysctl.d/99-hs2.conf. With a binary
  # that tunes the kernel itself at every start (`hs2 tune`) that file is a
  # stale second source that wins at boot — tune_kernel removes it on install,
  # so a restore must not bring it back. Only a binary without `tune` needs it.
  if [ -f /etc/sysctl.d/99-hs2.conf ]; then
    if "$BIN" tune -h >/dev/null 2>&1; then
      rm -f /etc/sysctl.d/99-hs2.conf
      info "Old static kernel-tuning file not restored: this hs2 tunes the kernel itself at start."
    else
      sysctl -p /etc/sysctl.d/99-hs2.conf >/dev/null 2>&1 || true
    fi
  fi
  for u in $units; do
    use_unit "$u"
    if [ ! -f "$SVC" ] && [ -f "$CFG" ]; then   # a very old backup without the unit
      if grep -q '"mode"[[:space:]]*:[[:space:]]*"dial"' "$CFG"; then write_service iran; else write_service kharej; fi
    fi
    systemctl enable "$u" >/dev/null 2>&1 || true
    if restart_unit "$u"; then ok "$u restored and running."
    else err "$u failed to start after restore. Last log:"; journalctl -u "$u" -n 20 --no-pager >&2 || true; fails=$((fails + 1)); fi
  done
  ok "Binary: $("$BIN" version 2>/dev/null)"
  [ "$fails" = 0 ] || bail
  ok "Autostart on boot: ON"
}

# migrate_config brings an older install's config and system state up to date on
# upgrade, without disturbing anything the operator has hand-tuned:
#   - the parallel-link pool moves to the new adaptive envelope, but ONLY when it
#     is still exactly an old default line (hand-edited values are left alone);
#   - the old static sysctl file is removed (hs2 now tunes at runtime) and BBR is
#     made available for boot;
#   - existing Let's Encrypt renewals switch to hot-reload + 30-day renewal.
migrate_config(){
  local changed=""
  local olds=(
    '"min_links": 4, "max_links": 16, "per_link": 50,'
    '"min_links": 8, "max_links": 16, "per_link": 8,'
  )
  # A fixed 32 here on purpose: this upgrades only the two pre-adaptive lines
  # above, exactly as it always did; it never moves an existing tunnel onto the
  # auto ceiling (the operator opts in from the Link pool menu).
  local new="\"min_links\": $LINK_MIN, \"max_links\": 32, \"per_link\": $LINK_PER,"
  local o
  for o in "${olds[@]}"; do
    if grep -qF "$o" "$CFG"; then
      # sed with | delimiter; the pattern has no | so this is safe.
      sed -i "s|$(printf '%s' "$o" | sed 's/[.[\*^$/]/\\&/g')|$new|" "$CFG"
      changed=1
    fi
  done
  [ -n "$changed" ] && ok "Adaptive link pool updated to $LINK_MIN–32 (auto-sized; was a fixed default). For a ceiling that follows this server's hardware, choose 'auto' in the Link pool menu."

  # Old tun configs keep working as they are: the classic L3-over-multi-link-TLS
  # (carrier l3mtcp) and the single-carrier udp/auto TUN are unchanged in the new
  # binary, so an upgrade never rewrites them — a datagram-tun cutover changes the
  # wire protocol and must be done on BOTH servers at once, so it is never forced
  # here. Just let the operator know the new option exists. (Detected, not changed.)
  local car ifc
  car=$(cfg_field carrier); ifc=$(cfg_field iface)
  if [ "$car" = reality ]; then
    warn "This tunnel uses the OLD experimental carrier \"reality\" (replayable by an active prober, unlimited relay to cover_addr). It keeps running; move it to l3mtcp/mtcp/tls with the Reality front (hs2 reality front). hs2 doctor shows the same warning."
  fi
  if [ "$car" = l3mtcp ] || [ "$car" = l3 ]; then
    info "This is a classic tun over multi-link TLS (l3mtcp) — still supported and unchanged."
    info "New: a datagram tun (udp/icmp/gre/ipip/ipx, no TCP-in-TCP) is available. To switch, reconfigure BOTH servers (menu → Iran/Kharej → tun) with the same encapsulation."
  elif { [ "$car" = udp ] || [ "$car" = auto ]; } && [ -n "$ifc" ] && grep -q '"local_cidr"' "$CFG" 2>/dev/null; then
    info "This is a single-carrier $car TUN — still supported and unchanged."
    info "New: the datagram tun (carrier dgtun) runs a self-sizing POOL of $car carriers with the autopilot and optional user-port forwarding. To switch, reconfigure BOTH servers (menu → tun → $car)."
  fi

  # Give an existing builtin-cover tunnel a per-install cover_seed so its cover
  # page stops being byte-identical to every other install (one known sha256
  # used to find them all). Only when it uses the builtin cover and has no seed
  # yet; a custom backend_addr is left alone. Independent of the shared key.
  # Handle both the "builtin", (installer form, trailing comma) and the
  # "builtin" (hand-written, last field, no comma) shapes, and ONLY report
  # success once the seed is actually in the file — the guard and the edit must
  # agree, or the message lies and the block re-fires on every upgrade.
  if ! grep -q '"cover_seed"' "$CFG" 2>/dev/null; then
    local _cs _snap _preok=0 _canval=0; _cs=$(openssl rand -hex 16)
    # Edit on a snapshot and keep it only if it still validates — the in-place
    # sed should never corrupt a well-formed config, but a config that checked
    # OK before must still check OK after (if it was already failing, for an
    # unrelated reason, we neither guard nor blame this edit). $BIN is the
    # just-installed new binary here (install_binary runs before this loop);
    # when it is not runnable (e.g. a sourced-core unit test), fall back to
    # trusting the regex, which cannot corrupt a well-formed config.
    if [ -x "${BIN:-}" ] || command -v "${BIN:-}" >/dev/null 2>&1; then
      _canval=1
      "$BIN" check -c "$CFG" >/dev/null 2>&1 && _preok=1
    fi
    _snap=$(mktemp "$CFG_DIR/.hs2-cover.XXXXXX") && cp "$CFG" "$_snap"
    if grep -qE '"backend_addr":[[:space:]]*"builtin",' "$CFG" 2>/dev/null; then
      sed -i "s|\(\"backend_addr\":[[:space:]]*\"builtin\",\)|\1 \"cover_seed\": \"$_cs\",|" "$CFG"
    elif grep -qE '"backend_addr":[[:space:]]*"builtin\"[[:space:]]*$' "$CFG" 2>/dev/null; then
      # builtin is the last field (no trailing comma): add one after it so the
      # new seed can follow, and the seed itself ends the object (no comma).
      sed -i "s|\(\"backend_addr\":[[:space:]]*\"builtin\"\)[[:space:]]*\$|\1, \"cover_seed\": \"$_cs\"|" "$CFG"
    fi
    if grep -q '"cover_seed"' "$CFG" 2>/dev/null; then
      if [ "$_canval" = 1 ] && [ "$_preok" = 1 ] && ! "$BIN" check -c "$CFG" >/dev/null 2>&1; then
        cp "$_snap" "$CFG"   # the edit broke validation — undo it, leave the tunnel's config as it was
        warn "Skipped the cover-page seed migration (it would not validate) — config left unchanged."
      else
        ok "Cover page is now unique to this install (per-install seed added)."
      fi
    fi
    rm -f "$_snap"
  fi

  # hs2 now owns tuning at runtime — drop the old static file, keep BBR for boot.
  if [ -f /etc/sysctl.d/99-hs2.conf ]; then
    rm -f /etc/sysctl.d/99-hs2.conf
    info "Removed the old /etc/sysctl.d/99-hs2.conf — hs2 now applies RAM/CPU-aware tuning at startup."
  fi
  modprobe tcp_bbr 2>/dev/null || true
  echo tcp_bbr > /etc/modules-load.d/hs2.conf 2>/dev/null || true

  # Point the certbot renewal of the certificate THIS tunnel uses at reload +
  # 30-day window. Other certbot lineages on the box (a panel's own certificate,
  # say) are not ours and are left alone.
  # NB: written with `if`, never `grep … && …` as the last command of a loop or
  # function: under set -e a non-matching last lineage used to end the whole
  # upgrade silently — after the service had been stopped for the new binary.
  local d conf
  for conf in /etc/letsencrypt/renewal/*.conf; do
    [ -f "$conf" ] || continue
    d=$(basename "$conf" .conf)
    if grep -q "/etc/letsencrypt/live/$d/" "$CFG" 2>/dev/null; then
      configure_renewal "$d"
    fi
  done
  return 0
}

# Before anything replaces an existing install, keep a copy to roll back to.
auto_backup(){
  [ -n "$(tm_units)" ] || return 0
  info "Existing hs2 tunnel(s) found — backing them up first (restore: bash install.sh restore)."
  backup >/dev/null
}

# Upgrade in place: new binary, and the chosen tunnel(s) restarted on it with
# their own config and hs2:// link unchanged (each is checked, and reconnects
# checked). With a tunnel name it upgrades only that one; with none, all of
# them. Either way the user sees the exact restart list and confirms first — a
# restart briefly drops that tunnel's traffic, which matters on a busy tunnel.
# heal_alert_units: an older upgrade (rel52 and before) rewrote
# hs2-alert-<unit>.service (the alert check, a oneshot) as a TUNNEL unit — a
# second `hs2 run -c` on the same config as <unit>, running beside the real
# tunnel. Such a unit (named hs2-alert-X, running X's own config) is put back
# as the alert check.
heal_alert_units(){
  local f n x c
  for f in "$UNIT_DIR"/hs2-alert-*.service; do
    [ -f "$f" ] || continue
    grep -qE '^ExecStart=[^ ]+ run -c ' "$f" || continue
    n=$(basename "$f" .service); x=${n#hs2-alert-}
    [ -f "$UNIT_DIR/$x.service" ] || continue
    c=$(tm_cfg "$n"); [ -n "$c" ] && [ "$c" = "$(tm_cfg "$x")" ] || continue
    warn "$n ran a second copy of tunnel $x (left by an older upgrade) — it is the alert check again."
    systemctl disable --now "$n.service" >/dev/null 2>&1 || true
    alert_enable "$x" "$c"
  done
  return 0
}

# fix_perms (sec370): hs2's own files hold the tunnel keys (configs, cert keys,
# alert.conf's token, the config history) or show the topology (/run/hs2):
# dirs 0700, files owner-only. New releases write them so; this tightens files
# left by older ones. Symlinks are not followed; the ACME webroot (public
# challenge tokens) is left alone. HS2_KEEP_PERMS=1 skips it; HS2_RUN_SHARED=1
# (or the marker /run/hs2/run-shared a shared daemon leaves) leaves /run/hs2
# and the stats-*.json files as they are.
# b376 limits: chmod(1) has no fd form, so between find's check and chmod a
# user who can write in a still group/other-writable hs2 dir could swap an
# entry (or a dir in its path) for a symlink and redirect one chmod. Only
# hs2's own root-owned dirs are walked, they are tightened first, and
# `hs2 doctor --perms-fix` (fd based, never follows) closes the rest.
fix_perms(){
  [ "${HS2_KEEP_PERMS:-}" = 1 ] && return 0
  local d shared="${HS2_RUN_SHARED:-}" skip=()
  # b376: a daemon run with HS2_RUN_SHARED=1 from its unit leaves this marker
  [ -f "${RUN_SHARED_MARK:-/run/hs2/run-shared}" ] && [ ! -L "${RUN_SHARED_MARK:-/run/hs2/run-shared}" ] && shared=1
  for d in ${PERM_DIRS:-/etc/hs2 /var/lib/hs2 /run/hs2}; do
    [ "$d" = /run/hs2 ] && [ "$shared" = 1 ] && continue
    # the shared 24 h stats stay 0644: only /var/lib/hs2/stats-*.json, the
    # same as the Go side (b378; not in other dirs or subdirs)
    skip=(-false); [ "$shared" = 1 ] && [ "$d" = "${VARLIB_DIR:-/var/lib/hs2}" ] && skip=(-path "$d/stats-*.json" ! -path "$d/*/*")
    { [ -d "$d" ] && [ ! -L "$d" ]; } || continue
    # -P: find never follows a symlink, and -type d/f/s never matches one;
    # dirs go first, so by the file pass no other user can swap entries in.
    find -P "$d" -xdev -path "$ACME_WEBROOT" -prune -o -type d ! -type l -perm /077 -exec chmod 700 -- {} + 2>/dev/null || true
    find -P "$d" -xdev -path "$ACME_WEBROOT" -prune -o \( "${skip[@]}" \) -prune -o \( -type f -o -type s \) ! -type l -perm /077 -exec chmod go-rwx -- {} + 2>/dev/null || true
  done
  return 0
}

upgrade(){ # [tunnel]
  local all units u role fails=0 a
  heal_alert_units
  all=$(tm_units)
  [ -n "$all" ] || die "hs2 is not installed on this server (no tunnel). Run without 'upgrade' to install."
  if [ -n "${1:-}" ]; then
    u=$(norm_unit "$1") || die "bad tunnel name: $1"
    unit_exists "$u" || die "no such tunnel on this server: $u (open the Tunnel manager to list them)."
    units="$u"
  else
    units="$all"
  fi
  hr; info "Upgrade hs2 — the latest binary, then RESTART these tunnel(s):"
  for u in $units; do say "     • $u — $(unit_desc "$u")"; done
  say "   A restart briefly drops that tunnel's traffic (a few seconds)."
  if [ "$units" != "$all" ]; then
    # The binary is one shared file; replacing it moves every tunnel to the new
    # build on ITS next restart. We only restart the chosen one now, but the
    # others are no longer pinned to the old build — say so plainly.
    warn "This replaces the shared binary. Other tunnels keep running the current"
    warn "build until they are restarted (a crash, a reboot, or their own upgrade)."
  fi
  # Unattended runs (CI, cron, curl|bash with no tty) set HS2_YES=1 to proceed;
  # otherwise a missing tty skips the read and the empty default CANCELS — a
  # restart is never kicked off without a yes.
  if [ "${HS2_YES:-}" = 1 ]; then a=y
  else
    # Print the prompt ourselves so the 2>/dev/null (no-tty skip) cannot hide it
    # and leave the operator at a blank cursor — see the matching note in
    # install_binary.
    printf '%s' "Proceed? [y/N]: " >&2
    read -r a </dev/tty 2>/dev/null || a=n
  fi
  case "$a" in [yY]|[yY][eE][sS]) ;; *) warn "Upgrade cancelled — nothing changed."; return 0 ;; esac
  hr
  auto_backup
  install_prereqs
  install_binary force
  fix_perms
  for u in $units; do
    use_unit "$u"
    echo >&2; info "Tunnel $u"
    if [ ! -f "$CFG" ]; then warn "$u: its config $CFG is missing — skipped (delete it in the Tunnel manager)."; continue; fi
    migrate_config
    # Old installs have an older unit: rewrite it (same config path) and make
    # sure it starts on boot.
    role=kharej; grep -q '"mode"[[:space:]]*:[[:space:]]*"dial"' "$CFG" && role=iran
    write_service "$role"
    dropin_exec_sync "$u"
    systemctl enable "$u" >/dev/null 2>&1 || true
    if restart_unit "$u"; then
      running_exe_ok "$u" || { fails=$((fails + 1)); continue; }
      ok "$u upgraded and running (autostart: $(systemctl is-enabled "$u" 2>/dev/null || true))."
      if ! verify_tunnel "$CFG" "${HS2_VERIFY_SECS:-60}"; then
        warn "$u has not reconnected yet. If the OTHER server still runs the old version, upgrade it"
        warn "too — it reconnects then. If both are upgraded and it stays down: journalctl -u $u -n 40 --no-pager"
      fi
    else
      err "$u failed to start after the upgrade. Last log:"
      journalctl -u "$u" -n 20 --no-pager >&2 || true
      fails=$((fails + 1))
    fi
  done
  echo >&2
  # Sweep echo-guard rules left by daemons that are no longer running (keyed on
  # a dead PID). Safe in a partial upgrade too: a tunnel still on the old build
  # has a live PID, so its rule is kept.
  kernel_cleanup
  [ "$fails" = 0 ] || { err "$fails tunnel(s) did not start — see above."; bail; }
  ok "hs2 upgraded. Upgrade the OTHER server(s) too (both sides of a tunnel must match)."
  info "Tunnel manager: run  hs2-menu  → 3"
}

# ---------- the new menu (menu redesign M2-M6; the default since M7) ---------
# A bare `hs2-menu` opens it (M7: the full lab test passed); `hs2-menu
# --classic`, HS2_MENU=classic or "default_menu=classic" in menu.conf (Menu
# settings → 4) open the classic menu above, which stays reachable (also "c"
# in the new menu). The new menu is a thin shell: the live dashboard
# and the header are rendered by `hs2 dashboard`; items 2-5 still open the
# classic screens (M3-M5 replace them).
MENU_CONF=$CFG_DIR/menu.conf
NM_LANG=en; NM_MODE=simple; NM_COLOR=on
mc_get(){ { sed -n "s/^$1=//p" "$MENU_CONF" 2>/dev/null || true; } | tail -1; }
mc_set(){ # key value — atomic rewrite, other keys kept
  local tmp
  mkdir -p "$(dirname "$MENU_CONF")"
  tmp=$(mktemp "$MENU_CONF.XXXXXX") || return 1
  { { grep -v "^$1=" "$MENU_CONF" 2>/dev/null || true; }; echo "$1=$2"; } > "$tmp"
  chmod 644 "$tmp"; mv -f "$tmp" "$MENU_CONF"
}
nm_utf8(){ case "${LC_ALL:-${LC_CTYPE:-${LANG:-}}}" in *[Uu][Tt][Ff]-8*|*[Uu][Tt][Ff]8*) return 0 ;; esac; return 1; }
nm_load(){
  NM_LANG=$(mc_get lang); case "$NM_LANG" in fa|en) ;; *) NM_LANG=en ;; esac
  nm_utf8 || NM_LANG=en                       # Persian needs a UTF-8 terminal
  NM_MODE=$(mc_get mode); case "$NM_MODE" in simple|advanced) ;; *) NM_MODE=simple ;; esac
  NM_COLOR=$(mc_get color); case "$NM_COLOR" in on|off) ;; *) NM_COLOR=on ;; esac
  [ -n "${NO_COLOR:-}" ] && NM_COLOR=off
  if [ "$NM_COLOR" = off ]; then C_G=; C_R=; C_Y=; C_B=; C_D=; C_0=; HS2_NOCOLOR=1; else HS2_NOCOLOR=; fi
  HS2_DOCTOR_LANG=$NM_LANG
}
nm_t(){ if [ "$NM_LANG" = fa ]; then printf '%s' "$2"; else printf '%s' "$1"; fi; }
nm_pause(){ read -rp "$(nm_t "Press Enter to continue… " "برای ادامه Enter بزنید… ")" _ </dev/tty || true; }
nm_has_dash(){ [ -x "$BIN" ] && "$BIN" dashboard --header --width 40 >/dev/null 2>&1; }
nm_dash_flags(){ printf -- '--lang %s' "$NM_LANG"; [ "$NM_COLOR" = off ] && printf ' --color off'; return 0; }

nm_header(){
  local h=""
  # shellcheck disable=SC2046
  if [ -x "$BIN" ]; then h=$("$BIN" dashboard --header $(nm_dash_flags) --color "$([ "$NM_COLOR" = on ] && [ -t 2 ] && echo on || echo off)" 2>/dev/null || true); fi
  if [ -z "$h" ]; then
    local n; n=$(tm_units | grep -c . || true)
    h="$(hostname -s 2>/dev/null || echo server) · $n $(nm_t "tunnel(s)" "تونل")"
  fi
  say ""; say " $h"
}

# nm_pick_unit: sets NM_U/NM_CFG (one tunnel: that one; several: asks).
nm_pick_unit(){
  local units=() c i=1 u
  mapfile -t units < <(tm_units)
  if [ ${#units[@]} -eq 0 ]; then warn "$(nm_t "No tunnel on this server yet — set one up in 2) Tunnels." "هنوز تونلی روی این سرور نیست — از ۲) تونل‌ها بسازید.")"; return 1; fi
  if [ ${#units[@]} -eq 1 ]; then NM_U=${units[0]}; NM_CFG=$(tm_cfg "$NM_U"); return 0; fi
  for u in "${units[@]}"; do say "   $i) $u — $(unit_desc "$u")"; i=$((i + 1)); done
  read -rp "$(nm_t "Which tunnel? " "کدام تونل؟ ")" c </dev/tty || return 1
  case "$c" in ''|*[!0-9]*) return 1 ;; esac
  [ "$c" -ge 1 ] && [ "$c" -le ${#units[@]} ] || return 1
  NM_U=${units[$((10#$c-1))]}; NM_CFG=$(tm_cfg "$NM_U")
}

# The admin lock (hs2 config lock, menu M1) is held while an edit screen is
# open, so two admins never change the same server at once; hs2 apply and
# hs2 rollback run from here see HS2_LOCK_PID and share it. An older binary
# without the lock just goes on.
nm_lock(){
  local out a
  export HS2_LOCK_PID=$$
  [ -x "$BIN" ] || return 0
  if out=$("$BIN" config lock --pid $$ --lang "$NM_LANG" 2>&1); then return 0; fi
  case "$out" in *"unknown command"*|*usage*|*"flag provided"*) return 0 ;; esac
  warn "$out"
  read -rp "$(nm_t "Break the other admin's lock? [y/N]: " "قفل مدیر دیگر شکسته شود؟ [y/N]: ")" a </dev/tty || a=n
  case "$a" in [yY]*) "$BIN" config lock --pid $$ --force >/dev/null 2>&1 || true; return 0 ;; esac
  return 1
}
nm_unlock(){ [ -x "$BIN" ] && "$BIN" config unlock --pid $$ >/dev/null 2>&1; return 0; }
nm_edit(){ # screen function and its args, run under the admin lock
  nm_lock || return 0
  "$@" || true
  nm_unlock
}
nm_soon(){ # milestone
  say "  ${C_Y}$(nm_t "[preview] The redesigned screen arrives in $1 — this opens the classic screen for now." "[پیش‌نمایش] صفحهٔ جدید در $1 می‌آید — فعلاً صفحهٔ کلاسیک باز می‌شود.")${C_0}"
}

nm_dashboard(){
  if ! nm_has_dash; then
    warn "$(nm_t "This hs2 binary has no live dashboard yet — showing the classic status. Upgrade in 8) Maintenance." "این باینری داشبورد زنده ندارد — وضعیت کلاسیک نمایش داده می‌شود. از ۸) نگهداری به‌روز کنید.")"
    status; nm_pause; return 0
  fi
  # shellcheck disable=SC2046
  "$BIN" dashboard $(nm_dash_flags) </dev/tty || true
  return 0
}

# Screen 2 "Tunnels" (menu M3). The logic lives in `hs2 tunnel …` (Go); this
# screen only renders its output and passes the choices through. A binary
# without `hs2 tunnel` falls back to the classic tunnel manager / setup.
nm_has_tunnel(){ [ -x "$BIN" ] && "$BIN" tunnel list >/dev/null 2>&1; }
nm_tunnels_classic(){
  local c
  nm_soon M3
  say "   1) $(nm_t "Tunnel manager (list · start/stop · edit · logs · delete)" "مدیر تونل (فهرست · شروع/توقف · ویرایش · لاگ · حذف)")"
  say "   2) $(nm_t "New tunnel — Kharej (foreign server)" "تونل جدید — خارج")"
  say "   3) $(nm_t "New tunnel — Iran" "تونل جدید — ایران")"
  say "   0) $(nm_t Back بازگشت)"
  read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
  case "$c" in
    1) nm_edit tunnel_manager ;;
    2) nm_lock && { setup_kharej; exit 0; } ;;
    3) nm_lock && { setup_iran; exit 0; } ;;
  esac
  return 0
}
nm_tun(){ "$BIN" tunnel "$@" --lang "$NM_LANG" </dev/tty || true; }  # never trips set -e
# nm_join CODE (sec370): the code holds the shared key, so it goes to hs2 on
# fd 3 (--code-file /dev/fd/3), never in argv where ps and /proc show it. An
# older binary without --code-file gets it in argv as before.
# b376: the help text is captured first, then matched: `--help | grep -q`
# under pipefail could flip to the argv path on a SIGPIPE.
nm_join(){
  local h
  h=$("$BIN" tunnel join --help 2>&1) || true
  if [[ "$h" == *-code-file* ]]; then
    "$BIN" tunnel join --code-file /dev/fd/3 --lang "$NM_LANG" 3<<<"$1" </dev/tty || true
  else
    nm_tun join "$1"
  fi
}
nm_tunnels(){
  local c u code
  if [ ! -x "$BIN" ]; then
    # A fresh server: install the binary first, so the wizard (not the
    # classic setup screens) builds the first tunnel. A subshell: a failed
    # download dies there and the menu stays.
    read -rp "$(nm_t "hs2 is not installed on this server yet — install it now? [Y/n]: " "hs2 هنوز روی این سرور نصب نیست — الان نصب شود؟ [Y/n]: ")" c </dev/tty || c=n
    case "$c" in [nN]*) ;; *) nm_lock && { ( install_binary ) || true; nm_unlock; } ;; esac
  fi
  if ! nm_has_tunnel; then nm_tunnels_classic; return 0; fi
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "Tunnels" "تونل‌ها")${C_0}"; hr
    "$BIN" tunnel list --lang "$NM_LANG" >&2 2>/dev/null || true
    echo >&2
    say "   n) $(nm_t "New tunnel (wizard)" "تونل جدید (راهنمای گام‌به‌گام)")"
    [ "$NM_MODE" = advanced ] && say "   a) $(nm_t "New tunnel — advanced (dgtun udp/icmp, name, MTU, source IP)" "تونل جدید — پیشرفته (dgtun udp/icmp، نام، MTU، IP مبدأ)")"
    say "   j) $(nm_t "Join with a connection code from the other server" "پیوستن با کد اتصال سرور مقابل")"
    say "   #) $(nm_t "Number of a tunnel: manage it" "شمارهٔ تونل: مدیریت آن")"
    say "   c) $(nm_t "Classic setup screens" "صفحه‌های راه‌اندازی کلاسیک")"
    say "   0) $(nm_t Back بازگشت)"
    read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
    case "$c" in
      0|"") return 0 ;;
      n|N) nm_lock && { nm_tun create; nm_unlock; nm_pause; } ;;
      a|A) nm_lock && { nm_tun create --advanced; nm_unlock; nm_pause; } ;;
      j|J) read -rp "$(nm_t "Paste the hs2:// code: " "کد hs2:// را بچسبانید: ")" code </dev/tty || code=""
           if [ -n "$code" ]; then nm_lock && { nm_join "$code"; nm_unlock; nm_pause; }; fi ;;
      c|C) nm_tunnels_classic ;;
      *[!0-9]*) warn "$(nm_t "Unknown choice." "گزینهٔ نامعتبر.")" ;;
      *) u=$("$BIN" tunnel list --names 2>/dev/null | sed -n "${c}p")
         if [ -n "$u" ]; then nm_tunnel_actions "$u"; else warn "$(nm_t "No tunnel #$c." "تونل شمارهٔ $c نیست.")"; fi ;;
    esac
  done
}
nm_tunnel_actions(){ # unit
  local u="$1" c kv
  while :; do
    echo >&2; hr; say " ${C_B}$u${C_0}"; hr
    say "   1) $(nm_t Start شروع)   2) $(nm_t Stop توقف)   3) $(nm_t Restart ری‌استارت)"
    say "   4) $(nm_t "Edit (network · transport · security · performance · LB) — safe apply" "ویرایش (شبکه · انتقال · امنیت · کارایی · LB) — اعمال امن")"
    say "   5) $(nm_t Logs لاگ‌ها)"
    say "   6) $(nm_t "Connection code for the other server" "کد اتصال برای سرور مقابل")"
    say "   7) $(nm_t "Clone code (recreate this side on another server)" "کد کلون (ساخت همین سمت روی سرور دیگر)")"
    say "   8) $(nm_t "Renew / migrate (backup, rebuild config, best local IP)" "تمدید / مهاجرت (پشتیبان، بازسازی پیکربندی، بهترین IP محلی)")"
    say "   9) $(nm_t "Delete (two-step confirm, backup first)" "حذف (تأیید دومرحله‌ای، اول پشتیبان)")"
    say "   0) $(nm_t Back بازگشت)"
    read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
    case "$c" in
      0|"") return 0 ;;
      1) nm_tun start -u "$u"; nm_pause ;;
      2) nm_lock && { nm_tun stop -u "$u"; nm_unlock; nm_pause; } ;;
      3) nm_lock && { nm_tun restart -u "$u"; nm_unlock; nm_pause; } ;;
      4) nm_tun edit -u "$u"
         read -rp "$(nm_t "key=value to change (Enter = none): " "کلید=مقدار برای تغییر (Enter = هیچ): ")" kv </dev/tty || kv=""
         if [ -n "$kv" ]; then nm_lock && { nm_tun edit -u "$u" --set "$kv"; nm_unlock; nm_pause; }; fi ;;
      5) nm_tun logs -u "$u" -n 60; nm_pause ;;
      6) nm_tun code -u "$u"; nm_pause ;;
      7) nm_tun clone -u "$u" --to-code; nm_pause ;;
      8) nm_lock && { nm_tun renew -u "$u" --pick-ip; nm_unlock; nm_pause; } ;;
      9) nm_lock && { nm_tun delete -u "$u"; nm_unlock; nm_pause; }
         "$BIN" tunnel list --names 2>/dev/null | grep -qx "$u" || return 0 ;;
    esac
  done
}
# Screen 3 "Load balancing & IPs" (menu M4). The logic lives in `hs2 lb …`
# (Go); this screen renders its output and passes the choices through. Every
# change: semantic diff + safe apply (auto-rollback) under the admin lock. A
# binary without `hs2 lb` falls back to the classic LB screen.
nm_has_dir(){ "$BIN" version --features 2>/dev/null | grep -qE "^features:.* lbdir( |$)"; }   # l689
nm_has_via(){ "$BIN" version --features 2>/dev/null | grep -qE "^features:.* lbvia( |$)"; }   # TCP over UDP
nm_has_gre(){ "$BIN" version --features 2>/dev/null | grep -qE "^features:.* lbgre( |$)"; }   # ... and over GRE
# The tunnel itself may still run an older hs2 than this command: it would not
# know the setting.
nm_run_via(){ # unit [feature]
  local pid
  pid=$(systemctl show -p MainPID --value "$1" 2>/dev/null) || pid=""
  case "$pid" in ''|0) return 0 ;; esac
  "/proc/$pid/exe" version --features 2>/dev/null | grep -qE "^features:.* ${2:-lbvia}( |$)" && return 0
  if [ "${2:-}" = lbgre ]; then warn "$(nm_t "This tunnel still runs an older hs2 without GRE: upgrade the tunnel first." "این تانل هنوز نسخهٔ قدیمی‌تری اجرا می‌کند که GRE ندارد؛ اول خود تانل را ارتقا دهید.")"; nm_pause; return 1; fi
  warn "$(nm_t "This tunnel still runs an older hs2 without UDP: upgrade the tunnel first." "این تانل هنوز نسخهٔ قدیمی‌تری اجرا می‌کند که UDP ندارد؛ اول خود تانل را ارتقا دهید.")"
  nm_pause; return 1
}
nm_has_lb(){ [ -x "$BIN" ] && "$BIN" lb --supported >/dev/null 2>&1; }
nm_lbx(){ "$BIN" lb "$@" --lang "$NM_LANG" </dev/tty || true; }   # never trips set -e
nm_lb_classic(){
  nm_soon M4
  nm_pick_unit || return 0
  if lb_supported "$NM_CFG"; then nm_edit tm_lb "$NM_U" "$NM_CFG"
  else warn "$(nm_t "$NM_U's carrier has no load balancing (mtcp / l3mtcp only)." "حامل $NM_U لودبالانس ندارد (فقط mtcp / l3mtcp).")"; nm_pause; fi
  return 0
}
nm_ask(){ local __v; read -rp "$2" __v </dev/tty || __v=""; printf -v "$1" '%s' "$__v"; }
nm_lb(){
  local c ip w h ex
  if ! nm_has_lb; then nm_lb_classic; return 0; fi
  nm_pick_unit || return 0
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "Load balancing & IPs" "لودبالانس و IPها") — $NM_U${C_0}"; hr
    nm_lbx show -u "$NM_U"
    say "   l) $(nm_t "Live view (every 3 s: health, share, traffic, loss, RTT, MTU, cuts — keys p m k h)" "نمای زنده (هر ۳ ثانیه: سلامت، سهم، ترافیک، افت، RTT، MTU، قطع — کلیدهای p m k h)")"
    say "   1) $(nm_t "Refresh" "تازه‌سازی")   2) $(nm_t "Cut history (24 h)" "تاریخچهٔ قطع (۲۴ ساعت)")"
    say "   3) $(nm_t "Suggest the primary IP (ping the peer from each local IP)" "پیشنهاد IP اصلی (پینگ سرور مقابل از هر IP محلی)")"
    say "   4) $(nm_t "Add a local IP" "افزودن IP محلی")   5) $(nm_t "Remove a local IP" "حذف IP محلی")"
    say "   6) $(nm_t "Split weights equally" "تقسیم مساوی وزن‌ها")"
    say "   7) $(nm_t "Park an IP for N hours (weight 0, restored by itself)" "پارک یک IP برای N ساعت (وزن ۰، خودکار برمی‌گردد)")   8) $(nm_t "Unpark" "خروج از پارک")"
    if nm_has_dir; then
      say "   ${C_B}e) $(nm_t "Direction and protocol of each IP: reverse / direct / auto · TCP / UDP / GRE / auto" "جهت و پروتکل هر IP: ریورس / دایرکت / خودکار · TCP / UDP / GRE / خودکار")${C_0}"
      say "   a) $(nm_t "Accept direct paths: domain certificate (Kharej server)" "پذیرش مسیر دایرکت: گواهی دامنه (سرور خارج)")"
    fi
    if nm_has_via; then
      say "   o) $(nm_t "Open the UDP port (and GRE) for these carriers (Kharej server)" "باز کردن پورت UDP (و GRE) برای این حامل‌ها (سرور خارج)")   s) $(nm_t "Carrier status" "وضعیت حامل‌ها")"
    fi
    if [ "$NM_MODE" = advanced ]; then
      say "   9) $(nm_t "Weights editor (ip=w,…; sum 100)" "ویرایش وزن‌ها (ip=w,…؛ جمع ۱۰۰)")   m) $(nm_t "Mode fixed / auto" "حالت ثابت / خودکار")"
      say "   c) $(nm_t "Classic LB screen" "صفحهٔ کلاسیک LB")"
    fi
    say "   0) $(nm_t Back بازگشت)"
    nm_ask c "$(nm_t "Choose: " "انتخاب: ")"
    case "$c" in
      0|"") return 0 ;;
      1) ;;
      l|L) lb_live "$NM_U" "$NM_CFG" ;;
      e|E) lb_set "$NM_U" "$NM_CFG" ;;
      2) nm_lbx history -u "$NM_U"; nm_pause ;;
      3) nm_lbx suggest -u "$NM_U"; nm_pause ;;
      4) nm_ask ip "$(nm_t "Local IP to add (or auto6 = this server's current IPv6, follows a new one after a reboot): " "IP محلی برای افزودن (یا auto6 = IPv6 فعلی این سرور؛ بعد از ریبوت خودش IP تازه را می‌گیرد): ")"
         [ -n "$ip" ] || continue
         ex=()
         if [ "$NM_MODE" = advanced ]; then
           nm_ask w "$(nm_t "SNI on this IP (Enter = the tunnel's): " "SNI روی این IP (Enter = همان تونل): ")"; [ -n "$w" ] && ex+=(--sni "$w")
           nm_ask w "$(nm_t "Certificate file on this IP (Enter = the tunnel's): " "فایل گواهی روی این IP (Enter = همان تونل): ")"
           if [ -n "$w" ]; then ex+=(--cert "$w"); nm_ask h "$(nm_t "Key file: " "فایل کلید: ")"; ex+=(--key "$h"); fi
           say "   $(nm_t "Front on this IP: tls (switch to reality / both in 4) Security & camouflage)" "پوشش روی این IP: tls (تغییر به reality / both در ۴) امنیت و استتار)")"
         fi
         nm_lock && { nm_lbx add-ip -u "$NM_U" --ip "$ip" ${ex[@]+"${ex[@]}"}; nm_unlock; nm_pause; } ;;
      5) nm_ask ip "$(nm_t "Local IP to remove: " "IP محلی برای حذف: ")"
         [ -n "$ip" ] && nm_lock && { nm_lbx remove-ip -u "$NM_U" --ip "$ip"; nm_unlock; nm_pause; } ;;
      6) nm_lock && { nm_lbx weights -u "$NM_U" --equal; nm_unlock; nm_pause; } ;;
      7) nm_ask ip "$(nm_t "IP to park: " "IP برای پارک: ")"; nm_ask h "$(nm_t "Hours: " "ساعت: ")"
         [ -n "$ip" ] && [ -n "$h" ] && nm_lock && { nm_lbx park -u "$NM_U" --ip "$ip" --hours "$h"; nm_unlock; nm_pause; } ;;
      8) nm_ask ip "$(nm_t "IP to unpark: " "IP برای خروج از پارک: ")"
         [ -n "$ip" ] && nm_lock && { nm_lbx unpark -u "$NM_U" --ip "$ip"; nm_unlock; nm_pause; } ;;
      d|D) nm_has_dir || continue
         nm_ask ip "$(nm_t "IP (or auto6): " "IP (یا auto6): ")"; [ -n "$ip" ] || continue
         nm_ask w "$(nm_t "Direction (reverse/direct/auto/split): " "جهت (reverse/direct/auto/split): ")"
         ex=()
         case "$w" in
           direct|auto|split) nm_ask h "$(nm_t "Domain(s) of the Kharej server, comma separated, [:port] optional (Enter = the one already set; none needed when its direct listener has the REALITY front): " "دامنه(های) سرور خارج با ویرگول انگلیسی، پورت اختیاری (Enter = همان دامنهٔ تنظیم‌شده): ")"
             [ -n "$h" ] && ex+=(--host "$h") ;;
           reverse) ;;
           *) continue ;;
         esac
         nm_lock && { nm_lbx dir -u "$NM_U" --ip "$ip" ${ex[@]+"${ex[@]}"} "$w"; nm_unlock; nm_pause; } ;;
      a|A) nm_has_dir || continue
         nm_ask w "$(nm_t "Certificate file of the domain, or reality (no domain or certificate), or off: " "فایل گواهی دامنه، یا reality (بی دامنه و گواهی)، یا off برای خاموش: ")"; [ -n "$w" ] || continue
         if [ "$w" = reality ]; then
           nm_ask h "$(nm_t "Real site to show strangers, HOST[:443] (Enter = the one already set): " "سایت واقعی برای نشان دادن به غریبه‌ها، HOST[:443] (Enter = همان قبلی): ")"
           nm_ask ip "$(nm_t "Port (Enter = the tunnel's): " "پورت (Enter = پورت تونل): ")"
           ex=(); [ -n "$h" ] && ex+=(--site "$h"); [ -n "$ip" ] && ex+=(--port "$ip")
           nm_lock && { nm_lbx direct-listen -u "$NM_U" --front reality ${ex[@]+"${ex[@]}"}; nm_unlock; nm_pause; }; continue
         fi
         if [ "$w" = off ]; then nm_lock && { nm_lbx direct-listen -u "$NM_U" off; nm_unlock; nm_pause; }; continue; fi
         nm_ask h "$(nm_t "Key file: " "فایل کلید: ")"; [ -n "$h" ] || continue
         nm_lock && { nm_lbx direct-listen -u "$NM_U" --cert "$w" --key "$h"; nm_unlock; nm_pause; } ;;
      u|U) nm_has_via || continue; nm_run_via "$NM_U" || continue
         say "   $(nm_t "tcp = always TCP (default). udp = the same encrypted TCP inside UDP, TCP when UDP is dead. auto = TCP; while TCP is bad, the healthier of UDP and GRE, then back to TCP (GRE: once the Kharej server takes it: key o there). gre = as udp, inside GRE, for a route that drops TCP and UDP." "tcp = همیشه TCP (پیش‌فرض). udp = همان TCP رمزشده داخل UDP؛ اگر UDP قطع شود TCP. auto = معمولاً TCP؛ وقتی TCP خراب است سالم‌ترِ UDP و GRE، بعد برگشت به TCP (GRE وقتی سرور خارج آن را پذیرفته باشد: آنجا کلید o). gre = مانند udp ولی داخل GRE، برای مسیری که TCP و UDP را می‌اندازد.")"
         nm_ask ip "$(nm_t "IP (or auto6): " "IP (یا auto6): ")"; [ -n "$ip" ] || continue
         nm_ask w "$(nm_t "Carrier (tcp/udp/auto/gre): " "حامل (tcp/udp/auto/gre): ")"
         case "$w" in tcp|udp|auto) ;; gre) nm_run_via "$NM_U" lbgre || continue ;; *) continue ;; esac
         nm_lock && { nm_lbx via -u "$NM_U" --ip "$ip" "$w"; nm_unlock; nm_pause; } ;;
      o|O) nm_has_via || continue; nm_run_via "$NM_U" || continue
         nm_ask w "$(nm_t "UDP port, or several with commas (or off): " "پورت UDP (یا off برای خاموش): ")"; [ -n "$w" ] || continue
         if [ "$w" = off ]; then nm_lock && { nm_lbx udp-listen -u "$NM_U" off; nm_unlock; nm_pause; }; continue; fi
         case "$w" in *[!0-9,]*) warn "$(nm_t "Not a port number." "شمارهٔ پورت نیست.")"; continue ;; esac
         nm_ask h "$(nm_t "A separate IPv4 of this server for UDP (Enter = each path's own IP): " "یک IPv4 جدا از همین سرور برای UDP (Enter = همان IP هر مسیر): ")"
         ex=(); [ -n "$h" ] && ex+=(--ip "$h")
         if nm_has_gre; then
           nm_ask h "$(nm_t "Take GRE (IP protocol 47) too, for the addresses Iran sets to gre or auto? (y/n, Enter = as it is): " "GRE (پروتکل ۴۷) هم برای آی‌پی‌هایی که ایران روی gre یا auto گذاشته پذیرفته شود؟ (y/n، Enter = بی‌تغییر): ")"
           case "$h" in y|Y) nm_run_via "$NM_U" lbgre || continue; ex+=(--gre) ;; n|N) ex+=(--gre=false) ;; esac
         fi
         nm_lock && { nm_lbx udp-listen -u "$NM_U" --port "$w" ${ex[@]+"${ex[@]}"}; nm_unlock; nm_pause; } ;;
      s|S) nm_has_via || continue; nm_lbx status -u "$NM_U"; nm_pause ;;
      9) [ "$NM_MODE" = advanced ] || continue
         nm_ask w "$(nm_t "Weights (ip=w,ip=w; sum 100): " "وزن‌ها (ip=w,ip=w؛ جمع ۱۰۰): ")"
         [ -n "$w" ] && nm_lock && { nm_lbx weights -u "$NM_U" "$w"; nm_unlock; nm_pause; } ;;
      m|M) [ "$NM_MODE" = advanced ] || continue
         nm_ask w "$(nm_t "Mode (fixed/auto): " "حالت (fixed/auto): ")"
         case "$w" in fixed|auto) nm_lock && { nm_lbx mode -u "$NM_U" "$w"; nm_unlock; nm_pause; } ;; esac ;;
      c|C) [ "$NM_MODE" = advanced ] && lb_supported "$NM_CFG" && nm_edit tm_lb "$NM_U" "$NM_CFG" ;;
    esac
  done
}
# Screen 4 "Security & camouflage" (menu M5 = Reality phase 5): `hs2 reality
# status|front|targets|check-target|rotate-key|keygen`. A front (tls / reality
# / both) is per lb IP on the LISTENING server; the dialing server learns it
# from the announcement, so the change is one-sided, previewed as a diff and
# applied with the safe apply as a reload (no downtime, auto-rollback). The
# certificate and the cover page keep their classic screens.
nm_has_realityx(){ [ -x "$BIN" ] && "$BIN" reality --supported >/dev/null 2>&1; }
nm_rx(){ "$BIN" reality "$@" --lang "$NM_LANG" </dev/tty || true; }   # never trips set -e
nm_security_classic(){
  local c
  nm_pick_unit || return 0
  say "   1) $(nm_t "Certificate (expiry, renewal, renew now)" "گواهی (انقضا، تمدید، تمدید فوری)")"
  say "   2) $(nm_t "Edit config (cover page, camouflage fields)" "ویرایش پیکربندی (صفحهٔ پوششی، فیلدهای استتار)")"
  say "   0) $(nm_t Back بازگشت)"
  read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
  case "$c" in
    1) if tm_cert_side "$NM_CFG"; then nm_edit tm_cert "$NM_U" "$NM_CFG"; else warn "$(nm_t "This side holds no certificate." "این سمت گواهی ندارد.")"; nm_pause; fi ;;
    2) nm_edit tm_edit "$NM_U" "$NM_CFG" ;;
  esac
  return 0
}
nm_security(){
  local c ip k t s ex
  if ! nm_has_realityx; then nm_security_classic; return 0; fi
  nm_pick_unit || return 0
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "4) Security & camouflage" "۴) امنیت و استتار") — $NM_U${C_0}"; hr
    nm_rx status -u "$NM_U"
    say "   1) $(nm_t "Refresh" "تازه‌سازی")"
    say "   2) $(nm_t "Front of an IP: tls / reality / both (preview, safe apply, no downtime)" "پوشش یک IP: tls / reality / both (پیش‌نمایش، اعمال امن، بدون قطعی)")"
    say "   3) $(nm_t "Pick a Reality target (check the candidates)" "انتخاب هدف Reality (بررسی نامزدها)")"
    say "   4) $(nm_t "Check one target (TLS 1.3, X25519, h2, CDN, country vs listener side, latency)" "بررسی یک هدف (TLS 1.3، X25519، h2، CDN، کشور در برابر سمت شنونده، تأخیر)")"
    say "   5) $(nm_t "Rotate the Reality keys (every reality / both IP)" "چرخش کلیدهای Reality (همهٔ IPهای reality / both)")"
    say "   6) $(nm_t "Doctor: fronts (target reachable and on the listener's side, key mismatch, fallbacks)" "پزشک: پوشش‌ها (دسترسی هدف و همخوانی با سمت شنونده، ناهمخوانی کلید، بازگشت به tls)")"
    say "   7) $(nm_t "Certificate (expiry, renewal, renew now)" "گواهی (انقضا، تمدید، تمدید فوری)")"
    say "   p) $(nm_t "Pin code for a pure-reality IP (listener: print the command; dialer: paste it)" "کد ثبت برای IP فقط-reality (شنونده: چاپ دستور؛ شماره‌گیر: چسباندن آن)")"
    if [ "$NM_MODE" = advanced ]; then
      say "   8) $(nm_t "Rotate the key of one IP" "چرخش کلید یک IP")   9) $(nm_t "New key pair (print only)" "جفت‌کلید تازه (فقط نمایش)")"
      say "   e) $(nm_t "Edit config (cover page, camouflage fields)" "ویرایش پیکربندی (صفحهٔ پوششی، فیلدهای استتار)")"
    fi
    say "   0) $(nm_t Back بازگشت)"
    nm_ask c "$(nm_t "Choose: " "انتخاب: ")"
    case "$c" in
      0|"") return 0 ;;
      1) ;;
      2) nm_ask ip "$(nm_t "IP of this server: " "IP همین سرور: ")"
         [ -n "$ip" ] || continue
         say "   1) tls   2) reality   3) both ($(nm_t "reality, and tls for clients without the key" "reality و tls برای کلاینت بدون کلید"))"
         nm_ask k "$(nm_t "Front: " "پوشش: ")"
         case "$k" in 1|tls) k=tls ;; 2|reality) k=reality ;; 3|both) k=both ;; *) continue ;; esac
         ex=()
         if [ "$k" != tls ]; then
           nm_ask t "$(nm_t "Target host[:443] (Enter = keep the current one): " "هدف host[:443] (Enter = همان فعلی): ")"
           [ -n "$t" ] && ex+=(--target "$t")
           if [ "$NM_MODE" = advanced ]; then
             nm_ask s "$(nm_t "Server name (Enter = the target's): " "نام سرور (Enter = همان هدف): ")"; [ -n "$s" ] && ex+=(--sni "$s")
           fi
         fi
         nm_lock && { nm_rx front -u "$NM_U" --ip "$ip" "$k" ${ex[@]+"${ex[@]}"}; nm_unlock; nm_pause; } ;;
      3) say "   $(nm_t "The right target depends on which server LISTENS: reverse mode = the Iran server (pick an Iranian site hosted in Iran), direct mode = the kharej server (pick a foreign site, best on the same provider). Each row says why it was accepted or rejected; MISMATCH = wrong country for this listener." "هدف درست به سرورِ شنونده بستگی دارد: حالت معکوس = سرور ایران (سایت ایرانی میزبانی‌شده در ایران)، حالت مستقیم = سرور خارج (سایت خارجی، بهتر از همان ارائه‌دهنده). هر سطر دلیل پذیرش یا رد را می‌گوید؛ ناهمخوانی (MISMATCH) = کشور نادرست برای این شنونده.")"
         nm_ask t "$(nm_t "More candidates, comma separated (Enter = none): " "نامزدهای بیشتر، با کاما (Enter = هیچ): ")"
         info "$(nm_t "Checking the candidates of this tunnel's listener side (about 10 s)…" "بررسی نامزدهای سمت شنوندهٔ این تونل (حدود ۱۰ ثانیه)…")"
         if [ -n "$t" ]; then nm_rx targets -u "$NM_U" --add "$t"; else nm_rx targets -u "$NM_U"; fi
         nm_pause ;;
      4) nm_ask t "$(nm_t "Target host[:443]: " "هدف host[:443]: ")"
         [ -n "$t" ] && { nm_rx check-target "$t" -u "$NM_U"; nm_pause; } ;;
      5) nm_lock && { nm_rx rotate-key -u "$NM_U" --all; nm_unlock; nm_pause; } ;;
      6) nm_doctor_run front; nm_pause ;;
      p|P) if "$BIN" reality pin-code -u "$NM_U" --lang "$NM_LANG" </dev/null 2>/dev/null | grep -q '^hs2 reality pin '; then
             nm_rx pin-code -u "$NM_U"; nm_pause
           else
             nm_ask pc "$(nm_t "Paste the code (hs2rp1.…) printed on the listening server, Enter = cancel: " "کد (hs2rp1.…) چاپ‌شده روی سرور شنونده را بچسبانید، Enter = لغو: ")"
             pc=${pc##* }
             [ -n "$pc" ] && nm_lock && { nm_rx pin -u "$NM_U" "$pc"; nm_unlock; nm_pause; }
           fi ;;
      7) if tm_cert_side "$NM_CFG"; then nm_edit tm_cert "$NM_U" "$NM_CFG"; else warn "$(nm_t "This side holds no certificate." "این سمت گواهی ندارد.")"; nm_pause; fi ;;
      8) [ "$NM_MODE" = advanced ] || continue
         nm_ask ip "$(nm_t "IP whose key to rotate: " "IP برای چرخش کلید: ")"
         [ -n "$ip" ] && nm_lock && { nm_rx rotate-key -u "$NM_U" --ip "$ip"; nm_unlock; nm_pause; } ;;
      9) [ "$NM_MODE" = advanced ] || continue
         nm_rx keygen; nm_pause ;;
      e|E) [ "$NM_MODE" = advanced ] && nm_edit tm_edit "$NM_U" "$NM_CFG" ;;
      *) warn "$(nm_t "Invalid choice." "انتخاب نامعتبر.")" ;;
    esac
  done
}
# Screen 5 "Speed & performance" (menu M4): `hs2 perf …`. Presets / toggles /
# CPUAffinity are drop-ins applied with the safe apply (auto-rollback);
# netdev_budget is measured before/after and reverted when worse. x-ui / xray
# units are never touched. A binary without `hs2 perf`: the classic items.
nm_has_perf(){ [ -x "$BIN" ] && "$BIN" perf --supported >/dev/null 2>&1; }
nm_perf(){ "$BIN" perf "$@" --lang "$NM_LANG" </dev/tty || true; }
nm_speed_classic(){
  local c
  nm_soon M4
  nm_pick_unit || return 0
  say "   1) $(nm_t "Kernel network tuning" "تنظیم شبکهٔ کرنل")"
  say "   2) $(nm_t "Live pattern monitor (parallel links)" "پایش زندهٔ الگو (لینک‌های موازی)")"
  if tm_has_ports "$NM_CFG"; then say "   3) $(nm_t "Ports (user ports and where each one goes)" "پورت‌ها (پورت کاربران و مقصد هرکدام)")"; fi
  say "   0) $(nm_t Back بازگشت)"
  read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
  case "$c" in
    1) nm_edit tm_tune "$NM_U" "$NM_CFG" ;;
    2) tm_monitor "$NM_U" "$NM_CFG" ;;
    3) tm_has_ports "$NM_CFG" && nm_edit tm_ports "$NM_U" "$NM_CFG" ;;
  esac
  return 0
}
nm_speed(){
  local c p kv adv=()
  if ! nm_has_perf; then nm_speed_classic; return 0; fi
  nm_pick_unit || return 0
  [ "$NM_MODE" = advanced ] && adv=(--advanced)
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "Speed & performance" "سرعت و کارایی") — $NM_U${C_0}"; hr
    nm_perf show -u "$NM_U" ${adv[@]+"${adv[@]}"}
    say "   1) $(nm_t "Presets (production · low-cpu · min-latency · max-throughput: experimental, not recommended)" "پیش‌تنظیم‌ها (تولید · CPU کم · کمترین تأخیر · بیشترین سرعت: آزمایشی، توصیه نمی‌شود)")"
    say "   2) $(nm_t "Turn a feature on/off (KEY=VALUE)" "روشن/خاموش کردن یک قابلیت (KEY=VALUE)")"
    say "   3) $(nm_t "Cores & NIC (keep the rx core free for hs2)" "هسته‌ها و کارت شبکه (آزاد نگه داشتن هستهٔ دریافت)")"
    say "   4) $(nm_t "Kernel (bbr, qdisc, buffers, netdev_budget)" "کرنل (bbr، qdisc، بافرها، netdev_budget)")"
    say "   5) $(nm_t "Speed test through the tunnel (iperf3)" "آزمون سرعت از داخل تونل (iperf3)")"
    say "   6) $(nm_t "Classic: kernel tuning · live monitor · ports" "کلاسیک: تنظیم کرنل · پایش زنده · پورت‌ها")"
    say "   0) $(nm_t Back بازگشت)"
    nm_ask c "$(nm_t "Choose: " "انتخاب: ")"
    case "$c" in
      0|"") return 0 ;;
      1) nm_perf presets
         nm_ask p "$(nm_t "Preset name (Enter = none): " "نام پیش‌تنظیم (Enter = هیچ): ")"
         [ -n "$p" ] && nm_lock && { nm_perf preset -u "$NM_U" "$p"; nm_unlock; nm_pause; } ;;
      2) nm_ask kv "$(nm_t "KEY=VALUE to set, or -KEY to unset (Enter = none): " "KEY=VALUE برای تنظیم، یا -KEY برای حذف (Enter = هیچ): ")"
         case "$kv" in
           "") ;;
           -*) nm_lock && { nm_perf unset -u "$NM_U" "${kv#-}"; nm_unlock; nm_pause; } ;;
           *=*) nm_lock && { nm_perf set -u "$NM_U" "$kv"; nm_unlock; nm_pause; } ;;
         esac ;;
      3) nm_perf nic
         nm_ask p "$(nm_t "Keep which core free for the NIC (number; c = clear; Enter = none): " "کدام هسته برای کارت شبکه آزاد بماند (شماره؛ c = حذف؛ Enter = هیچ): ")"
         case "$p" in
           c|C) nm_lock && { nm_perf cores -u "$NM_U" --clear; nm_unlock; nm_pause; } ;;
           *[!0-9]*|"") ;;
           *) nm_lock && { nm_perf cores -u "$NM_U" --keep "$p"; nm_unlock; nm_pause; } ;;
         esac ;;
      4) nm_perf kernel
         nm_ask p "$(nm_t "Try netdev_budget=600 (measured, reverted if worse)? [y/N/r=revert]: " "netdev_budget=600 امتحان شود (اندازه‌گیری، اگر بدتر شد برمی‌گردد)؟ [y/N/r=برگرداندن]: ")"
         case "$p" in
           y|Y) nm_lock && { nm_perf kernel --budget 600 --yes; nm_unlock; nm_pause; } ;;
           r|R) nm_lock && { nm_perf kernel --revert-budget; nm_unlock; nm_pause; } ;;
         esac ;;
      5) nm_perf speedtest
         nm_ask p "$(nm_t "User port whose target is the peer's iperf3 (Enter = none): " "پورت کاربری که مقصدش iperf3 سرور مقابل است (Enter = هیچ): ")"
         case "$p" in ""|*[!0-9]*) ;; *) nm_perf speedtest --port "$p"; nm_pause ;; esac ;;
      6) nm_speed_classic ;;
    esac
  done
}
# Screen 6 "Monitoring & alerts" (menu M6): `hs2 alert conf|rule|history|
# summary-now|telegram-check`. Settings live in /etc/hs2/alert.conf (mode 600,
# shared by every tunnel); each tunnel has its own hs2-alert-<unit>.timer. The
# bot token is read hidden and handed to hs2 on stdin — never on a command
# line, never echoed, never logged. A binary without these: the classic screen.
nm_has_alertx(){ [ -x "$BIN" ] && "$BIN" alert --supported >/dev/null 2>&1; }
nm_alx(){ "$BIN" alert "$@" --lang "$NM_LANG" </dev/tty || true; }
nm_alerts_classic(){ nm_soon M6; nm_pick_unit || return 0; nm_edit tm_alerts "$NM_U" "$NM_CFG"; return 0; }
nm_alert_units(){ # per-tunnel state lines
  local u units=()
  mapfile -t units < <(tm_units)
  [ ${#units[@]} -gt 0 ] || { say "   $(nm_t "(no tunnel yet — alerts watch tunnels)" "(هنوز تونلی نیست — هشدار تونل‌ها را می‌پاید)")"; return 0; }
  for u in "${units[@]}"; do
    if alert_timer_on "$u"; then say "   $u: ${C_G}$(nm_t ON روشن)${C_0}"; else say "   $u: ${C_D}$(nm_t OFF خاموش)${C_0}"; fi
  done
}
nm_alert_kind(){ # N → name (1-13)
  case "$1" in
    1) echo unit ;; 2) echo restart ;; 3) echo panic ;; 4) echo dead ;; 5) echo links ;; 6) echo ipcut ;;
    7) echo flap ;; 8) echo rtt ;; 9) echo psi ;; 10) echo cert ;; 11) echo probe ;;
    12) echo fallback ;; 13) echo rtarget ;;
  esac
}
nm_alerts(){
  local c v k
  if ! nm_has_alertx; then nm_alerts_classic; return 0; fi
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "6) Monitoring & alerts" "۶) پایش و هشدارها")${C_0}  ($ALERT_CONF)"; hr
    [ "$(id -u)" = 0 ] || warn "$(nm_t "Not root: settings and timers cannot be changed here (run: sudo hs2-menu)." "کاربر root نیستید: تنظیمات و تایمرها این‌جا تغییر نمی‌کنند (اجرا کنید: sudo hs2-menu).")"
    "$BIN" alert conf show --lang "$NM_LANG" >&2 2>/dev/null || true
    say "  $(nm_t "watched tunnels (every 60 s):" "تونل‌های پایش‌شده (هر ۶۰ ثانیه):")"
    nm_alert_units
    hr
    say "   1) $(nm_t "Telegram bot token (hidden)" "توکن ربات تلگرام (پنهان)")"
    say "   2) $(nm_t "Telegram chat id" "شناسهٔ چت تلگرام")"
    say "   3) $(nm_t "Proxy (Iran servers usually need one)" "پراکسی (سرور ایران معمولاً لازم دارد)")"
    say "   4) $(nm_t "Message language (fa / en)" "زبان پیام‌ها (fa / en)")"
    say "   5) $(nm_t "Check Telegram reachability + send a test message" "بررسی دسترسی به تلگرام + پیام آزمایشی")"
    say "   6) $(nm_t "Alerts on/off for a tunnel" "روشن/خاموش کردن هشدار یک تونل")"
    say "   7) $(nm_t "Turn one alert kind on/off (number from the list)" "روشن/خاموش کردن یک نوع هشدار (شماره از فهرست)")"
    say "   8) $(nm_t "Thresholds (KEY=VALUE, e.g. cpu_pressure_pct=40)" "آستانه‌ها (KEY=VALUE، مثلاً cpu_pressure_pct=40)")"
    say "   9) $(nm_t "Quiet hours (only critical alerts at night)" "ساعت سکوت (شب فقط هشدار بحرانی)")"
    say "   s) $(nm_t "Daily summary: time and content" "خلاصهٔ روزانه: ساعت و محتوا")"
    say "   h) $(nm_t "History of the last 7 days" "تاریخچهٔ ۷ روز گذشته")"
    say "   n) $(nm_t "Send the summary now" "فرستادن خلاصه همین حالا")"
    say "   0) $(nm_t Back بازگشت)"
    nm_ask c "$(nm_t "Choose: " "انتخاب: ")"
    case "$c" in
      0|b|B|q|"") return 0 ;;
      1) read -rsp "$(nm_t "Bot token from @BotFather (input hidden; Enter = keep, - = remove): " "توکن ربات از @BotFather (ورودی پنهان؛ Enter = بدون تغییر، - = حذف): ")" v </dev/tty || v=""; echo >&2
         case "$v" in
           "") ;;
           -) printf '\n' | "$BIN" alert conf token --lang "$NM_LANG" >&2 || true ;;
           *) printf '%s\n' "$v" | "$BIN" alert conf token --lang "$NM_LANG" >&2 || true ;;
         esac
         v=""; nm_pause ;;
      2) nm_ask v "$(nm_t "Chat id (123456789, -100… or @channel; Enter = keep, - = remove): " "شناسهٔ چت (123456789، -100… یا @channel؛ Enter = بدون تغییر، - = حذف): ")"
         case "$v" in "") ;; -) "$BIN" alert conf set "chat_id=" --lang "$NM_LANG" >&2 || true; nm_pause ;; *) "$BIN" alert conf set "chat_id=$v" --lang "$NM_LANG" >&2 || true; nm_pause ;; esac ;;
      3) "$BIN" alert telegram-check --lang "$NM_LANG" >&2 || true
         nm_ask v "$(nm_t "Proxy (socks5://host:port or http://host:port; Enter = keep, - = none): " "پراکسی (socks5://host:port یا http://host:port؛ Enter = بدون تغییر، - = ندارد): ")"
         case "$v" in
           "") ;;
           -) "$BIN" alert conf set "proxy=" --lang "$NM_LANG" >&2 || true ;;
           *) "$BIN" alert conf set "proxy=$v" --lang "$NM_LANG" >&2 && { "$BIN" alert telegram-check --lang "$NM_LANG" >&2 || true; } ;;
         esac
         nm_pause ;;
      4) nm_ask v "$(nm_t "Language [fa/en]: " "زبان [fa/en]: ")"
         [ -n "$v" ] && { "$BIN" alert conf set "lang=$v" --lang "$NM_LANG" >&2 || true; nm_pause; } ;;
      5) "$BIN" alert telegram-check --lang "$NM_LANG" >&2 || true
         if nm_pick_unit; then "$BIN" alert -c "$NM_CFG" -u "$NM_U" -test >&2 || true; fi; nm_pause ;;
      6) if nm_pick_unit; then
           if [ "$(id -u)" != 0 ]; then warn "$(nm_t "Needs root (sudo hs2-menu)." "نیاز به root دارد (sudo hs2-menu).")"
           elif alert_timer_on "$NM_U"; then alert_disable "$NM_U"; else alert_enable "$NM_U" "$NM_CFG"; fi
           nm_pause
         fi ;;
      7) nm_ask v "$(nm_t "Alert kind number (1-13): " "شمارهٔ نوع هشدار (1 تا 13): ")"
         k=$(nm_alert_kind "$v")
         if [ -z "$k" ]; then warn "$(nm_t "No such alert kind." "چنین نوعی نیست.")"
         elif "$BIN" alert conf show 2>/dev/null | grep -Eq "^ +$v\) +$k +OFF"; then "$BIN" alert rule "$k" on --lang "$NM_LANG" >&2 || true
         else "$BIN" alert rule "$k" off --lang "$NM_LANG" >&2 || true; fi ;;
      8) say "  ${C_D}resend_min · rtt_factor · rtt_min_add_ms · cpu_pressure_pct · cert_days · flap_cuts · probe=off|tcp|tls${C_0}"
         nm_ask v "KEY=VALUE: "
         case "$v" in *=*) "$BIN" alert conf set "$v" --lang "$NM_LANG" >&2 || true; nm_pause ;; esac ;;
      9) nm_ask v "$(nm_t "Quiet hours HH:MM-HH:MM (e.g. 23:30-07:00, may cross midnight) or off: " "ساعت سکوت HH:MM-HH:MM (مثلاً 23:30-07:00، از نیمه‌شب هم می‌گذرد) یا off: ")"
         [ -n "$v" ] && { "$BIN" alert conf set "quiet_hours=$v" --lang "$NM_LANG" >&2 || true; nm_pause; } ;;
      s|S) nm_ask v "$(nm_t "Summary time HH:MM or off (Enter = keep): " "ساعت خلاصه HH:MM یا off (Enter = بدون تغییر): ")"
         [ -n "$v" ] && { "$BIN" alert conf set "summary_time=$v" --lang "$NM_LANG" >&2 || true; }
         nm_ask v "$(nm_t "Content: comma list of users,mbit,rtt,cuts,restarts,alerts (Enter = keep, all = everything): " "محتوا: فهرست با کاما از users,mbit,rtt,cuts,restarts,alerts (Enter = بدون تغییر، all = همه): ")"
         case "$v" in "") ;; all) "$BIN" alert conf set "summary_items=" --lang "$NM_LANG" >&2 || true ;; *) "$BIN" alert conf set "summary_items=$v" --lang "$NM_LANG" >&2 || true ;; esac
         nm_pause ;;
      h|H) nm_alx history --days 7 >&2; nm_pause ;;
      n|N) nm_alx summary-now >&2; nm_pause ;;
      *) warn "$(nm_t "Invalid choice." "انتخاب نامعتبر.")" ;;
    esac
  done
}

# Screen 7 "Server doctor" (menu M6): `hs2 doctor --deep --fixes [--only CAT]`.
# Each finding with a safe automatic fix gets a number; `hs2 doctor --fix N`
# shows the preview and runs an hs2 command that has its own safety net (safe
# apply with auto-rollback, measured-and-reverted, timed park, dry run). x-ui /
# xray / panel findings never get a fix: advice text only.
nm_has_docfix(){ [ -x "$BIN" ] && "$BIN" doctor --supported >/dev/null 2>&1; }
nm_doctor_run(){ # [category]
  local only=() out
  [ -n "${1:-}" ] && only=(--only "$1")
  info "$(nm_t "Inspecting this server (about 10 s, read-only)…" "در حال بررسی سرور (حدود ۱۰ ثانیه، فقط خواندنی)…")"
  out=$("$BIN" doctor --deep --fixes ${only[@]+"${only[@]}"} --lang "$NM_LANG" 2>&1) || true
  printf '%s\n' "$out" | sed 's/^/  /' >&2
  NM_DOC_FIXES=$(printf '%s\n' "$out" | grep -cE '^ +(fix:|اصلاح:) [0-9]+\)' || true)
}
NM_DOC_FIXES_FILE=/run/hs2/doctor-fixes.json
nm_doctor_kind(){ # N → kind of fix N of the last run
  grep -o '"kind":"[a-z]*"' "$NM_DOC_FIXES_FILE" 2>/dev/null | sed -n "${1}p" | cut -d'"' -f4 || true
}
nm_doctor(){
  local c v h cats=(network cpu tunnel reality panel front)
  if ! nm_has_docfix; then server_doctor; nm_pause; return 0; fi
  NM_DOC_FIXES=0
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "7) Server doctor" "۷) پزشک سرور")${C_0}"; hr
    say "   1) $(nm_t "Run all checks" "اجرای همهٔ بررسی‌ها")"
    say "   2) $(nm_t "Network (NIC, paths without the tunnel)" "شبکه (کارت شبکه، مسیرها بدون تونل)")"
    say "   3) $(nm_t "CPU (pressure, netdev_budget)" "پردازنده (فشار، netdev_budget)")"
    say "   4) $(nm_t "Tunnel (health, restarts, monitoring, certificates)" "تونل (سلامت، ری‌استارت، پایش، گواهی)")"
    say "   5) $(nm_t "Reality / xray dest" "Reality / مقصد xray")"
    say "   6) $(nm_t "Panel (x-ui): advice only" "پنل (x-ui): فقط توصیه")"
    say "   7) $(nm_t "Tunnel fronts (Reality target, keys, fallback to tls)" "پوشش تونل (هدف Reality، کلیدها، بازگشت به tls)")"
    if [ "${NM_DOC_FIXES:-0}" -gt 0 ]; then say "   f) $(nm_t "Apply a fix (number from the report; preview first)" "اعمال یک اصلاح (شماره از گزارش؛ اول پیش‌نمایش)") [$NM_DOC_FIXES]"; fi
    say "   r) $(nm_t "Save a report file for support" "ذخیرهٔ فایل گزارش برای پشتیبانی")"
    say "   0) $(nm_t Back بازگشت)"
    nm_ask c "$(nm_t "Choose: " "انتخاب: ")"
    case "$c" in
      0|b|B|q|"") return 0 ;;
      1) nm_doctor_run; nm_pause ;;
      [2-7]) nm_doctor_run "${cats[$((c - 2))]}"; nm_pause ;;
      f|F) nm_ask v "$(nm_t "Fix number: " "شمارهٔ اصلاح: ")"
           case "$v" in ''|*[!0-9]*) continue ;; esac
           case "$(nm_doctor_kind "$v")" in
             alerts) nm_alerts; continue ;;
             park) nm_ask h "$(nm_t "Park for how many hours [6]: " "چند ساعت پارک شود [6]: ")"; case "$h" in ''|*[!0-9.]*) h=6 ;; esac ;;
             *) h=6 ;;
           esac
           nm_lock && { "$BIN" doctor --fix "$v" --hours "$h" --lang "$NM_LANG" </dev/tty >&2 || true; nm_unlock; }
           nm_pause ;;
      r|R) if [ "$(id -u)" = 0 ]; then v="/root/hs2-doctor-$(date +%Y%m%d-%H%M%S).txt"; else v="${HOME:-/tmp}/hs2-doctor-$(date +%Y%m%d-%H%M%S).txt"; fi
           info "$(nm_t "Inspecting this server (about 10 s, read-only)…" "در حال بررسی سرور (حدود ۱۰ ثانیه، فقط خواندنی)…")"
           "$BIN" doctor --deep --report "$v" --lang "$NM_LANG" >/dev/null 2>&1 || true
           if [ -s "$v" ]; then ok "$(nm_t "Report saved: $v (no keys or passwords in it)" "گزارش ذخیره شد: $v (بدون کلید یا رمز)")"; else warn "$(nm_t "Could not write $v" "نوشتن $v ممکن نشد")"; fi
           nm_pause ;;
      *) warn "$(nm_t "Invalid choice." "انتخاب نامعتبر.")" ;;
    esac
  done
}

nm_maint(){
  local c a
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "8) Maintenance" "۸) نگهداری")${C_0}"; hr
    say "   1) $(nm_t "Upgrade (new binary, keep config)" "به‌روزرسانی (باینری جدید، پیکربندی می‌ماند)")"
    say "   2) $(nm_t "Backup current config" "پشتیبان‌گیری از پیکربندی")"
    say "   3) $(nm_t "Restore a backup" "بازگردانی پشتیبان")"
    say "   4) $(nm_t "Change history (config versions)" "تاریخچهٔ تغییرات (نسخه‌های پیکربندی)")"
    say "   5) $(nm_t "Roll back the last change" "برگرداندن آخرین تغییر")"
    say "   6) $(nm_t "Status / logs" "وضعیت / لاگ")"
    say "   7) $(nm_t "Uninstall hs2 (removes ALL tunnels)" "حذف hs2 (همهٔ تونل‌ها حذف می‌شوند)")"
    say "   0) $(nm_t Back بازگشت)"
    read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
    case "$c" in
      1) nm_lock && { upgrade; exit 0; } ;;
      2) backup >/dev/null; nm_pause ;;
      3) nm_lock && { restore; exit 0; } ;;
      4) if nm_pick_unit; then "$BIN" config history -u "$NM_U" --lang "$NM_LANG" >&2 || true; nm_pause; fi ;;
      5) if nm_pick_unit; then
           "$BIN" config history -u "$NM_U" --lang "$NM_LANG" 2>/dev/null | tail -n 5 >&2 || true
           read -rp "$(nm_t "Roll $NM_U back to the version before its current config (restarts it)? [y/N]: " "$NM_U به نسخهٔ پیش از پیکربندی فعلی برگردد (ری‌استارت می‌شود)؟ [y/N]: ")" a </dev/tty || a=n
           case "$a" in [yY]*) nm_lock && { "$BIN" rollback -u "$NM_U" --lang "$NM_LANG" >&2 || true; nm_unlock; } ;; *) say "  $(nm_t "Nothing changed." "تغییری داده نشد.")" ;; esac
           nm_pause
         fi ;;
      6) status; nm_pause ;;
      7) nm_lock && { uninstall; exit 0; } ;;
      0|b|B|q|"") return 0 ;;
      *) warn "$(nm_t "Invalid choice." "انتخاب نامعتبر.")" ;;
    esac
  done
  return 0
}

nm_stats_timer_on(){ systemctl is-enabled hs2-stats.timer >/dev/null 2>&1; }
nm_stats_timer(){ # on|off — the optional 24 h history sampler (every 5 min, a few ms)
  # a binary that writes its own units (hs2 stats timer) does it; older ones: here
  if "$BIN" stats timer status >/dev/null 2>&1; then "$BIN" stats timer "$1" >/dev/null 2>&1 || true; return 0; fi
  if [ "$1" = on ]; then
    cat > "$UNIT_DIR/hs2-stats.service" <<EOF
[Unit]
Description=hs2 dashboard history sample (hs2 stats sample)
[Service]
Type=oneshot
Nice=19
ExecStart=$BIN stats sample
EOF
    cat > "$UNIT_DIR/hs2-stats.timer" <<EOF
[Unit]
Description=hs2 dashboard history (every 5 min)
[Timer]
OnBootSec=2min
OnUnitActiveSec=5min
[Install]
WantedBy=timers.target
EOF
    systemctl daemon-reload; systemctl enable --now hs2-stats.timer >/dev/null 2>&1 || true
  else
    systemctl disable --now hs2-stats.timer >/dev/null 2>&1 || true
    rm -f "$UNIT_DIR/hs2-stats.timer" "$UNIT_DIR/hs2-stats.service"; systemctl daemon-reload
  fi
}

nm_settings(){
  local c v
  while :; do
    echo >&2; hr; say " ${C_B}$(nm_t "9) Menu settings" "۹) تنظیمات منو")${C_0}  ($MENU_CONF)"; hr
    say "   1) $(nm_t Language زبان): $NM_LANG   (fa / en)"
    say "   2) $(nm_t Mode حالت): $NM_MODE   (simple / advanced)"
    say "   3) $(nm_t Colour رنگ): $NM_COLOR"
    v=$(mc_get default_menu); say "   4) $(nm_t "hs2-menu opens" "hs2-menu باز می‌کند"): ${v:-classic}   (new / classic)"
    if nm_stats_timer_on; then v=on; else v=off; fi
    say "   5) $(nm_t "24 h history sampler (hs2-stats.timer, every 5 min)" "نمونه‌گیر تاریخچهٔ ۲۴ ساعته (hs2-stats.timer، هر ۵ دقیقه)"): $v"
    say "   0) $(nm_t Back بازگشت)"
    read -rp "$(nm_t "Choose: " "انتخاب: ")" c </dev/tty || return 0
    case "$c" in
      1) if [ "$NM_LANG" = fa ]; then mc_set lang en; else mc_set lang fa; fi
         nm_load; nm_utf8 || warn "Persian needs a UTF-8 terminal (LANG=…UTF-8); English is used here." ;;
      2) if [ "$NM_MODE" = simple ]; then mc_set mode advanced; else mc_set mode simple; fi; nm_load ;;
      3) if [ "$NM_COLOR" = on ]; then mc_set color off; else mc_set color on
           C_G=$'\033[1;32m'; C_R=$'\033[1;31m'; C_Y=$'\033[1;33m'; C_B=$'\033[1;34m'; C_D=$'\033[2m'; C_0=$'\033[0m'; fi; nm_load ;;
      4) if [ "$(mc_get default_menu)" = new ]; then mc_set default_menu classic; else mc_set default_menu new; fi ;;
      5) if nm_stats_timer_on; then nm_stats_timer off; else nm_stats_timer on; fi ;;
      0|b|B|q|"") return 0 ;;
      *) warn "$(nm_t "Invalid choice." "انتخاب نامعتبر.")" ;;
    esac
  done
}

nm_main(){
  local c adv
  nm_load
  while :; do
    nm_header
    adv=""; [ "$NM_MODE" = advanced ] && adv=1
    if [ -n "$adv" ]; then local b; b=$(bin_build "$BIN"); [ -n "$b" ] && say "   ${C_D}$b${C_0}"; fi
    hr
    say "  1) $(nm_t "Live dashboard" "داشبورد زنده")"
    [ -n "$adv" ] && say "     ${C_D}$(nm_t "per tunnel: users, Mbit, RTT, links, LB paths, alerts, 24 h history" "هر تونل: کاربر، Mbit، RTT، لینک، مسیرهای LB، هشدار، تاریخچهٔ ۲۴ ساعته")${C_0}"
    say "  2) $(nm_t "Tunnels" "تونل‌ها")"
    say "  3) $(nm_t "Load balancing & IPs" "لودبالانس و IPها")"
    say "  4) $(nm_t "Security & camouflage" "امنیت و استتار")"
    say "  5) $(nm_t "Speed & performance" "سرعت و کارایی")"
    say "  6) $(nm_t "Monitoring & alerts" "پایش و هشدارها")"
    say "  7) $(nm_t "Server doctor" "پزشک سرور")"
    [ -n "$adv" ] && say "     ${C_D}$(nm_t "hs2 doctor --deep: NIC, CPU, paths, Reality, x-ui; numbered safe fixes with preview" "hs2 doctor --deep: کارت شبکه، پردازنده، مسیرها، Reality، x-ui؛ اصلاح امن شماره‌دار با پیش‌نمایش")${C_0}"
    say "  8) $(nm_t "Maintenance" "نگهداری")"
    say "  9) $(nm_t "Menu settings" "تنظیمات منو")"
    say "  0) $(nm_t "Exit" "خروج")"
    say "  ${C_D}c) $(nm_t "classic menu" "منوی کلاسیک")${C_0}"
    read -rp "$(nm_t "Choose [0-9]: " "انتخاب [0-9]: ")" c </dev/tty || exit 0
    case "$c" in
      1) nm_dashboard ;;
      2) nm_tunnels ;;
      3) nm_lb ;;
      4) nm_security ;;
      5) nm_speed ;;
      6) nm_alerts ;;
      7) nm_doctor ;;
      8) nm_maint ;;
      9) nm_settings ;;
      c|C) nm_unlock; main_menu ;;
      0|q|Q) exit 0 ;;
      *) warn "$(nm_t "Invalid choice: pick a number from the list." "انتخاب نامعتبر: یک عدد از فهرست بزنید.")" ;;
    esac
  done
}

# menu_entry: which menu a bare `hs2-menu` opens — the flag, else HS2_MENU,
# else menu.conf's default_menu, else the classic one.
menu_entry(){
  local m="${NM_FORCE:-${HS2_MENU:-}}"
  [ -n "$m" ] || m=$(mc_get default_menu)
  if [ "$m" = new ]; then nm_main; else main_menu; fi
}

# Non-interactive: bash install.sh upgrade   (or: curl … | bash -s upgrade)
case "${1:-}" in
  ''|menu)   ;;                                   # no argument → the interactive menu below
  --new)     NM_FORCE=new ;;                      # the redesigned menu
  --classic) NM_FORCE=classic ;;                  # the classic menu (the default)
  manage)    tunnel_manager; exit 0 ;;
  lb|live)   shift; lb_live_cli "$@" || { HS2_DIED=1; exit 1; }; exit 0 ;;   # the live load-balancing screen (also: hs2-menu-lb)
  upgrade)   upgrade "${2:-}"; exit 0 ;;
  backup)    backup >/dev/null; exit 0 ;;
  restore)   restore "${2:-}"; exit 0 ;;
  status)    status; exit 0 ;;
  uninstall) uninstall; exit 0 ;;
  cleanup)   kernel_cleanup; exit 0 ;;
  version)   "$BIN" version 2>/dev/null || die "hs2 is not installed on this server."; exit 0 ;;
  *) err "unknown command: $1"
     say "Usage: bash install.sh [--new | --classic | manage | lb [tunnel] [--once] [--view V] | upgrade [tunnel] | backup | restore [file] | status | uninstall | cleanup | version]"
     say "       (no argument opens the menu)"
     # HS2_DIED=1 like die/bail: this is a deliberate usage error, so the EXIT
     # trap must NOT add its "stopped unexpectedly / report to the developer" note.
     HS2_DIED=1; exit 2 ;;
esac

# ---------- menu -------------------------------------------------------------
# home_tunnels: the tunnels of this server on the first screen, each with a key
# (t1, t2 …: the plain digits keep what they always did).
home_tunnels(){
  local u cfg st i=0 d live w=4 more=0 cols n x
  cols=$(ui_cols)
  TM_UNITS=()
  while IFS= read -r u; do [ -n "$u" ] && TM_UNITS+=("$u"); done < <(tm_units)
  ui_group "TUNNELS"
  if [ ${#TM_UNITS[@]} -eq 0 ]; then say "   none yet: set one up with 1 or 2"; return 0; fi
  for u in "${TM_UNITS[@]}"; do [ ${#u} -le "$w" ] || w=${#u}; done
  [ "$w" -le 20 ] || w=20
  for u in "${TM_UNITS[@]}"; do
    i=$((i + 1)); [ "$i" -le 9 ] || { more=$((more + 1)); continue; }
    cfg=$(tm_cfg "$u"); st=$(tm_state "$u"); live=""
    case "$st" in running) d="${C_G}●${C_0} up  " ;; starting) d="${C_Y}◐${C_0} wait" ;; failed|failing) d="${C_R}✗${C_0} fail" ;; *) d="${C_Y}○${C_0} off " ;; esac
    if [ "$st" = running ]; then
      [ -f "$cfg" ] && live=$(tm_live_text "$cfg")
      [ -n "$live" ] || live="no live status"
    elif [ "$st" = failing ]; then live="restarting again and again: see its log"; fi
    # too long for the terminal: the words first, then the connections
    n=$((cols - w - 18)); x=$(printf '%s' "$live" | sed 's/\x1b\[[0-9;]*m//g')
    if [ "${#x}" -gt "$n" ]; then live=${live/ paths ok/ ok}; x=${x/ paths ok/ ok}; fi
    if [ "${#x}" -gt "$n" ]; then live=$(printf '%s' "$live" | sed 's/ · [0-9.kM]* conns//'); fi
    say "   ${C_B}t$i${C_0}  $(printf "%-${w}s" "${u:0:$w}")  $d  $live"
  done
  [ "$more" = 0 ] || say "   ${C_D}+$more more: 3${C_0}"
}
main_menu(){
  local CH bld u cfg side
  while :; do
    # the build of the binary installed here: Iran and Kharej must run the same.
    # Empty for an unstamped one, or before any is installed.
    bld=$(bin_build "$BIN"); side=""
    for u in $(tm_units); do cfg=$(tm_cfg "$u"); if [ -f "$cfg" ]; then side=$(tm_role "$cfg"); side=${side% side}; break; fi; done
    ui_head "hs2${side:+ · $side} · $(hostname -s 2>/dev/null || echo server)" "$bld"
    home_tunnels
    ui_group "OPEN"
    say "   t1…t9) a tunnel    l) load balancing, live    3) Tunnel manager"
    ui_group "Set up a tunnel"
    say "   1) Kharej (foreign server, panel side)"
    say "   2) Iran (opens user ports to the panel)"
    ui_group "SERVER"
    say "   4) Status / logs    5) Upgrade (keeps the config)    9) Server doctor"
    say "   6) Backup           7) Restore a backup"
    say "   8) Uninstall hs2 (ALL tunnels; asks before removing the program)"
    say "   n) New menu         0) Exit"
    say ""
    read -rp "Choose [0-9]: " CH </dev/tty || exit 0
    case "$CH" in
      1) setup_kharej; exit 0 ;;
      2) setup_iran; exit 0 ;;
      3) tunnel_manager ;;
      4) status; pause ;;
      5) upgrade; exit 0 ;;
      6) backup >/dev/null; pause ;;
      7) restore; exit 0 ;;
      8) uninstall; exit 0 ;;
      9) server_doctor; pause ;;
      t[1-9]|T[1-9]) CH=${CH:1}
        if [ "$CH" -le ${#TM_UNITS[@]} ]; then tm_tunnel_menu "${TM_UNITS[$((CH - 1))]}"; else warn "There is no tunnel t$CH."; fi ;;
      l|L) lb_live_cli || pause ;;
      n|N) nm_main ;;
      0|q|Q) exit 0 ;;
      *) warn "Invalid choice: a number, t1 or l." ;;
    esac
  done
}
menu_entry
