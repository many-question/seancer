#!/usr/bin/env python3
"""Standalone mock for LVS launcher argv and tool output."""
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
assert argv[-1] == "seancer_lvs.rule"
deck = Path(argv[-1]).read_bytes()
assert b'LAYOUT PRIMARY "' in deck
if b"// fixture" in deck:
    assert b"#DEFINE X\n" in deck
    assert b"LAYOUT CASE YES" in deck
assert Path(re.search(br'LAYOUT PATH "(\./_input/layout\.\w+)"', deck)[1].decode()).is_file()
print("Calibre v2025.2_1", flush=True)
case = os.environ.get("MOCK_CASE", "")
if b'LAYOUT PRIMARY "FAIL_CASE"' in deck:
    case = "not4"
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
assert argv[0] == "-lvs"
assert b'ERC RESULTS DATABASE "erc.db" ASCII' in deck
assert b'ERC SUMMARY REPORT "erc.sum" REPLACE' in deck
status = {"mismatch": "INCORRECT", "not": "NOT COMPARED", "not4": "NOT COMPARED",
          "invalid": "NO RESULT"}.get(case, "CORRECT")
banner = os.environ.get("MOCK_BANNER", "# {} #".format(status))
Path("lvs.rep").write_text("OVERALL COMPARISON RESULTS\n########\n{}\n".format(banner))
Path("erc.db").write_bytes(b"results")
Path("erc.sum").write_bytes(b"summary")
sys.exit(4 if case in ("fatal", "not4") else 0)
