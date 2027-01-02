#!/usr/bin/env python3
"""Standalone mock for PEX launcher argv and tool output."""
import json
import os
from pathlib import Path
import re
import signal
import sys
import time


argv = sys.argv[1:]
if "MOCK_TRACE" in os.environ:
    with open(os.environ["MOCK_TRACE"], "a") as f:
        print(json.dumps(argv), file=f)
assert Path.cwd().name.startswith("seancer-calibre-")
assert Path.cwd().stat().st_mode & 0o777 == 0o700
print("Scratch", Path.cwd())
if "MOCK_LOG" in os.environ:
    print(os.environ["MOCK_LOG"])
Path("unpublished.tmp").write_bytes(b"private intermediate")
while argv[0] == "--read-only":
    assert Path(argv[1]).is_dir()
    print("Site directory", argv[1])
    argv = argv[2:]
if argv[0] == "--loopback-netns":
    argv = argv[1:]
if argv[0] == "--":
    argv = argv[1:]
assert argv[-1] == "seancer_pex.rule"
deck = Path(argv[-1]).read_bytes()
assert b'LAYOUT PRIMARY "' in deck
if b"// fixture" in deck:
    assert b"#DEFINE X\n" in deck
    assert b"LAYOUT CASE YES" in deck
assert Path(re.search(br'LAYOUT PATH "(\./_input/layout\.\w+)"', deck)[1].decode()).is_file()
print("Calibre v2025.2_1", flush=True)
case = os.environ.get("MOCK_CASE", "")
if b'LAYOUT PRIMARY "FAIL_CASE"' in deck:
    case = "-pdb"
if case == "hold":
    marker = Path(os.environ["MOCK_TRACE"])
    def stop(signum, frame):
        time.sleep(0.05)
        marker.with_suffix(".stopped").write_text("terminated")
        sys.exit(143)
    signal.signal(signal.SIGTERM, stop)
    marker.with_suffix(".ready").write_text(str(Path.cwd()))
    time.sleep(5)
    sys.exit(1)
if case == "missing":
    sys.exit(0)
assert b'SOURCE PATH "./_input/schematic.cdl"' in deck
assert b'MASK SVDB DIRECTORY "svdb"' in deck
assert b'LVS REPORT "lvs.rep"' in deck
if "-hcell" in argv:
    assert Path(argv[argv.index("-hcell") + 1]).is_file()
if os.environ.get("CHECK_MERGE"):
    source = Path("_input/schematic.cdl").read_bytes().lower()
    assert source.count(b".subckt cell ") == source.count(b".subckt extra ") == 1
    assert source.index(b".subckt extra ") < source.index(b"\n.end\n")
Path("svdb").mkdir(exist_ok=True)
Path("svdb/cache").write_bytes(b"cache")
assert argv[0] == "-xrc"
if case == argv[1]:
    sys.exit(4)
if argv[1] == "-phdb":
    Path("lvs.rep").write_text("report")
elif argv[1] == "-pdb":
    assert argv[2] in ("-c", "-rc", "-rcc")
    Path(".mock-extract").write_text(argv[2])
elif argv[1] == "-fmt":
    flag = "-c" if Path(".mock-extract").read_text() == "-c" else "-all"
    assert argv == ["-xrc", "-fmt", flag, "seancer_pex.rule"]
    mode = b"LUMPED" if argv[2] == "-c" else b"DISTRIBUTED"
    match = re.search(br'PEX NETLIST (?:' + mode + br' )?"(pex\.\w+)" (?:HSPICE|DSPF|SPEF)\b', deck)
    name = match[1].decode()
    Path(name).write_bytes(b"" if case == "empty" else mode)
    for ext in (".pex", ".pxi", ".lvs.ext", ".pex.report1", ".tmp", ".pex.report.tmp",
                ".INV_T180.pxi", ".inv_t28.pxi", ".cell$1.pxi"):
        Path(name + ext).write_bytes(b"sidecar")
    Path("other.pex").write_bytes(b"other")
    if case == "reference" or b'GROUND "0"' in deck:
        main = Path(name)
        net = "0" if b'GROUND "0"' in deck else "VSUB_CHIP" if b"GROUND VSUB_CHIP" in deck else "VSS"
        top = re.search(br'SOURCE PRIMARY "([^"]+)"', deck)[1].decode()
        if name.endswith("spef"):
            main.write_text("*SPEF demo\n*NAME_MAP\n*1 VSUB_CHIP\n*2 out\n*3 VSS\n"
                            "*GROUND_NETS\n*3\n*PORTS\n*2 O\n*D_NET *2 1\n*CONN\n*P *1 I\n*CAP\n" +
                            {"0": "1 *2 1\n", "VSUB_CHIP": "1 *2 *1 1\n2 *1 *1 2\n",
                             "VSS": "1 *2 *3 1\n"}[net] + "*END\n")
        else:
            header = "*|GROUND_NET " + net + "\n" if name.endswith("dspf") else ""
            if b"PEX NETLIST GLOBAL NETS" in deck:
                header += ".GLOBAL Vss\n"
            main.write_text(header + '.include "' + str(main.absolute()) + '.pex"\n.SUBCKT ' + top +
                            ' out\n+ vsub_chip / param=1\n.inc "' + name + '.pxi"\n.ENDS\n.END\n')
            Path(name + ".pex").write_text(
                ".SUBCKT leaf P N\nC1 P N 1f\nC2 N N 2f\n.ends\n"
                ".subckt cell A B\nX1 A B leaf\n.ends\n"
                ".subckt unused A\nC0 A A 3f\n.ends\n")
            Path(name + ".pxi").write_text("Xload out\n* skip\n+ " + net + " / cell $ comment\n")
            print("Net name conflict: private detail")
else:
    raise AssertionError(argv)
