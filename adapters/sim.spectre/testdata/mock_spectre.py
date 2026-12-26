#!/usr/bin/python3
import json
from pathlib import Path
import sys
import time

args = sys.argv[1:]
Path("argv.json").write_text(json.dumps(args))
if "-I" in args:
    print("SPECTRE-132: expected -I<dir> as one argument", file=sys.stderr)
    sys.exit(2)
assert "-I_input" in args
assert "-log" in args
wrapper = Path("seancer_run.scs").read_text()
entry = Path(wrapper.splitlines()[-1].split('"')[1])
assert entry.parts[0] == "_input" and entry.is_file()
source = entry.read_text()
if 'include "../models/cell.scs"' in source:
    assert (entry.parent / "../models/cell.scs").read_text() == "// bundled"
if source.startswith("* spice"):
    assert wrapper.splitlines()[-2] == "simulator lang=spice"
print("Version 26.1.0.427 64bit", flush=True)
print("Transient Analysis " + chr(96) + "tran': time = (0 s -> 1 ns)", flush=True)
if "wait-for-test" in source:
    for _ in range(200):
        if Path("continue").exists():
            break
        time.sleep(0.02)
    else:
        sys.exit(9)
if "sim-error" in source:
    print("spectre completes with 1 error, 0 warnings, and 2 notices.", file=sys.stderr)
    sys.exit(7)
raw = Path(args[args.index("-raw") + 1])
if "nutascii" in args:
    raw.write_text("wave")
else:
    raw.mkdir()
    (raw / "tran.tran").write_text("wave")
    (raw / "nested").mkdir()
    (raw / "nested/index").write_text("info")
print("spectre completes with 0 errors, 2 warnings, and 3 notices.", file=sys.stderr)
