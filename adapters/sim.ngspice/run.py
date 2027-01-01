#!/usr/bin/env python3
"""Run ngspice with site-provided models and retain selected waveform outputs."""
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import stat
import subprocess
import sys
import tarfile
import tempfile
import time

MANIFEST = json.loads(Path(__file__).with_name("manifest.json").read_text(encoding="utf-8"))
ENV = {k: os.environ.get(k, v) for k, v in MANIFEST["env"].items()}
LOG = Path(MANIFEST["outputs"]["log"])
BIN = ENV["NGSPICE_BIN"]
PDKS = ENV["NGSPICE_PDKS_FILE"]
MODE = ENV["NGSPICE_LAUNCHER_MODE"]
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
        elif spec["type"] == "number":
            valid = type(value) in (int, float) and math.isfinite(value)
        else:
            valid = isinstance(value, dict)
        require(valid, "invalid " + key)
    if "save_raw" in args:
        mode = args.setdefault("raw_mode", "archive" if args["save_raw"] else "none")
        require(args["save_raw"] == (mode != "none"), "conflicting save_raw and raw_mode")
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


STAGE = Path("_input")
RAW = Path("raw")
SPICE = {".cir", ".sp", ".spi", ".spice", ".net"}
SCALAR = re.compile(r"[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:[eE][+-]?\d+)?[A-Za-z]*", re.ASCII)


def relative(name):
    require(isinstance(name, str) and name and not Path(name).is_absolute()
            and ".." not in Path(name).parts and "\\" not in name, "invalid relative path")
    return Path(name)


def copy_input(src, dst):
    # Pinned snapshots are immutable. Never hard-link writable simulation files to them.
    require(not src.is_symlink(), "symlink in netlist input")
    if src.is_dir():
        dst.mkdir()
        for child in src.iterdir():
            copy_input(child, dst / child.name)
    else:
        require(src.is_file(), "expected a regular netlist input")
        shutil.copyfile(src, dst)


def stage(source, entry):
    source = Path(source)
    ref = json.loads(os.environ.get("SEANCER_INPUT_REFS", "{}")).get("netlist", {})
    if isinstance(ref, str):
        ref = {"file": ref}
    selected = None
    # SEANCER_INPUTS already includes the archive entry. Recover the exact bundle
    # root using the server's entry, never by walking up from a user parameter.
    if ref.get("entry"):
        selected = relative(ref["entry"])
        require(selected.parts and source.parts[-len(selected.parts):] == selected.parts,
                "inconsistent archive entry")
        source = source.parents[len(selected.parts) - 1]
    require(not source.is_symlink(), "symlink in netlist input")
    if source.is_dir():
        copy_input(source, STAGE)
        if not entry and selected and (STAGE / selected).is_file():
            entry = str(selected)
        if not entry:
            candidates = [p for p in STAGE.iterdir() if p.is_file()
                          and p.suffix.lower() in SPICE]
            priority = ("top.cir", "tb.cir", "top.sp", "tb.sp")
            for name in priority:
                choices = [p for p in candidates if p.name.lower() == name]
                if choices:
                    break
            else:
                choices = candidates
            require(len(choices) == 1, "set entry to select one netlist in the bundle")
            entry = choices[0].name
        target = STAGE / relative(entry)
        require(target.is_file(), "entry is not a netlist file")
    else:
        require(not entry, "entry requires a directory or archive")
        suffix = Path(ref.get("file", source.name)).suffix.lower()
        target = STAGE / ("netlist" + (suffix if suffix in SPICE else ".cir"))
        STAGE.mkdir()
        copy_input(source, target)
    # An included netlist loses SPICE's implicit first-line title treatment.
    with target.open("rb") as src:
        first = src.readline()
        title = first.strip()
        if title and not title.startswith((b"*", b".")):
            with tempfile.NamedTemporaryFile(dir=target.parent, delete=False) as dst:
                try:
                    dst.write(b"* " + first)
                    shutil.copyfileobj(src, dst)
                    dst.flush()
                    os.replace(dst.name, target)
                finally:
                    Path(dst.name).unlink(missing_ok=True)
    return target


def model_path(root, name, folder=False):
    path = (root / relative(name)).resolve()
    require(path.is_relative_to(root), "model path escapes root")
    require(path.is_dir() if folder else path.is_file(), "missing model path")
    return path


def safe_path(path):
    value = str(path)
    require(re.fullmatch(r"[A-Za-z0-9_./+-]+", value), "unsafe SPICE path")
    return value


def catalog():
    def corners(group, fallback=None):
        values = group["corners"]
        require(isinstance(values, dict) and values, "invalid corners")
        result = {"corners": sorted(logical(k) for k in values)}
        default = group.get("default_corner", fallback)
        if "default_corner" in group or fallback is not None:
            require(default in values, "invalid default_corner")
            result["default_corner"] = default
        return result

    pdks = {}
    for key, site in read_pdks().items():
        logical(key)
        if "variants" not in site:
            pdks[key] = corners(site)
            continue
        variants = site["variants"]
        require(isinstance(variants, dict) and variants, "invalid variants")
        pdks[key] = {"variants": {logical(k): corners(v, site.get("default_corner"))
                                   for k, v in variants.items()}}
        if "default_variant" in site:
            require(site["default_variant"] in variants, "invalid default_variant")
            pdks[key]["default_variant"] = site["default_variant"]
    print(json.dumps({"pdks": pdks}, sort_keys=True))


def lines(group, key):
    values = group.get(key, [])
    require(isinstance(values, list) and all(isinstance(v, str) and v.strip() and
            not re.search(r"[\x00\r\n]", v) for v in values), "invalid " + key)
    return values


def prepare(args, target):
    site, dirs = {}, []
    models = ["* Seancer ngspice wrapper"]
    search = [".", "./_input"]
    if "pdk" in args:
        site = read_pdks().get(logical(args["pdk"]))
        require(isinstance(site, dict), "unknown PDK")
        dirs = mounts(site)
        root = dirs[0]
        for name in lines(site, "include_dirs"):
            search.append('"' + safe_path(model_path(root, name, True)) + '"')
        group = site
        if "variants" in site or "variant" in args:
            variant = args.setdefault("variant", site.get("default_variant"))
            group = site.get("variants", {}).get(variant)
            require(isinstance(group, dict), "unknown or missing variant")
        name = args.get("corner", group.get("default_corner", site.get("default_corner")))
        if name is not None:
            corner = group["corners"].get(name)
            require(isinstance(corner, dict), "unknown corner")
            args["corner"] = logical(name)
            require(isinstance(corner["includes"], list), "invalid includes")
            for inc in corner["includes"]:
                path = safe_path(model_path(root, inc["file"]))
                if "section" in inc:
                    models.append('.lib "{}" {}'.format(path, logical(inc["section"])))
                else:
                    models.append('.include "{}"'.format(path))
            models.extend(lines(corner, "extra_lines"))
    else:
        require(not ({"variant", "corner"} & args.keys()), "variant and corner require pdk")

    init = ["set sourcepath = ( " + " ".join(search) + " )",
            "set num_threads=" + str(args["threads"]), "set filetype=" + args["filetype"]]
    init.extend(lines(site, "spinit_lines"))
    osdi = ENV["NGSPICE_OSDI_DIR"]
    if osdi:
        require(Path(osdi).is_absolute() and ".." not in Path(osdi).parts, "invalid OSDI directory")
    for name in lines(site, "osdi"):
        require(re.fullmatch(r"[A-Za-z0-9_.-]+\.osdi", name), "invalid OSDI filename")
        init.append("osdi " + safe_path(Path(osdi) / name))
    for key, value in sorted(args.get("vars", {}).items()):
        require(IDENT.fullmatch(key), "invalid parameter name")
        require((type(value) in (int, float) and math.isfinite(value)) or
                isinstance(value, str) and (SCALAR.fullmatch(value) or IDENT.fullmatch(value)),
                "invalid parameter value")
        models.append(".param {}={}".format(key, value))
    if "temp" in args:
        models.append(".option temp={}".format(args["temp"]))
    models.append('.include "./{}"'.format(safe_path(target)))
    Path(".spiceinit").write_text("\n".join(init) + "\n", encoding="utf-8")
    Path("seancer_run.cir").write_text("\n".join(models) + "\n", encoding="utf-8")
    return dirs, redactor(site, [*dirs, osdi])


def collect(mode, outputs):
    require(not RAW.is_symlink() and RAW.is_dir(), "invalid raw directory")
    for src in Path(".").glob("*.raw"):
        info = src.lstat()
        require(stat.S_ISREG(info.st_mode), "invalid raw output")
        if not info.st_size:
            src.unlink()
            continue
        dst = RAW / src.name
        i = 0
        while dst.exists() or dst.is_symlink():
            i += 1
            dst = RAW / "{}-{}.raw".format(src.stem, i)
        src.rename(dst)

    files = []
    for path in RAW.rglob("*"):
        info = path.lstat()
        if stat.S_ISDIR(info.st_mode):
            continue
        require(stat.S_ISREG(info.st_mode), "invalid waveform file")
        if info.st_size:
            files.append(path)
    if mode == "dir" and files:
        outputs["raw_dir"] = "raw"
    else:
        if mode == "archive" and files:
            with tempfile.NamedTemporaryFile(dir=".", delete=False) as tmp:
                try:
                    with tarfile.open(fileobj=tmp, mode="w:gz", compresslevel=1) as archive:
                        for path in sorted(files):
                            archive.add(path, recursive=False)
                    tmp.flush()
                    os.replace(tmp.name, "raw.tar.gz")
                finally:
                    Path(tmp.name).unlink(missing_ok=True)
            outputs["raw_archive"] = "raw.tar.gz"
        shutil.rmtree(RAW)
    return len(files)


MEASURE = re.compile(r"^\s*([A-Za-z_][\w.]{0,127})\s*=\s*([+-]?(?:\d+\.?\d*|\.\d+)(?:[eE][+-]?\d+)?)(?:\s+(?:at|from|to|trig|targ|when)\s*=.*)?\s*$", re.ASCII | re.I)
FATAL = re.compile(r"fatal error|\bsimulation(?:\(s\)|s)?\s+aborted\b|couldn't be loaded", re.I)


def diagnostics(line, summary):
    if not summary["ngspice_version"]:
        version = re.search(r"\bngspice[- ]+(\d+(?:\.\d+)*)", line, re.I)
        if version:
            summary["ngspice_version"] = version[1]
    fatal = FATAL.search(line)
    if fatal or re.match(r"\s*error\b", line, re.I):
        summary["errors"] += 1
    if re.match(r"\s*warning\b", line, re.I):
        summary["warnings"] += 1
    match = MEASURE.match(line)
    values = summary["measurements"]
    if match and len(values) < 200 and math.isfinite(float(match[2])):
        values[match[1]] = float(match[2])
    return bool(fatal)


def main():
    args = parameters()
    inputs = json.loads(os.environ["SEANCER_INPUTS"])
    require(set(inputs) == {"netlist"}, "expected netlist input")
    dirs, redact = prepare(args, stage(inputs["netlist"], args.get("entry")))
    RAW.mkdir()
    cmd = command(dirs) + ["-b"]
    # Batch raw output suppresses top-level .measure evaluation.
    if args["raw_mode"] != "none":
        cmd.extend(["-r", "raw/ngspice.raw"])
    cmd.append("seancer_run.cir")
    summary = {k: args.get(k) for k in ("pdk", "variant", "corner", "temp", "threads", "filetype", "raw_mode")}
    summary.update(ngspice_version=None, errors=0, warnings=0, measurements={})
    outputs = {"log": str(LOG)}
    start = time.monotonic()
    fatal = False
    env = dict(os.environ, OMP_NUM_THREADS=str(args["threads"]))
    with LOG.open("ab") as log, subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                                                 env=env) as proc:
        try:
            for raw in proc.stdout:
                line = redact(raw.decode("utf-8", "replace"))
                emit(log, line.encode())
                fatal |= diagnostics(line, summary)
            code = proc.wait()
        finally:
            if proc.poll() is None:
                proc.terminate()
    summary.update(exit_code=code, wall_time_s=round(time.monotonic() - start, 3))
    summary["raw_files"] = collect(args["raw_mode"], outputs)
    write_result(summary, "none", outputs)
    require(code == 0 and not fatal, "ngspice simulation failed")


if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["--catalog"]:
            catalog()
        else:
            signal.signal(signal.SIGTERM, terminate)
            main()
    except Invalid as exc:
        sys.exit(MANIFEST["kind"] + ": " + str(exc))
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError, RuntimeError, tarfile.TarError):
        sys.exit(MANIFEST["kind"] + ": invalid configuration, input or tool output")
