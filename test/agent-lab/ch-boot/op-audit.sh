#!/usr/bin/env bash
# Per-operation audit of a host's agent journal (development builds only),
# run on a Cloud Hypervisor host test VM of a multi-host lab:
#
#   op-audit.sh HOST [SINCE]
#
# reads the agent's JSON log lines (journalctl -u vrtg-agent-HOST, from SINCE,
# default the unit's whole journal) and prints, per operation id: its kind,
# VM, how many times it was accepted (an acceptance the agent logs again,
# marked replayed, when it replays its journal after a restart is counted
# apart), every step with how many times it started and ended, and its
# terminal events (a retirement counts as one). Then one summary line:
#
#   ops=N accepted-twice=N step-started-twice=N no-terminal=N
#
# An operation accepted or a step started more than once is listed after the
# summary as "REPEAT op=... what=...": whether that is a duplicate execution
# or a recovery replay the design allows (an interrupted step resumed after a
# restart) is the reader's call, with the timestamps printed beside it.
#
# BUNDLE=yes reads the packaged vrtg-agent.service of a host installed from a
# host bundle (../enrolment/host-names.sh); HOST is then only a label.
#
# Run as root INSIDE A DISPOSABLE TEST VM only.
set -euo pipefail

H=${1:?host}
# shellcheck source=../enrolment/host-names.sh
. "$(cd "$(dirname "$0")/../enrolment" && pwd)/host-names.sh"
host_names "$H"
since=()
[ -z "${2:-}" ] || since=(--since "$2")
journalctl -u "$AGENT_UNIT.service" "${since[@]}" -o cat --no-pager | python3 -I -c '
import collections, json, sys
ops = collections.OrderedDict()
def op(i):
    if i not in ops:
        ops[i] = {"kind": "", "vm": "", "accepted": [], "replayed": 0, "steps": collections.OrderedDict(), "terminal": []}
    return ops[i]
for line in sys.stdin:
    if not line.startswith("{"):
        continue
    try:
        e = json.loads(line)
    except ValueError:
        continue
    # The agent names the operation "op_id" (older builds: "op" on its
    # operation lines; storage audit lines carry an unrelated "op").
    i = e.get("op_id") or (e.get("op") if str(e.get("msg", "")).startswith("operation") else None)
    if not i:
        continue
    o = op(i)
    o["kind"] = e.get("kind") or o["kind"]
    o["vm"] = e.get("vm") or o["vm"]
    t = e.get("time", "")
    if e.get("msg") == "operation event":
        ev = e.get("event")
        if ev == "accepted" and e.get("replayed"):
            o["replayed"] += 1
        elif ev == "accepted":
            o["accepted"].append(t)
        elif ev in ("terminal", "retired"):
            # A retired operation (a retire-if-unknown tombstone of an
            # operation the host never received) is closed too.
            o["terminal"].append("%s %s%s" % (t, e.get("state", ""), " replayed" if e.get("replayed") else ""))
    elif e.get("msg") == "operation step":
        s = o["steps"].setdefault(e.get("step", "?"), {"start": [], "end": [], "failed": 0, "retries": 0, "rends": 0, "rfailed": 0})
        if e.get("retry", 0):
            # A run again of a step the executor refused not ready (the
            # refused run did nothing): counted apart, never as a repeat,
            # with its ends and failures.
            if e.get("phase") == "start":
                s["retries"] += 1
            elif e.get("phase") == "end":
                s["rends"] += 1
                if e.get("failed"):
                    s["rfailed"] += 1
            continue
        if e.get("phase") == "start":
            s["start"].append(t)
        elif e.get("phase") == "end":
            s["end"].append(t)
            if e.get("failed"):
                s["failed"] += 1
twice_acc = twice_step = noterm = 0
repeats = []
for i, o in ops.items():
    steps = " ".join("%s:%d/%d%s%s" % (k, len(v["start"]), len(v["end"]), "!" * v["failed"], "+%dr/%de/%df" % (v["retries"], v["rends"], v["rfailed"]) if v["retries"] else "")
                     for k, v in o["steps"].items())
    print("op=%s kind=%s vm=%s accepted=%d replayed=%d steps=[%s] terminal=%s" % (i, o["kind"].replace("OPERATION_KIND_", ""), o["vm"][:8],
          len(o["accepted"]), o["replayed"], steps, "; ".join(o["terminal"]) or "-"))
    if len(o["accepted"]) > 1:
        twice_acc += 1
        repeats.append("REPEAT op=%s what=accepted times=%s" % (i, ",".join(o["accepted"])))
    for k, v in o["steps"].items():
        if len(v["start"]) > 1:
            twice_step += 1
            repeats.append("REPEAT op=%s what=step:%s starts=%s" % (i, k, ",".join(v["start"])))
    if not o["terminal"]:
        noterm += 1
print("ops=%d accepted-twice=%d step-started-twice=%d no-terminal=%d" % (len(ops), twice_acc, twice_step, noterm))
for r in repeats:
    print(r)'
