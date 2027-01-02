#!/usr/bin/env python3
"""Standalone mock for DRC launcher argv and tool output."""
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
assert argv[-1] == "seancer_drc.rule"
deck = Path(argv[-1]).read_bytes()
assert b'LAYOUT PRIMARY "' in deck
if b"// fixture" in deck:
    assert b"#DEFINE X\n" in deck
    assert b"LAYOUT CASE YES" in deck
assert Path(re.search(br'LAYOUT PATH "(\./_input/layout\.\w+)"', deck)[1].decode()).is_file()
print("Calibre v2025.2_1", flush=True)
case = os.environ.get("MOCK_CASE", "")
if b'LAYOUT PRIMARY "FAIL_CASE"' in deck:
    case = "violations"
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
assert argv[0] == "-drc"
assert b'DRC RESULTS DATABASE "drc.db" ASCII' in deck
assert b'DRC SUMMARY REPORT "drc.sum" REPLACE' in deck
Path("drc.db").write_bytes(b"results")
with open("drc.sum", "w") as f:
    print("TOTAL DRC RuleChecks Executed:", 0 if case == "zero" else 210, file=f)
    if case != "invalid":
        count = 0
        if case == "violations":
            for i in range(210):
                print("RULECHECK check@cell/{}$ ... TOTAL Result Count = {}".format(i, i), file=f)
                count += i
        print("TOTAL DRC Results Generated: {} (0)".format(count), file=f)
sys.exit(4 if case == "fatal" else 0)
