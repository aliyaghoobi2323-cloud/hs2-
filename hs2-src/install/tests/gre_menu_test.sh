#!/bin/bash
# GRE in the menu, on a pty: the "direction and protocol" screen (key e, 7)
# calls `hs2 lb via --ip IP gre` and confirms; it is not offered by an hs2
# without lbgre; the live view writes GRE / GRE (n/m); an IPv6 row is refused
# by hs2 itself (its text is shown, nothing confirmed).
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
  "lb via") case "$*" in *2001:db8*) echo "ERROR: via gre is IPv4 only"; exit 1 ;; esac; echo ok ;;
esac
exit 0
B
chmod +x "$T/hs2"
cat > "$T/x.json" <<'J'
{"mode":"dial","lb":{"enabled":true,"iran":[{"ip":"192.0.2.1","via":"gre"},{"ip":"192.0.2.2","via":"udp"},{"ip":"2001:db8::1"}]}}
J
cat > "$T/s.json" <<'J'
{"lb_paths":[{"local":"192.0.2.1","remote":"192.0.2.9","links":4,"udp_links":3,"via":"gre"},{"local":"192.0.2.2","remote":"192.0.2.9","links":4,"udp_links":4,"via":"udp"}]}
J
cat > "$T/inner.sh" <<'INNER'
source "$T/core.sh"
BIN="$T/hs2"; NM_LANG=en
systemctl(){ return 1; }; status_path(){ echo "$T/s.json"; }; pause(){ :; }; nm_pause(){ :; }
lb_set hs2-x "$T/x.json"; echo LB_SET_DONE
INNER
run(){ rm -f "$T/calls"; printf "$1" | script -qec "T='$T' GF='${G-lbgre}' TERM=xterm LANG=en_US.UTF-8 bash '$T/inner.sh'" /dev/null 2>&1; }
export T
out=$(run '2\n7\ny\n\n')
check "key 7: hs2 lb via --ip IP gre, then confirm" 'grep -q "^lb via -u hs2-x --ip 192.0.2.2 gre --yes" "$T/calls" && grep -q "^apply --confirm -u hs2-x" "$T/calls" && echo "$out" | grep -q LB_SET_DONE'
check "the rows say gre and GRE 3/4, udp and UDP" 'echo "$out" | grep -qE "192.0.2.1 .* gre +GRE 3/4" && echo "$out" | grep -qE "192.0.2.2 .* udp +UDP"'
out=$(run '2\n7\nn\n\n')
check "not kept: no confirm" '! grep -q "^apply --confirm" "$T/calls"'
out=$(run '3\n7\n\n\n')
check "IPv6: refused with hs2s words" 'echo "$out" | grep -q "IPv4 only" && ! grep -q "^apply --confirm" "$T/calls"'
out=$(G= run '2\n7\n\n\n')
check "an hs2 without lbgre: not offered, not run" '! echo "$out" | grep -q "7) GRE" && ! grep -q "^lb via" "$T/calls"'
# the GRE carrier's template is no tunnel: listed, it was walked by upgrade and uninstall
mkdir -p "$T/u"; for u in hs2 hs2-x hs2-tou@ hs2-tougre@; do echo "ExecStart=/x/hs2 run -c /etc/hs2/x.json" > "$T/u/$u.service"; done
out=$(UNIT_DIR="$T/u" bash -c 'eval "$(sed -n "/^tm_units()/,/^}/p" "$1")"; tm_units | sort | tr "\n" " "' _ "$INST")
check "the carriers' templates are not listed as tunnels" '[ "$out" = "hs2 hs2-x " ]'
exit "$fail"
