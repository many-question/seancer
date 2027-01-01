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

negative = top in ("FAIL", "PY_FAIL", "FALSE_PASS", "MISSING_FAIL")
result = dict(ok=not negative, deck=root + "/deck", nested=[{root: str(Path.cwd())}],
              variables=[args[i+1] for i, v in enumerate(args) if v == "--var"],
              layout=arg("--gds"), mounted=len(mounts), schematic="--schematic" in args)
if top == "ERROR":
    result["error"] = root + "/failed"
path = Path(arg("--report"))
if top.startswith("PY_"):
    result.update(engine="python-klayout-db")
else:
    result.update(engine="pv-engine-strmrun", strmrun_returncode=int(top == "ENGINE"),
                  report_file=str(path.resolve()))
    if top == "LINK":
        path.symlink_to(Path(arg("--gds")).resolve())
    elif top == "EMPTY":
        path.touch()
    elif top not in ("MISSING", "MISSING_FAIL"):
        path.write_text("* " + root + "/source\n")
if op == "drc":
    result.update(total_violations=7 if negative else 0, rules_checked=2,
                  violations={"spacing": 2, "width": 5} if negative else {})
    if top == "MALFORMED":
        result["total_violations"] = True
elif op == "lvs":
    assert "--schematic" in args
    Path(arg("--extracted")).write_text("* " + root)
    result.update(matched=not negative, mismatches=int(negative), schematic_devices=3,
                  extracted_devices=3, subckt=arg("--subckt") if "--subckt" in args else top)
    if top == "MALFORMED":
        result.pop("matched")
    if top == "COUNT":
        result.update(ok=False, mismatches=1)
if top == "FALSE_PASS":
    result["ok"] = True
if top == "FALSE_FAIL":
    result["ok"] = False
if top == "NO_OK":
    del result["ok"]
print(json.dumps(result))
sys.exit(int(negative or top in ("FALSE_FAIL", "BAD_EXIT")))
