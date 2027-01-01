#!/usr/bin/env python3
"""Run pa-verify LVS in a private workspace."""
import json
import os
from pathlib import Path
import re
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time

MANIFEST = json.loads(Path(__file__).with_name("manifest.json").read_text(encoding="utf-8"))
ENV = {k: os.environ.get(k, v) for k, v in MANIFEST["env"].items()}
LOG = Path(MANIFEST["outputs"]["log"])
BIN = ENV["PA_VERIFY_BIN"]
PDKS = ENV["PA_VERIFY_PDKS_FILE"]
MODE = ENV["PA_VERIFY_LAUNCHER_MODE"]
IDENT = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")


class Invalid(ValueError):
    pass


def require(ok, message):
    if not ok:
        raise Invalid(message)


def logical(name):
    require(isinstance(name, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", name), "invalid catalog name")
    return name


def read_pdks():
    with open(PDKS, encoding="utf-8") as f:
        return json.load(f)


def parameters():
    args = json.loads(Path("args.json").read_text(encoding="utf-8"))
    schema = MANIFEST["params"]
    props = schema["properties"]
    require(isinstance(args, dict) and args.keys() <= props.keys(), "unknown parameter")
    for key in schema.get("required", []):
        require(key in args, "missing " + key)
    for key, value in args.items():
        spec = props[key]
        if spec["type"] == "string":
            valid = isinstance(value, str) and value.strip() and ("enum" not in spec or value in spec["enum"])
            if valid and "pattern" in spec:
                valid = re.fullmatch(spec["pattern"], value)
        elif spec["type"] == "integer":
            valid = type(value) is int and spec["minimum"] <= value <= spec["maximum"]
        elif spec["type"] == "boolean":
            valid = type(value) is bool
        require(valid, "invalid " + key)
    for key, spec in props.items():
        if "default" in spec:
            args.setdefault(key, spec["default"])
    return args


def directory(value):
    path = Path(value)
    require(path.is_absolute() and path.is_dir() and path.resolve() != Path("/"), "invalid PDK directory")
    return path.resolve()


def mounts(site):
    extra = site.get("extra_readonly_dirs", [])
    require(isinstance(extra, list), "invalid extra_readonly_dirs")
    return [directory(site["root"])] + [directory(path) for path in extra]


def redactor(site, paths):
    prefixes = site.get("redact_prefixes", [])
    if "redact_prefixes" in site:
        require(isinstance(prefixes, list) and prefixes and
                all(isinstance(p, str) and p.startswith("/") and not re.search(r"[\x00-\x1f\x7f-\x9f]", p)
                    for p in prefixes), "invalid redact_prefixes")
    paths = [*paths, BIN, PDKS, Path.cwd(), Path.cwd().resolve(), site.get("root"),
             *site.get("extra_readonly_dirs", [])]
    exact = {str(p) for p in paths if p and Path(p).is_absolute()}
    patterns = [re.escape(p) + r'[^\s"\'<>|;,)]*' for p in sorted(prefixes, key=len, reverse=True)]
    patterns.extend(re.escape(p) for p in sorted(exact, key=len, reverse=True))
    pattern = re.compile("|".join(patterns))
    return lambda text: pattern.sub("[site]", text)


def command(dirs):
    require(MODE in ("direct", "sandbox"), "invalid launcher mode")
    cmd = [BIN]
    if MODE == "sandbox":
        for path in dirs:
            cmd.extend(["--read-only", str(path)])
        cmd.append("--")
    return cmd


def emit(log, line):
    # LocalBackend redirects stdout to the log already.
    sys.stdout.buffer.write(line)
    sys.stdout.buffer.flush()
    if not os.path.samestat(os.fstat(sys.stdout.fileno()), os.fstat(log.fileno())):
        log.write(line)
        log.flush()


def write_result(summary, verdict, outputs):
    result = dict(summary=summary, verdict=verdict, outputs=outputs)
    with tempfile.NamedTemporaryFile("w", dir=".", delete=False) as f:
        try:
            json.dump(result, f, allow_nan=False)
            f.flush()
            os.replace(f.name, "result.json")
        finally:
            Path(f.name).unlink(missing_ok=True)


def terminate(signum, frame):
    signal.signal(signum, signal.SIG_IGN)
    raise SystemExit(128 + signum)


OP = "lvs"


RESERVED = {"input", "gds", "report", "schematic", "target_netlist", "extracted", "pdk_dir", "deck_dir"}


def options(section):
    default = section.get("default_threads", 1)
    maximum = section.get("max_threads", 1)
    require(type(default) is int and type(maximum) is int and 1 <= default <= maximum <= 16,
            "invalid thread limits")
    return dict(default_threads=default, max_threads=maximum)


def variables(cmd, section, args):
    limits = options(section)
    count = args.setdefault("threads", limits["default_threads"])
    require(count <= limits["max_threads"], "threads exceed site limit")
    fixed = section.get("fixed_vars", {})
    require(isinstance(fixed, dict), "invalid fixed_vars")
    pairs = []
    if "threads_var" in section:
        key = section["threads_var"]
        require(isinstance(key, str) and key not in fixed, "invalid threads_var")
        pairs.append((key, str(count)))
    for key, value in pairs + sorted(fixed.items()):
        require(IDENT.fullmatch(key) and key.lower() not in RESERVED, "invalid or reserved variable")
        require(isinstance(value, str) and not re.search(r"[\x00\r\n]", value), "invalid variable value")
        cmd.extend(["--var", key + "=" + value])


def check_engine(payload, summary, report):
    engine = payload.get("engine", "")
    require(summary["exit_code"] in (0, 1), "verification tool failed")
    if "strmrun" in engine or "strmrun_returncode" in payload:
        code = payload.get("strmrun_returncode")
        require(type(code) is int and code == 0, "strmrun failed")
        require(nonempty(report), "missing or empty strmrun report")
    summary["engine"] = engine


def catalog():
    pdks = {}
    for name, site in read_pdks().items():
        section = site.get(OP)
        if section is not None and enabled(section):
            pdks[logical(name)] = options(section)
    print(json.dumps({"pdks": pdks}, sort_keys=True))


def enabled(section):
    require(isinstance(section, dict) and type(section.get("enabled", True)) is bool, "invalid operation")
    return section.get("enabled", True)


def stage(inputs, scratch):
    require(isinstance(inputs, dict) and inputs.keys() <= MANIFEST["inputs"].keys(), "unknown input")
    for key in MANIFEST["required_inputs"]:
        require(key in inputs, "missing input: " + key)
    ref = json.loads(os.environ.get("SEANCER_INPUT_REFS", "{}")).get("layout")
    if isinstance(ref, dict):
        ref = ref.get("entry") or ref.get("file")
    suffix = Path(ref or inputs["layout"]).suffix.lower()
    layout = "./_input/layout.oas" if suffix in (".oas", ".oasis") else "./_input/layout.gds"
    (scratch / "_input").mkdir()
    for key, name in inputs.items():
        src = Path(name)
        require(not src.is_symlink() and src.is_file(), "invalid input: " + key)
        shutil.copyfile(src, scratch / (layout if key == "layout" else "_input/schematic.sp"))
    return layout


def sanitize(value, redact):
    if isinstance(value, dict):
        return {redact(k): sanitize(v, redact) for k, v in value.items()}
    if isinstance(value, list):
        return [sanitize(v, redact) for v in value]
    return redact(value) if isinstance(value, str) else value


def launch(cmd, scratch, redact):
    with subprocess.Popen(cmd, cwd=scratch, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as proc:
        try:
            stdout, stderr = proc.communicate()
        finally:
            if proc.poll() is None:
                proc.terminate()
    with LOG.open("ab") as log:
        if stderr:
            emit(log, (redact(stderr.decode("utf-8", "replace")) + "\n").encode())
        try:
            payload = json.loads(stdout)
        except ValueError:
            raise Invalid("invalid pa-verify JSON")
        require(isinstance(payload, dict), "invalid pa-verify response")
        payload = sanitize(payload, redact)
        data = (json.dumps(payload, allow_nan=False, sort_keys=True) + "\n").encode()
        emit(log, data)
    require("error" not in payload, "pa-verify reported an error")
    with (scratch / (OP + ".json")).open("xb") as f:
        f.write(data)
    return proc.returncode, payload


def nonempty(path):
    try:
        info = path.lstat()
    except FileNotFoundError:
        return False
    require(stat.S_ISREG(info.st_mode), "invalid output: " + path.name)
    return info.st_size > 0


def clean_report(path, redact):
    # Keep arbitrary non-UTF-8 bytes intact when masking embedded site paths.
    dst = tempfile.NamedTemporaryFile(dir=path.parent, delete=False)
    try:
        with dst, path.open("rb") as src:
            for line in src:
                dst.write(redact(line.decode("utf-8", "surrogateescape")).encode("utf-8", "surrogateescape"))
        os.replace(dst.name, path)
    finally:
        Path(dst.name).unlink(missing_ok=True)


def configure(cmd, args, section, inputs):
    cmd.extend(["--schematic", "./_input/schematic.sp", "--top", args["top"]])
    if "schematic_top" in args:
        cmd.extend(["--subckt", args["schematic_top"]])
    cmd.extend(["--report", "./lvs.lvsdb", "--extracted", "./extracted.cir"])
    variables(cmd, section, args)


def finish(args, payload, scratch, outputs, summary, redact):
    check_engine(payload, summary, scratch / "lvs.lvsdb")
    matched = payload.get("matched")
    count = payload.get("mismatches", 0 if matched else 1)
    require(type(matched) is bool and type(count) is int and count >= 0, "invalid LVS comparison")
    correct = matched and count == 0
    require((summary["exit_code"] == 0 and payload.get("ok") is True and correct) or
            (payload.get("ok") is False and not correct), "inconsistent LVS result")
    summary.update(threads=args["threads"], schematic_top=args.get("schematic_top", args["top"]),
                   status="correct" if correct else "incorrect", matched=matched, mismatches=count,
                   schematic_devices=payload.get("schematic_devices"),
                   extracted_devices=payload.get("extracted_devices"))
    for key in ("report", "extracted"):
        path = scratch / MANIFEST["outputs"][key]
        if args["save_" + key] and nonempty(path):
            clean_report(path, redact)
            outputs[key] = path.name
    return "pass" if correct else "fail"


def publish(scratch, outputs):
    # Only finish() selects filenames. Copy across filesystems, then rename
    # within the task directory so readers never see a partial final file.
    for key, name in outputs.items():
        if key == "log":
            continue
        with (scratch / name).open("rb") as src:
            tmp = tempfile.NamedTemporaryFile(dir=".", delete=False)
            try:
                with tmp:
                    shutil.copyfileobj(src, tmp)
                os.replace(tmp.name, name)
            finally:
                if os.path.exists(tmp.name):
                    os.unlink(tmp.name)


def main():
    start = time.monotonic()
    args = parameters()
    inputs = json.loads(os.environ["SEANCER_INPUTS"])
    site = read_pdks().get(args["pdk"])
    require(isinstance(site, dict), "unknown PDK")
    section = site.get(OP)
    require(section is not None and enabled(section), OP + " disabled or unavailable")
    dirs = mounts(site)
    outputs = {"log": str(LOG), "summary": OP + ".json"}
    parent = Path(ENV["PA_VERIFY_WORK_ROOT"] or tempfile.gettempdir())
    require(parent.is_absolute() and parent.is_dir(), "invalid PA_VERIFY_WORK_ROOT")
    parent = parent.resolve()
    for directory in [Path.cwd(), *dirs]:
        require(not parent.is_relative_to(directory), "scratch root overlaps task or PDK")
    with tempfile.TemporaryDirectory(dir=parent, prefix="seancer-pa-") as tmp:
        scratch = Path(tmp)
        redact = redactor(site, [scratch, *dirs])
        layout = stage(inputs, scratch)
        cmd = command(dirs) + [OP, "--pdk", str(dirs[0]), "--gds", layout]
        configure(cmd, args, section, inputs)
        code, payload = launch(cmd + ["--json"], scratch, redact)
        summary = dict(pdk=args["pdk"], top=args["top"], exit_code=code)
        verdict = finish(args, payload, scratch, outputs, summary, redact)
        summary["duration_s"] = round(time.monotonic() - start, 3)
        require(len(json.dumps(summary)) <= 65536, "verification summary too large")
        publish(scratch, outputs)
    write_result(summary, verdict, outputs)

if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["--catalog"]:
            catalog()
        else:
            signal.signal(signal.SIGTERM, terminate)
            main()
    except Invalid as exc:
        sys.exit(MANIFEST["kind"] + ": " + str(exc))
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError, RuntimeError):
        sys.exit(MANIFEST["kind"] + ": invalid configuration, input or tool output")
