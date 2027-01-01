#!/usr/bin/env python3
# The classic menu's first screen, tunnel list, Paths screen (protocol and
# direction of each address, eight checked steps) and live view, on a pty under
# the installer's real `set -euo pipefail`, with a fake hs2 and systemctl that
# keep a small world: config, status file, the apply's state file.
#   - every step: success, its own failure, its timeout, Ctrl-C; what is said
#     about the old setting is compared with the config really there;
#   - 0 / 1 / 9 / 20 paths at 80 / 120 / 170 columns: no line wraps, every
#     address is there; ASCII, NO_COLOR; a dash is never 0%;
#   - an older Kharej, GRE off there; no join code is ever printed.
import json, os, pty, re, select, shutil, signal, subprocess, sys, tempfile, time, unicodedata
from concurrent.futures import ThreadPoolExecutor
HERE = os.path.dirname(os.path.abspath(__file__)); INST = os.path.join(HERE, "..", "install.sh")
TOP = tempfile.mkdtemp(); fails = []
CODE = "hs2://v2.c2VjcmV0LWpvaW4tY29kZQ"
src = open(INST, encoding="utf-8").read(); core = src[:src.index('\ncase "${1:-}" in\n')] + "\n"
tail = src[src.index("# ---------- menu ------"):]; tail = tail[:tail.rindex("menu_entry")]
open(TOP + "/core.sh", "w").write(core + tail)
def check(name, good, got=""):
    if os.environ.get("HS2_MENU_SCREENS"):
        with open(os.environ["HS2_MENU_SCREENS"], "a", encoding="utf-8") as fh: fh.write("##### %s\n%s\n" % (name, got))   # every screen as text
    print(("PASS " if good else "FAIL ") + name, flush=True)
    if not good: fails.append(name); print("      got: " + repr(got[-1500:]))
FAKE = r'''#!/usr/bin/env python3
import json, os, sys, time
T, F, a = os.environ["T"], os.environ.get("F", ""), sys.argv[1:]
open(T + "/calls", "a").write(" ".join(a) + "\n")
rd = lambda f: json.load(open(T + "/" + f)); 
def wr(f, x): json.dump(x, open(T + "/" + f + ".n", "w")); os.replace(T + "/" + f + ".n", T + "/" + f)
def state(s, d=""): os.makedirs(T + "/apply", exist_ok=True); wr("apply/hs2-x.json", {"unit": "hs2-x", "state": s, "detail": d, "deadline": int(time.time()) + 300})
def put(kind, ip, v):   # the running tunnel takes the config's setting
    s = rd("s.json")
    for p in s["lb_paths"]:
        if p["local"] != ip: continue
        if F != "nottaken": p[kind] = v
        n = p["links"]
        if F == "nolinks": continue
        if kind == "dir": p["direct_links"] = n if v == "direct" else 0
        elif v in ("gre", "udp"): p["udp_links"] = n // 2 if F == "partial" else n; p["gre_links"] = p["udp_links"] if v == "gre" else 0
        elif v == "tcp": p["udp_links"] = p["gre_links"] = 0
    if kind == "via":
        s["lb_tou"] = [t for t in s.get("lb_tou", []) if not t["path"].startswith(ip + " ")]
        for q in {"gre": ["gre"], "udp": [""], "auto": ["", "gre"]}.get(v, []):
            dead = F == "nocarrier" or F == "udpdead" and q == ""
            if dead:
                for p in s["lb_paths"]:
                    if p["local"] == ip and v != "auto": p["udp_links"] = p["gre_links"] = 0
            s["lb_tou"].append({"path": ip + " > 198.51.100.9", "via": v, "on": not dead, "udp": "198.51.100.9" + ("" if q else ":7000"), "proto": q, "state": "connecting" if dead else "up", "udp_loss_pct": 0.0, "rtt_ms": 75})
    elif v == "auto" and F != "nolinks": s["lb_dirs"] = {ip + ">198.51.100.9": "stays reverse: reverse loses 0.2%, direct not known"}
    wr("s.json", s)
def setc(ip, kind, v):
    c = rd("x.json")
    for e in c["lb"]["iran"]:
        if e["ip"] == ip: e[kind] = v
    wr("x.json", c)
c2 = " ".join(a[:2])
if c2 == "version --features": print("features: zdu" + ("" if F == "oldhere" else " lbdir lbvia") + ("" if F in ("nogre", "oldhere") else " lbgre"))
elif a[0] == "version": print("hs2 v3 [build rel69r-rc15p34]")
elif c2 in ("lb via", "lb dir"):
    kind, ip, v = a[1], a[a.index("--ip") + 1], next(x for x in a if x in ("tcp", "udp", "gre", "auto", "reverse", "direct"))
    cur = next(e for e in rd("x.json")["lb"]["iran"] if e["ip"] == ip).get(kind) or ("tcp" if kind == "via" else "reverse")
    print("on the other server run: hs2 tunnel join --update '@CODE@'")
    if F == "invalid": print("ERROR: lb.iran: weights do not add up (@CODE@)"); print("ERROR: lb.iran: not valid"); sys.exit(1)
    if cur == v: print("no changes."); sys.exit(0)
    if "--dry-run" in a: print("dry run"); sys.exit(0)
    if F == "slowcli": time.sleep(1.5)
    if F == "applyfail": print("ERROR: snapshot: disk full"); sys.exit(1)
    os.replace(T + "/x.json", T + "/x.old"); wr("x.json", json.load(open(T + "/x.old"))); setc(ip, kind, v)
    if F == "unhealthy": os.replace(T + "/x.old", T + "/x.json"); state("rolledback", "health gate: no link serving within 60s"); sys.exit(0)
    if F == "stuck": state("health"); sys.exit(0)
    put(kind, ip, v); state("trial", "healthy")
elif a[0] == "apply":
    if F == "confirmfail": print("ERROR: nothing to confirm @CODE@"); sys.exit(1)
    state("confirmed", "confirmed")
elif a[0] == "rollback":
    if F == "backfail": sys.exit(1)
    os.replace(T + "/x.old", T + "/x.json"); state("rolledback", "manual rollback")
'''.replace("@CODE@", CODE)
INNER = r'''source "$TOP/core.sh"
BIN="$T/hs2"; NM_LANG=en; BACKUP_DIR="$T/bk"; HS2_APPLY_DIR="$T/apply"; UNIT_DIR="$T/u"; MENU_CONF="$T/menu.conf"; CFG_DIR="$T"
[ "$F" != nobackup ] || { : > "$T/file"; BACKUP_DIR="$T/file/x"; }
LBC_TICK=0.1 LBC_T_APPLY=2 LBC_T_SVC=1 LBC_T_CAR=1 LBC_T_LINKS=1 LBC_T_STEADY=1
systemctl(){ case "$*" in
  *ActiveState*) if [ "$F" = down ]; then echo inactive; else echo active; fi ;;
  *MainPID*) echo 0 ;; *is-active*--quiet*) [ "$F" != nosvc ] ;; *is-active*) echo failed; return 3 ;;
  *NRestarts*) echo 0 ;; *ActiveEnterTimestamp*) date ;; *is-enabled*) echo enabled ;; *) return 1 ;; esac; }
ping(){ return 0; }; ip(){ return 0; }; journalctl(){ :; }
status_path(){ [ "$F" = stale ] || sed -i "s/\"updated\": [0-9]*/\"updated\": $(date +%s)/" "$T/s.json"; echo "$T/s.json"; }
pause(){ say "PAUSED"; }; nm_pause(){ pause; }
'''
def world(n=3, **kw):
    T = tempfile.mkdtemp(dir=TOP); os.mkdir(T + "/u")
    ips = ["192.0.2.%d" % i for i in range(1, n + 1)]
    if kw.get("v6") and n > 1: ips[-1] = "2001:db8:5:2:1d4:3e:91c0:94d2"
    vias = ["gre", "auto", "udp"]
    iran = [{"ip": ip, "weight": 100 // max(n, 1), **({"via": vias[i % 3]} if kw.get("mix") else {})} for i, ip in enumerate(ips)]
    json.dump({"mode": "dial", "carrier": "l3mtcp", "reverse": True, "addr": "192.0.2.1:443", "iface": "hs0", "peer_ip": "10.0.0.2", "shared_key": "SECRETKEYSECRETKEY", "lb": {"enabled": True, "mode": "auto", "iran": iran, "kharej": []}}, open(T + "/x.json", "w"))
    ps = [{"local": e["ip"], "remote": "198.51.100.9", "links": 16, "target": 16, "users": 5, "down_mbit": 30.5 + i, "up_mbit": 4, "loss_down_pct": 0.4, "rtt_p50_ms": 76, "share_pct": 10, "state": "ok", "dir": "reverse", "via": e.get("via", "tcp")} for i, e in enumerate(iran)]
    tou = []
    for i, (p, e) in enumerate(zip(ps, iran)):
        v = e.get("via")
        if v in ("gre", "auto") and i % 6 != 3 and ":" not in e["ip"]: p["udp_links"] = p["gre_links"] = 16; tou.append({"path": e["ip"] + " > 198.51.100.9", "via": v, "udp": "198.51.100.9", "proto": "gre", "state": "up", "udp_loss_pct": 0.0, "rtt_ms": 75})
        elif v == "gre": p.update(loss_down_pct=55.2, auto_reason="cut: loss 55%", links=2); tou.append({"path": e["ip"] + " > 198.51.100.9", "via": v, "udp": "198.51.100.9", "proto": "gre", "state": "down", "udp_loss_pct": 0, "rtt_ms": 0, "why": "GRE does not get through", "at": kw.get("since", 1767225240)})
        elif v == "udp": p["udp_links"] = 9; tou.append({"path": e["ip"] + " > 198.51.100.9", "via": v, "udp": "198.51.100.9:7000", "state": "up", "udp_loss_pct": 1.2, "rtt_ms": 80})
    s = {"updated": int(time.time()), "role": "Iran side", "dir": "reverse", "lb_side": "listen", "lb_mode": "auto", "lb_reload": True, "lb_peer_advert": True, "links": sum(p["links"] for p in ps), "users": 6321, "lb_paths": ps, "lb_tou": tou, "lb_total": {"down_mbit": 280.4, "up_mbit": 43.1}}
    s.update(kw.get("st", {})); json.dump(s, open(T + "/s.json", "w"))
    open(T + "/hs2", "w").write(FAKE); os.chmod(T + "/hs2", 0o755)
    open(T + "/u/hs2-x.service", "w").write("[Service]\nExecStart=%s/hs2 run -c %s/x.json\n" % (T, T))
    return T
def run(T, call, keys, F="", cols=100, env=None, intr=None, lines=60, t=25):
    """keys: [(regex awaited, text sent)]; intr: a regex after which Ctrl-C is sent once"""
    open(T + "/inner.sh", "w").write(INNER + call + "\necho CALL_DONE\n")
    e = {k: v for k, v in os.environ.items() if k not in ("LC_ALL", "LC_CTYPE", "LANG", "NO_COLOR")}
    e.update(TOP=TOP, T=T, F=F, TERM="xterm", LANG="C.UTF-8", COLUMNS=str(cols), LINES=str(lines)); e.update(env or {})
    pid, fd = pty.fork()
    if pid == 0: os.execvpe("bash", ["bash", T + "/inner.sh"], e)
    import fcntl, struct, termios
    fcntl.ioctl(fd, termios.TIOCSWINSZ, struct.pack("HHHH", lines, cols, 0, 0))
    buf, at, end, keys = "", 0, time.time() + t, list(keys); raw = b""
    while time.time() < end:
        r, _, _ = select.select([fd], [], [], 0.1)
        if r:
            try: d = os.read(fd, 65536)
            except OSError: break
            if not d: break
            raw += d; buf = raw.decode("utf-8", "replace")
        if intr and (intr(T) if callable(intr) else re.search(intr, buf)): os.write(fd, b"\x03"); intr = None
        if keys:
            m = re.compile(keys[0][0]).search(buf, at)
            if m: at = m.end(); os.write(fd, keys.pop(0)[1].encode())
    else: buf += "\nTIMEOUT"; os.kill(pid, signal.SIGKILL)
    os.close(fd)
    try: os.waitpid(pid, 0)
    except ChildProcessError: pass
    return buf.replace("\r\n", "\n")
strip = lambda s: re.sub(r"\033(\[[0-9;?]*[A-Za-z]|\[2J)", "", s)
def final(s):  # what stays on the screen: the text after the last \r of each line
    return "\n".join(l.split("\r")[-1] for l in strip(s).split("\n"))
ALL = []
def go(T, key, F="", ask="y\n", keys=None, row="1", **kw):
    k = [("Enter back: ", row + "\n"), (r"Choose \(Enter = back\): ", key + "\n")] + ([(r"one already set\): ", "k.example.com\n")] if key in "56" else []) + [(r"Start\? \[Y/n\]: ", "\n")] + ([(r"Keep it[^:]*: ", ask)] if ask else []) + [(r"PAUSED[\s\S]*Enter back: ", "\n")]
    o = run(T, 'lb_set hs2-x "$T/x.json"', keys or k, F, **kw); ALL.append(o); return o
via = lambda T, i=0, k="via": json.load(open(T + "/x.json"))["lb"]["iran"][i].get(k) or ("tcp" if k == "via" else "reverse")
calls = lambda T: open(T + "/calls").read()
step = lambda o, n: next((l.strip() for l in final(o).split("\n") if "[%d/8]" % n in l), "")
mark = lambda o, n: (re.search(r"\[%d/8\] .{26}(\S)" % n, step(o, n)) or [0, "?"])[1]
marks = lambda o: "".join(mark(o, n) for n in range(1, 9))

def t_success():
    for key, kind, v, want in (("7", "via", "gre", "✓✓✓✓✓✓✓✓"), ("2", "via", "udp", "✓✓✓✓✓✓✓✓"), ("3", "via", "auto", "✓✓✓✓✓✓✓✓"), ("5", "dir", "direct", "✓✓✓✓––✓✓"), ("6", "dir", "auto", "✓✓✓✓––✓✓")):
        T = world(); o = go(T, key)
        check("%s %s: the eight steps, saved" % (kind, v), marks(o) == want and via(T, 0, kind) == v and "apply --confirm -u hs2-x" in calls(T) and "CALL_DONE" in o and "rollback" not in calls(T), marks(o) + final(o))
        if v == "gre": check("gre: real figures in the steps", "hs2-tougre@x running" in step(o, 5) and "ping 75 ms, loss 0.0%" in step(o, 6) and "16/16 links" in step(o, 7) and len(os.listdir(T + "/bk")) == 1, final(o))
        if v == "auto" and kind == "via": check("via auto: step 7 is the measuring, not a switch", "Measuring started" in step(o, 7) and "links now on TCP" in re.sub(r"\s+", " ", final(o)), final(o))
        if v == "direct": check("direct: the Kharej domain is passed", "--host k.example.com direct" in calls(T), calls(T))
    T = world(mix=True); o = go(T, "1"); check("gre -> tcp: carrier steps not needed, links counted", marks(o) == "✓✓✓✓––✓✓" and via(T) == "tcp", marks(o) + final(o))
    T = world(); o = go(T, "7", "partial"); check("partly moved: the real count, and that the rest follow", mark(o, 7) == "✓" and "8/16 links" in step(o, 7), final(o))
    T = world(mix=True); o = go(T, "7", ask=None); check("already set: no trial, nothing saved", marks(o) == "✓✓✓–✓✓✓–" and "apply" not in calls(T) and "already set" in step(o, 3), marks(o) + final(o))
def t_fail():
    for F, n, why in (("down", 1, "not running"), ("stale", 1, "no live status"), ("nobackup", 2, "could not write"), ("invalid", 3, "not valid"), ("applyfail", 4, "disk full"), ("unhealthy", 4, "no link serving"), ("stuck", 4, "no healthy answer"), ("nottaken", 4, "did not take it"), ("nosvc", 5, "is failed"), ("confirmfail", 8, "hs2 gave no reason|nothing to confirm")):
        T = world()
        if F == "stale": s = json.load(open(T + "/s.json")); s["updated"] -= 100; json.dump(s, open(T + "/s.json", "w"))
        o = go(T, "7", F, ask="y\n" if n == 8 else None); m = marks(o)
        flat = re.sub(r"\s+", " ", final(o))
        said = "The old setting is back" in flat if n >= 4 and F != "applyfail" else "Nothing was changed" in flat
        check("step %d fails (%s): ✗, its reason, nothing after it, config as before" % (n, F), m[n - 1] == "✗" and set(m[:n - 1]) <= {"✓"} and m[n:] == "?" * (8 - n) and re.search(why, flat) and said and via(T) == "tcp" and "CALL_DONE" in o, m + final(o))
    T = world(); o = go(T, "7", "backfail", ask="n\n"); check("going back fails: says when it goes back by itself", "goes back by itself at" in re.sub(r"\s+", " ", final(o)) and "The old setting is back." not in o, final(o))
def t_warn():
    for a, v in (("n\n", "tcp"), ("\n", "tcp"), ("y\n", "gre")):
        T = world(); o = go(T, "7", "nocarrier", ask=a)
        check("GRE gets no answer, %r: warned, TCP meanwhile, %s" % (a, v), marks(o)[5:7] == "!!" and "runs on TCP until GRE opens" in re.sub(r"\s+", " ", final(o)) and via(T) == v and ("✓" == mark(o, 8)) == (v == "gre"), marks(o) + final(o))
    T = world(); o = go(T, "7", "nolinks", ask="\n"); check("no link uses it: a warning, not ✓; Enter goes back", mark(o, 7) == "!" and via(T) == "tcp", final(o))
    T = world(); o = go(T, "3", "udpdead"); check("auto with one way closed: says which", mark(o, 6) == "✓" and "UDP gets no answer" in step(o, 6) and "GRE ping" in re.sub(r"\s+", " ", final(o)), final(o))
    T = world(); o = go(T, "7", ask="n\n"); check("not kept: back at once", via(T) == "tcp" and "The old setting is back" in o and mark(o, 8) == "–", final(o))
def t_intr():
    for F, rx, n in (("slowcli", lambda T: os.path.exists(T + "/calls") and "--confirm-within" in calls(T), 4), ("stuck", r"\[4/8\][^\n]*health", 4), ("nosvc", r"\[5/8\][^\n]*starting", 5), ("nocarrier", r"\[6/8\][^\n]*no answer", 6), ("nolinks", r"\[7/8\][^\n]*0/16", 7), ("", r"Keep it\?", 8)):
        T = world(); o = go(T, "7", F, ask=None, intr=rx)
        c = calls(T).split("\n")
        check("Ctrl-C in step %d: old setting back, lock released, the menu goes on" % n, via(T) == "tcp" and "Interrupted" in o and "The old setting is back" in o and c.index([x for x in c if x.startswith("rollback")][0]) < len(c) - 1 - c[::-1].index([x for x in c if x.startswith("config unlock")][0]) and "CALL_DONE" in o and "stopped unexpectedly" not in o if any(x.startswith("rollback") for x in c) else False, final(o))
def t_impossible():
    T = world(st={"lb_tou_note": "the Kharej server has no UDP port open for this (there: hs2 lb udp-listen), or runs an older hs2"}); o = go(T, "7", ask=None, keys=[("Enter back: ", "1\n"), (r"Choose \(Enter = back\): ", "7\n"), (r"PAUSED[\s\S]*Enter back: ", "\n")])
    check("Kharej without carriers: shown with the reason, not run", "7  GRE      not possible: Kharej has no carrier port open" in strip(o) and "lb via" not in calls(T) and "GRE off · UDP off" in o, final(o))
    T = world(st={"lb_tou_note": "192.0.2.7: the Kharej server does not take GRE (there: hs2 lb udp-listen --gre), runs an older hs2, or still ends the links of the former carrier"}); o = go(T, "7", keys=[("Enter back: ", "1\n"), (r"Choose \(Enter = back\): ", "7\n"), (r"PAUSED[\s\S]*Enter back: ", "\n")])
    check("GRE off on Kharej: 7 not possible, 2 and 3 are", "not possible: GRE is off on Kharej" in strip(o) and "2  UDP      the same" in strip(o) and "lb via" not in calls(T), final(o))
    T = world(st={"lb_peer_advert": False}); o = go(T, "3", keys=[("Enter back: ", "1\n"), (r"Choose \(Enter = back\): ", "3\n"), (r"PAUSED[\s\S]*Enter back: ", "\n")])
    check("an older Kharej: not possible, with the reason", "not possible: Kharej runs an older hs2" in strip(o) and "lb via" not in calls(T), final(o))
    T = world(3, v6=True); o = go(T, "7", row="3"); check("IPv6: GRE, its own service", via(T, 2) == "gre" and "hs2-tougre6@x running" in strip(o) and "hs2-tougre@x" not in strip(o), final(o))
    T = world(3, v6=True); open(T + "/u/hs2-tougre6@.service", "w").close(); o = go(T, "3", row="3"); check("IPv6, auto: UDP and GRE", via(T, 2) == "auto" and "hs2-tou@x, hs2-tougre6@x running" in strip(o), final(o))
    T = world(3, v6=True); o = go(T, "3", row="3"); check("IPv6, auto, an hs2 without GRE there: UDP only", via(T, 2) == "auto" and "hs2-tou@x running" in strip(o), final(o))
    T = world(); os.mkdir(T + "/apply"); json.dump({"unit": "hs2-x", "state": "trial"}, open(T + "/apply/hs2-x.json", "w")); o = go(T, "7", ask=None)
    check("another change on trial: refused, and left alone", mark(o, 1) == "✗" and "still on trial" in o and "rollback -u hs2-x --lang" not in calls(T), final(o))
def t_all():
    T = world(3, v6=True); o = go(T, "7", row="a", ask=None); check("all: one by one, IPv6 too", [via(T, i) for i in range(3)] == ["gre", "gre", "gre"] and "All 3 addresses done" in o, final(o))
    T = world(3); o = go(T, "7", "nosvc", row="a", ask=None); check("all: stops at the first failure", "Stopped at 192.0.2.1 (1 of 3)" in strip(o) and calls(T).count("--dry-run") == 1, final(o))
wd = lambda s: sum(2 if unicodedata.east_asian_width(c) in "WF" else 1 for c in s)
def t_screens():
    for n in (0, 1, 9, 20):
        for cols in (80, 120, 170):
            T = world(n, mix=True, v6=True); o = final(go(T, "", keys=[("Enter back: ", "\n")] if n else [], cols=cols))
            ips = [e["ip"] for e in json.load(open(T + "/x.json"))["lb"]["iran"]]
            check("Paths, %d paths, %d columns: no line too long, every address there" % (n, cols), max(map(wd, o.split("\n"))) <= cols and all((ip if cols > 80 or ":" not in ip else "2001:db8") in o for ip in ips) and "CALL_DONE" in o, o)
            l = final(run(T, 'lb_live_cli hs2-x --once', [], cols=cols)); ALL.append(l); num = len(ips)
            tot = len(re.findall(r"(?m)^  [●○*] (?:\d|2001)", l)) + sum(int(x) for x in re.findall(r"(\d+) (?:cut|without links|not in use)(?=[ ,(])", l))
            if n: check("live, %d paths, %d columns: fits, and the addresses add up" % (n, cols), max(map(wd, l.split("\n"))) <= cols and tot == num + l.count("198.51.100.9") - l.count("go to") * l.split("go to")[-1].split("\n")[0].count("198.51.100.9") , "%d %d" % (tot, num) + l)
            h = final(run(T, 'main_menu', [(r"Choose \[0-9\]: ", "0\n")], cols=cols)); check("first screen, %d paths, %d columns" % (n, cols), max(map(wd, h.split("\n"))) <= cols and "t1" in h and "↓ 280 ↑ 43" in h and (n == 0 or re.search(r"/%d (paths )?ok" % n, h)), h)
    T = world(4, mix=True, since=int(time.time()) - 60); o = final(go(T, "", keys=[("Enter back: ", "4\n"), (r"Choose \(Enter = back\): ", "\n"), ("Enter back: ", "\n")])); hm = time.strftime("%H:%M", time.localtime(time.time() - 60))
    check("Paths: a blocked GRE says since when, and what runs", re.search(r"GRE blocked since \d\d:\d\d, on TCP \(55% loss\), parked", o) and "GRE → TCP (backup)" in o and re.search(r"192\.0\.2\.1 +reverse +GRE +– +– +0\.0% +16/16", o), o)
    l = final(run(T, 'lb_live_cli hs2-x --once', [], cols=120)); check("live: the blocked GRE is the reason, not 'replace'", re.search(r"192\.0\.2\.4: GRE blocked since \d\d:\d\d, on TCP \(55% loss\), parked", l) and "replace" not in l and "carriers go to: GRE 198.51.100.9" in l, l)
    T = world(3); s = json.load(open(T + "/s.json")); s["lb_pairs"] = s["lb_paths"][:1]; del s["lb_paths"][2]; json.dump(s, open(T + "/s.json", "w")); l = final(run(T, 'lb_live_cli hs2-x --once', [], cols=120)); check("live: an address only lb_paths or the config names is still there", all("192.0.2.%d" % i in l for i in (1, 2, 3)) and "1 not in use" in l, l)
    for env, nm in (({"LANG": "C"}, "ASCII"), ({"NO_COLOR": "1"}, "NO_COLOR")):
        T = world(4, mix=True); o = "".join((go(T, "7", env=env, row="2"), run(T, 'lb_live_cli hs2-x --once', [], env=env), run(T, 'main_menu', [(r"Choose \[0-9\]: ", "3\n"), ("Choose: ", "1\n"), ("Choose: ", "0\n"), ("Choose: ", "0\n"), (r"Choose \[0-9\]: ", "0\n")], env=env)))
        check("%s on every screen" % nm, "CALL_DONE" in o and "Delete this tunnel" in o and ((not re.search(r"[^\x00-\x7f]", o)) if nm == "ASCII" else "\033[1;" not in o and "\033[2m" not in o and "\033[0" not in o), (re.findall(r".{20}[^\x00-\x7f].{10}", o) or [o])[0] if nm == "ASCII" else str(re.findall(r".{20}\033\[[0-9;]+m.{10}", o)[:3]) + o[-300:])
    T = world(3, mix=True); o = run(T, 'main_menu', [(r"Choose \[0-9\]: ", "t1\n"), ("Choose: ", "e\n"), ("Enter back: ", "\n"), ("Choose: ", "0\n"), (r"Choose \[0-9\]: ", "l\n"), ("every|set", "\n"), (r"Choose \[0-9\]: ", "0\n")]); ALL.append(o)
    check("t1, e and l from the first screen", "PATHS · hs2-x" in strip(o) and "Load balancing — live" in strip(o) and "stopped unexpectedly" not in o, final(o))
    o = run(T, 'rm -f "$MENU_CONF"; nm_main(){ echo NEWMENU; }; main_menu(){ echo CLASSICMENU; }; eval "$(sed -n "/^menu_entry()/,/^}/p" "$TOP/core.sh")"; menu_entry; echo default_menu=new > "$MENU_CONF"; menu_entry', []); check("no default_menu: classic; default_menu=new: new", "CLASSICMENU\nNEWMENU" in o, o)
try:
    jobs = [f for n, f in sorted(globals().items()) if n.startswith("t_") and (len(sys.argv) < 2 or n in sys.argv[1:])]
    with ThreadPoolExecutor(8) as ex:
        for f in [ex.submit(j) for j in jobs]: f.result()
    check("no join code and no key on any screen", not any("c2VjcmV0" in o or "SECRETKEY" in o for o in ALL))
finally: shutil.rmtree(TOP, ignore_errors=True)
print("%d failed" % len(fails)); sys.exit(bool(fails))
