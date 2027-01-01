#!/bin/bash
# GRE in the menu, on a pty: the "direction and protocol" screen (key e, 7)
# calls `hs2 lb via --ip IP gre` and confirms; it is not offered by an hs2
# without lbgre; the live view writes GRE / GRE (n/m); IPv6 rows take it
# too; what hs2 refuses is shown and not confirmed.
set -uo pipefail
HERE=$(cd "$(dirname "$0")" && pwd); INST="$HERE/../install.sh"
T=$(mktemp -d); trap 'rm -rf "$T"' EXIT
fail=0; check(){ if eval "$2"; then echo "PASS $1"; else echo "FAIL $1"; fail=1; fi; }
command -v script >/dev/null 2>&1 || { echo "SKIP (script(1) not installed)"; exit 0; }
awk '/^case "\$\{1:-\}" in$/{exit} {print}' "$INST" > "$T/core.sh"
cat > "$T/hs2" <<'B'
#!/bin/bash
echo "$*" >> "$T/calls"
case "$1 ${2:-}" in
  "version --features") echo "features: zdu lbdir lbvia ${GF:-}" ;;
  "lb via") case "$*" in *192.0.2.9*) echo "ERROR: refused"; exit 1 ;; *--dry-run*) exit 0 ;; esac; echo ok
    sed -i 's/"links":4,"udp_links":4,"via":"udp"/"links":4,"udp_links":4,"gre_links":4,"via":"gre"/; s#"lb_tou":\[#&{"path":"192.0.2.2 > 192.0.2.9","proto":"gre","state":"up","udp":"192.0.2.9","rtt_ms":75},#' "$T/s.json"
    mkdir -p "$T/apply"; echo '{"unit": "hs2-x", "state": "trial"}' > "$T/apply/hs2-x.json" ;;
  "apply --confirm") echo '{"unit": "hs2-x", "state": "confirmed"}' > "$T/apply/hs2-x.json" ;;
  "rollback -u") echo '{"unit": "hs2-x", "state": "rolledback"}' > "$T/apply/hs2-x.json" ;;
esac
exit 0
B
chmod +x "$T/hs2"
cat > "$T/x.json" <<'J'
{"mode":"dial","lb":{"enabled":true,"iran":[{"ip":"192.0.2.1","via":"gre"},{"ip":"192.0.2.2","via":"udp"},{"ip":"2001:db8::1"},{"ip":"192.0.2.9"},{"ip":"192.0.2.3","via":"auto"}]}}
J
mk(){ cat > "$T/s.json" <<'J'
{"updated": 1, "links": 12, "lb_paths":[{"local":"192.0.2.1","remote":"192.0.2.9","links":4,"udp_links":3,"via":"gre"},{"local":"192.0.2.2","remote":"192.0.2.9","links":4,"udp_links":4,"via":"udp"},{"local":"192.0.2.3","remote":"192.0.2.9","links":4,"udp_links":4,"gre_links":4,"via":"auto"}]}
J
}
cat > "$T/inner.sh" <<'INNER'
source "$T/core.sh"
BIN="$T/hs2"; NM_LANG=en
systemctl(){ case "$*" in *ActiveState*) echo active ;; *is-active*) return 0 ;; *) return 1 ;; esac; }; pause(){ :; }; nm_pause(){ :; }
status_path(){ sed -i "s/\"updated\": [0-9]*/\"updated\": $(date +%s)/" "$T/s.json"; echo "$T/s.json"; }
BACKUP_DIR="$T/bk"; HS2_APPLY_DIR="$T/apply"; LBC_TICK=0.1; LBC_T_LINKS=2; LBC_T_STEADY=1; LBC_T_CAR=2
lb_set hs2-x "$T/x.json"; echo LB_SET_DONE
INNER
run(){ rm -rf "$T/calls" "$T/apply"; mk; printf "$1" | script -qec "T='$T' GF='${G-lbgre}' TERM=xterm COLUMNS=100 LANG=en_US.UTF-8 bash '$T/inner.sh'" /dev/null 2>&1; }
export T
out=$(run '2\n7\ny\ny\n\n')
check "key 7: hs2 lb via --ip IP gre, then confirm" 'grep -q "^lb via -u hs2-x --ip 192.0.2.2 gre --yes" "$T/calls" && grep -q "^apply --confirm -u hs2-x" "$T/calls" && echo "$out" | grep -q LB_SET_DONE'
check "the rows say gre and GRE 3/4, udp and UDP" 'echo "$out" | grep -qE "192.0.2.1 .* GRE \(3/4\) " && echo "$out" | grep -qE "192.0.2.2 .* UDP  "'
out=$(run '2\n7\nn\n\n')
check "auto that chose GRE says so" 'echo "$out" | grep -qE "192.0.2.3 .* auto → GRE"'
out=$(run '2\n7\ny\nn\n\n')
check "not kept: no confirm, back at once" '! grep -q "^apply --confirm" "$T/calls" && grep -q "^rollback -u hs2-x" "$T/calls"'
out=$(run '3\n7\ny\ny\n\n')
check "IPv6 row: taken, its own service" 'grep -q "^lb via -u hs2-x --ip 2001:db8::1 gre --yes" "$T/calls" && echo "$out" | grep -q "start hs2-tougre6@x" && ! echo "$out" | grep -q "start hs2-tougre@x"'
out=$(run '4\n7\ny\n\n\n')
check "refused by hs2: its words, no confirm" 'echo "$out" | grep -q "refused" && ! grep -q "^apply --confirm" "$T/calls"'
out=$(G= run '2\n7\n\n\n')
check "an hs2 without lbgre: not offered, not run" '! echo "$out" | grep -q "7.*GRE  .*inside GRE" && ! grep -q "^lb via" "$T/calls"'
# the GRE carrier's template is no tunnel: listed, it was walked by upgrade and uninstall
mkdir -p "$T/u"; for u in hs2 hs2-x hs2-tou@ hs2-tougre@ hs2-tougre6@; do echo "ExecStart=/x/hs2 run -c /etc/hs2/x.json" > "$T/u/$u.service"; done
out=$(UNIT_DIR="$T/u" bash -c 'eval "$(sed -n "/^tm_units()/,/^}/p" "$1")"; tm_units | sort | tr "\n" " "' _ "$INST")
check "the carriers' templates are not listed as tunnels" '[ "$out" = "hs2 hs2-x " ]'
exit "$fail"
