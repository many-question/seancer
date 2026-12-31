#!/usr/bin/env python3
"""Validate the request outside the vendor Python runtime."""
import json
import math
import os
from pathlib import Path
import subprocess
import sys

HERE = Path(__file__).resolve().parent


def require(ok, message):
    if not ok:
        raise ValueError(message)


def parameters():
    spec = json.loads(Path("args.json").read_text())
    props = json.loads((HERE / "manifest.json").read_text())["params"]["properties"]
    require(isinstance(spec, dict) and spec.keys() <= props.keys() and "op" in spec, "invalid parameters")
    for k, rule in props.items():
        if "default" in rule:
            spec.setdefault(k, rule["default"])
        if k not in spec:
            continue
        v = spec[k]
        if rule["type"] == "string":
            ok = isinstance(v, str) and v.strip() and ("enum" not in rule or v in rule["enum"])
        elif rule["type"] == "integer":
            ok = type(v) is int and v >= rule["minimum"] and v <= rule.get("maximum", v)
        elif rule["type"] == "array":
            ok = isinstance(v, list) and 1 <= len(v) <= 64 and all(isinstance(s, str) and s for s in v)
        else:
            ok = type(v) in (float, int) and math.isfinite(v)
        require(ok, "invalid " + k)
    require(spec["op"] == "list" or "analysis" in spec, "analysis required")
    require(spec["op"] != "slice" or "signals" in spec, "slice requires signals")
    require(spec.get("x_min", -math.inf) <= spec.get("x_max", math.inf), "invalid x range")
    limit = float(os.environ.get("WAVEFORM_MAX_OUTPUT_MB", "50"))
    size = spec.pop("max_output_mb", limit)
    require(math.isfinite(limit) and 0 < size <= limit, "invalid max_output_mb")
    spec["limit"] = int(size * 1024 * 1024)
    return spec


def main():
    spec = parameters()
    inputs = json.loads(os.environ.get("SEANCER_INPUTS", "{}"))
    live = spec["live"] = "live_task" in spec
    live_wait = spec["live_wait"] = live and os.environ.get("SEANCER_LIVE_TASK_RAW_STATE") != "succeeded"
    require(inputs.keys() <= {"raw"} and live != ("raw" in inputs), "supply exactly one of raw or live_task")
    source = os.environ.get("SEANCER_LIVE_TASK_RAW") if live else inputs["raw"]
    require(source, "missing waveform input")
    raw = Path(source)
    require(raw.is_absolute() and not raw.is_symlink(), "invalid waveform path")
    if live and not raw.exists():
        require(live_wait, "completed task has no raw directory, use raw_archive or run with raw_mode=dir")
        summary = {"live": True, "ready": False, "message": "Waiting for raw directory"}
        Path("result.json").write_text(json.dumps({"summary": summary, "verdict": "none",
                                                   "outputs": {"log": "post.waveform.log"}}))
        return
    require(raw.is_dir(), "raw must be a waveform directory or archive")
    if not live and (raw / "raw").is_dir():
        raw = raw / "raw"
        require(not raw.is_symlink(), "invalid nested raw directory")
    mode = os.environ.get("WAVEFORM_LAUNCHER_MODE", "sandbox")
    require(mode in ("sandbox", "direct"), "invalid launcher mode")
    cmd = [os.environ.get("WAVEFORM_BIN", "/usr/local/bin/spectre261-waveform-sandbox")]
    if mode == "sandbox":
        cmd.extend(["--read-only", str(raw), "--"])
    Path("extract.json").write_text(json.dumps(spec, allow_nan=False))
    cmd.extend([str(HERE / "extract.py"), "/raw" if mode == "sandbox" else str(raw), "extract.json"])
    if subprocess.call(cmd):
        sys.exit("waveform extraction failed")


if __name__ == "__main__":
    try:
        main()
    except (ValueError, OverflowError) as exc:
        sys.exit("post.waveform: {}".format(exc))
    except (OSError, KeyError):
        sys.exit("post.waveform: input or launcher unavailable")
