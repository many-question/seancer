#!/usr/bin/python3
import json
import os
import resource
import signal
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
    assert wrapper.splitlines()[-1].startswith(".include "), "SFE-1802: expected .include in spice section"
else:
    assert wrapper.splitlines()[-1].startswith("include ")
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
if "missing-raw" in source:
    pass
elif "link-raw" in source:
    raw.symlink_to(entry.resolve())
elif "empty-raw" in source:
    raw.mkdir()
elif "zero-raw" in source:
    raw.mkdir()
    (raw / "zero").touch()
elif "nutascii" in args:
    raw.write_text("wave")
else:
    raw.mkdir()
    (raw / "tran.tran").write_text("wave")
    (raw / "nested").mkdir()
    (raw / "nested/index").write_text("info")
if "nested-link" in source:
    (raw / "bad").symlink_to(entry.resolve())
if "one-error" in source:
    print("spectre completes with 1 error, 2 warnings.")
elif "counts-only" in source:
    print("note: 0 errors, 2 warnings")
elif "no-completion" not in source:
    print("spectre completes with 0 errors, 2 warnings, and 3 notices.")
if "late-error" in source:
    print("ERROR: failed")
elif "late-fatal" in source:
    print("FATAL: failed")
elif "late-count" in source:
    print("spectre completes with 1 error, 2 warnings.")
    print("0 errors, 2 warnings")
sys.stdout.flush()
if "sigsegv" in source:
    resource.setrlimit(resource.RLIMIT_CORE, (0, 0))
    os.kill(os.getpid(), signal.SIGSEGV)
if "exit=" in source:
    sys.exit(int(source.split("exit=")[1].split()[0]))
