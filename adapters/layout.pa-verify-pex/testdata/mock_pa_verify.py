#!/usr/bin/python3
"""Synthetic pa-verify fixture. Record only logical flags in its JSON."""
import json
from pathlib import Path
import sys

args = sys.argv[1:]
mounts = []
while args[0] == "--read-only":
    mounts.append(args[1])
    del args[:2]
if mounts:
    assert args.pop(0) == "--"
op = args[0]
assert args[-1] == "--json"


def arg(name):
    return args[args.index(name) + 1]


root = arg("--pdk")
assert not mounts or mounts[0] == root
assert Path(arg("--gds")).read_text() == "layout"
if "--schematic" in args:
    assert Path(arg("--schematic")).read_text() == "schematic"
top = arg("--top")
print(str(Path.cwd()), *mounts, __file__, "/srv/legacy/private/trace", file=sys.stderr)
if top == "BROKEN":
    sys.exit("tool failed")
if top == "INVALID":
    print("not JSON")
    sys.exit(0)

result = dict(ok=top != "FAIL", deck=root + "/deck", nested=[{root: str(Path.cwd())}],
              variables=[args[i+1] for i, v in enumerate(args) if v == "--var"],
              layout=arg("--gds"), mounted=len(mounts), schematic="--schematic" in args)
if top == "ERROR":
    result["error"] = root + "/failed"
if op == "pex":
    result.update(stack_file=root + "/stack", out_file=str(Path(arg("--out")).resolve()),
                  substrate_net="GND", nets_extracted=4, total_cap_fF=5.5, capacitors_count=2,
                  resistors_count=int(arg("--mode") == "rc"), omitted_unmatched_nets=["omitted"],
                  coupling="--coupling" in args, mode=arg("--mode"))
    assert ("--coupling" in args) != ("--no-coupling" in args)
    path = Path(arg("--out"))
else:
    result.update(engine="pv-engine-strmrun", strmrun_returncode=int(top == "ENGINE"),
                  report_file=str(Path(arg("--report")).resolve()))
    path = Path(arg("--report"))
if op == "drc":
    result.update(total_violations=7 if top == "FAIL" else 0, rules_checked=2,
                  violations={"spacing": 2, "width": 5} if top == "FAIL" else {})
    if top == "MALFORMED":
        result["total_violations"] = True
elif op == "lvs":
    assert "--schematic" in args
    Path(arg("--extracted")).write_text("* " + root)
    result.update(matched=top != "FAIL", mismatches=int(top == "FAIL"), schematic_devices=3,
                  extracted_devices=3, subckt=arg("--subckt") if "--subckt" in args else top)
    if top == "MALFORMED":
        result.pop("matched")
    if top == "COUNT":
        result["mismatches"] = 1
else:
    assert op == "pex"
if top == "LINK":
    path.symlink_to(Path(arg("--gds")).resolve())
elif top != "MISSING":
    path.write_text("* " + root + "/source\n")
print(json.dumps(result))
sys.exit(int(top == "FAIL" and op != "pex"))
