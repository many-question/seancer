#!/usr/bin/python3
import json
import os
from pathlib import Path
import sys

args = sys.argv[1:]
Path("argv.json").write_text(json.dumps(args))
dirs = []
while args[0] == "--read-only":
    dirs.append(args[1])
    del args[:2]
if dirs:
    assert args.pop(0) == "--"
elif args[0] == "--":
    args.pop(0)
assert args in (["-b", "seancer_run.cir"], ["-b", "-r", "raw/ngspice.raw", "seancer_run.cir"])
init = Path(".spiceinit").read_text()
assert "set num_threads=" + os.environ["OMP_NUM_THREADS"] in init
wrapper = Path(args[-1]).read_text()
assert wrapper.startswith("* Seancer ngspice wrapper\n")
netlist = Path(wrapper.splitlines()[-1].split('"')[1])
assert netlist.parts[0] == "_input"
src = netlist.read_text()
print("ngspice-47.1", flush=True)
print("WARNING: test", file=sys.stderr)
for value in [str(Path.cwd()), *dirs, __file__, "/srv/legacy/private/model"]:
    print("x" * 65530 + value[:5], end="", flush=True)
    print(value[5:], flush=True)
print("delay = 2.75e-09 at=0.0")
print("vmax = -1.25")
print("Stack = 0 bytes")
print("invalid = 1e1000")
if "-r" in args:
    raw = Path(args[2])
    if "LINK" in src:
        raw.symlink_to(netlist.resolve())
    else:
        raw.write_bytes(b"binary data")
elif ".meas" in src:
    print("peak = 9.75e-1 at=1e-6")
if "EXTRA" in src:
    Path("ngspice.raw").write_bytes(b"write output")
    Path("second.raw").write_bytes(b"extra")
    Path("empty.raw").touch()
if "MANY" in src:
    for i in range(210):
        print("m%d = 0.5" % i)
if "ROOTLINK" in src:
    Path("extra.raw").symlink_to(netlist.resolve())
for error in ("Fatal error", "run simulation(s) aborted", "tran simulation(s) aborted",
              "ac simulation aborted", "dc simulations aborted", "couldn't be loaded"):
    if error in src:
        print(error, file=sys.stderr)
if "BROKEN" in src:
    sys.exit(2)
