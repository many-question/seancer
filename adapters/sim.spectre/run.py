"""Seancer Spectre 26.1 adapter. All paths below are relative to the task cwd."""
from contextlib import ExitStack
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
import time


STAGE = Path("_input")
LOG = Path("sim.spectre.log")
RAW = Path("raw")
WRAPPER = Path("seancer_run.scs")
SPICE = {".sp", ".cir", ".spi"}
IDENT = re.compile(r"[A-Za-z_][A-Za-z0-9_]*")
SCALAR = re.compile(r"[+-]?(?:[0-9]+(?:\.[0-9]*)?|\.[0-9]+)(?:[eE][+-]?[0-9]+)?[A-Za-z]*")


def require(condition, message):
    if not condition:
        raise ValueError(message)


def number(value):
    return type(value) in (float, int) and math.isfinite(value)


def logical_name(value, field):
    require(isinstance(value, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", value),
            "invalid or missing " + field)
    return value


def parameters():
    args = json.loads(Path("args.json").read_text(encoding="utf-8"))
    schema = Path(__file__).with_name("manifest.json")
    props = json.loads(schema.read_text(encoding="utf-8"))["params"]["properties"]
    require(isinstance(args, dict) and args.keys() <= props.keys(), "unknown parameter")
    for name, value in args.items():
        spec = props[name]
        if spec["type"] == "string":
            require(isinstance(value, str) and value.strip(), "invalid " + name)
            if "enum" in spec:
                require(value in spec["enum"], "invalid " + name)
    if "pdk" not in args:
        require(not ({"variant", "corner"} & args.keys()), "variant and corner require pdk")
    engine = args.setdefault("engine", "classic")
    args.setdefault("format", "psfxl")
    require(type(args.setdefault("save_raw", True)) is bool, "invalid save_raw")
    if engine == "spectrex":
        args.setdefault("preset", "cx")
        require("errpreset" not in args, "Spectre X uses preset instead of errpreset")
    else:
        require("preset" not in args, "preset requires spectrex")
    if "threads" in args:
        n = args["threads"]
        require(type(n) is int and 1 <= n <= 64, "threads must be an integer in 1..64")
        require(engine != "classic" or n == 1, "classic only supports threads=1")
    if "temp" in args:
        require(number(args["temp"]), "invalid temp")
    require(isinstance(args.get("vars", {}), dict), "vars must be an object")
    for key, value in args.get("vars", {}).items():
        require(IDENT.fullmatch(key), "invalid variable name")
        require(number(value) or isinstance(value, str) and
                (SCALAR.fullmatch(value) or IDENT.fullmatch(value)), "invalid variable value")
    return args


def relative(name):
    require(isinstance(name, str) and name and not Path(name).is_absolute()
            and ".." not in Path(name).parts and "\\" not in name, "invalid relative path")
    return Path(name)


def quoted(path):
    require(not re.search(r'["\\$\x00-\x1f]', str(path)), "unsafe include path")
    return '"{}"'.format(path)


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


def stage(entry):
    source = Path(json.loads(os.environ["SEANCER_INPUTS"])["netlist"])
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
                          and p.suffix.lower() in SPICE | {".scs"}]
            preferred = [p for p in candidates if p.name.lower() in ("top.scs", "tb.scs")]
            choices = preferred or candidates
            require(len(choices) == 1, "set entry to select one netlist in the bundle")
            entry = choices[0].name
        target = STAGE / relative(entry)
        require(target.is_file(), "entry is not a netlist file")
    else:
        require(not entry, "entry requires a directory or archive")
        suffix = Path(ref.get("file", source.name)).suffix.lower()
        target = STAGE / ("netlist" + (suffix if suffix in SPICE else ".scs"))
        STAGE.mkdir()
        copy_input(source, target)
    return target


def directory(value):
    p = Path(value)
    require(p.is_absolute() and p.is_dir(), "PDK root must be an existing absolute directory")
    return p.resolve()


def model_path(root, name, is_dir=False):
    path = root / relative(name)
    resolved = path.resolve()
    require(root in resolved.parents or resolved == root, "model path escapes root")
    require(path.is_dir() if is_dir else path.is_file(), "missing model path")
    return path


def models(args, lines, search):
    if "pdk" not in args:
        return
    config = os.environ.get("SPECTRE_PDKS_FILE", "/etc/seancer/spectre-pdks.json")
    with open(config, encoding="utf-8") as f:
        catalog = json.load(f)
    pdk = catalog.get(logical_name(args["pdk"], "pdk"))
    require(pdk, "unknown PDK: " + args["pdk"])
    if "variants" in pdk:
        variant = args.setdefault("variant", pdk.get("default_variant"))
        group = pdk["variants"].get(logical_name(variant, "variant"))
        require(group, "unknown or missing variant")
    else:
        require("variant" not in args, "PDK has no variants")
        group = pdk
    name = args.setdefault("corner", group.get("default_corner", pdk.get("default_corner")))
    corner = group["corners"].get(logical_name(name, "corner"))
    require(corner, "unknown or missing corner")
    root = directory(pdk["root"])
    search.extend(model_path(root, d, True) for d in pdk.get("include_dirs", []))
    for item in corner["includes"]:
        line = "include " + quoted(model_path(root, item["file"]))
        if "section" in item:
            require(re.fullmatch(r"[A-Za-z0-9_.-]+", item["section"]), "invalid model section")
            line += " section=" + item["section"]
        lines.append(line)
    for line in corner.get("extra_lines", []):
        require(isinstance(line, str) and len(line.splitlines()) == 1, "invalid extra_lines")
        lines.append(line)


def command(args, target):
    lines = ["// Seancer Spectre wrapper", "simulator lang=spectre"]
    search = [STAGE]
    models(args, lines, search)
    for key, value in sorted(args.get("vars", {}).items()):
        lines.append("parameters {}={}".format(key, value))
    if "temp" in args:
        lines.append("seancer_temp options temp={}".format(args["temp"]))
    if target.suffix.lower() in SPICE:
        lines.append("simulator lang=spice")
        lines.append(".include " + quoted("./" + str(target)))
    else:
        lines.append("include " + quoted("./" + str(target)))
    WRAPPER.write_text("\n".join(lines) + "\n", encoding="utf-8")

    cmd = [os.environ.get("SPECTRE_BIN", "spectre"),
           str(WRAPPER), "-log", "-format", args["format"], "-raw", str(RAW)]
    for path in search:
        cmd.append("-I" + str(path))
    if args["engine"] == "aps":
        cmd.append("+aps=" + args["errpreset"] if "errpreset" in args else "+aps")
    elif args["engine"] == "spectrex":
        cmd.append("+preset=" + args["preset"])
    elif "errpreset" in args:
        # errpreset belongs to tran, not the global options statement.
        defaults = Path("seancer_defaults.txt")
        defaults.write_text("tran errpreset " + args["errpreset"] + "\n", encoding="ascii")
        cmd.extend(["+paramdefault", str(defaults)])
    if args["engine"] != "classic" and "threads" in args:
        cmd.append("+mt=" + str(args["threads"]))
    return cmd


COMPLETE = re.compile(
    r"spectre completes with\s+([0-9]{1,12}) errors?,\s*([0-9]{1,12}) warnings?"
    r"(?:,\s*(?:and\s+)?[0-9]{1,12} notices?)?\.?", re.I)


def diagnostics(stream, summary):
    # Only bounded tokens and counts go into the public summary, never log lines.
    analyses = []
    clean_completion = continued = False
    for chunk in iter(lambda: stream.readline(65536), b""):
        line = chunk.decode("utf-8", "replace").strip()
        complete = not continued and (len(chunk) < 65536 or chunk.endswith(b"\n")) and COMPLETE.fullmatch(line)
        continued = not chunk.endswith(b"\n")
        if complete:
            clean_completion = int(complete[1]) == 0
        elif re.match(r"(?:fatal|error)\b", line, re.I):
            clean_completion = False
        version = re.match(r"(?:Spectre\s+)?Version\s+([0-9][0-9.]{0,48})", line, re.I)
        if version:
            summary["spectre_version"] = version.group(1)
        analysis = re.search(r"\bAnalysis\s+[\x60']([a-z0-9_.-]{1,80})['\x60]", line, re.I)
        if analysis and len(analyses) < 128 and analysis.group(1) not in analyses:
            analyses.append(analysis.group(1))
        counts = re.search(r"(\d{1,12}) errors?,\s*(\d{1,12}) warnings?", line, re.I)
        if counts:
            summary["errors"], summary["warnings"] = map(int, counts.groups())
        elif re.match(r"(?:fatal|error)\b", line, re.I):
            summary["errors"] += 1
        elif re.match(r"warning\b", line, re.I):
            summary["warnings"] += 1
    summary["analyses"] = analyses
    return clean_completion


def archive_raw(save, candidate, outputs):
    archive = Path("raw.tar.gz")
    count = 0
    nonempty = False
    if RAW.is_symlink() and not candidate:
        raise ValueError("unexpected raw symlink")
    if not RAW.exists() and not RAW.is_symlink():
        return 0, False
    directory = not RAW.is_symlink() and RAW.is_dir()
    created = False
    if save or candidate:
        try:
            with ExitStack() as stack:
                if save:
                    tar = stack.enter_context(tarfile.open(str(archive), "x:gz", compresslevel=1))
                    created = True
                else:
                    tar = None
                for path in RAW.rglob("*") if directory else [RAW]:
                    info = path.lstat()
                    if stat.S_ISDIR(info.st_mode):
                        continue
                    if not stat.S_ISREG(info.st_mode):
                        if not candidate:
                            raise ValueError("invalid waveform file")
                        nonempty = False
                        break
                    nonempty |= info.st_size > 0
                    if tar:
                        tar.add(str(path), recursive=False)
                        count += 1
        except BaseException:
            if created and archive.exists():
                archive.unlink()
            raise
        if save:
            if count and (not candidate or nonempty):
                outputs["raw_archive"] = str(archive)
            else:
                archive.unlink()
                count = 0
    if directory:
        shutil.rmtree(RAW)
    elif RAW.is_symlink() or RAW.exists():
        RAW.unlink()
    return count, candidate and nonempty


def main():
    args = parameters()
    target = stage(args.get("entry"))
    cmd = command(args, target)
    summary = {key: args.get(key) for key in (
        "pdk", "variant", "corner", "temp", "engine", "preset", "threads", "errpreset", "format")}
    summary.update(spectre_version=None, errors=0, warnings=0)
    outputs = {"log": str(LOG)}
    # LocalBackend has already attached both stdout and stderr to LOG. Open it
    # before Spectre runs and parse that same inode after the child exits.
    with LOG.open("a+b") as log:
        started = time.monotonic()
        if os.path.samestat(os.fstat(sys.stdout.fileno()), os.fstat(log.fileno())):
            code = subprocess.call(cmd)
        else:
            # Standalone invocation: keep a log while forwarding each chunk live.
            with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as proc:
                for chunk in iter(lambda: proc.stdout.read1(65536), b""):
                    sys.stdout.buffer.write(chunk)
                    sys.stdout.buffer.flush()
                    log.write(chunk)
                    log.flush()
                code = proc.wait()
        summary.update(exit_code=code, wall_time_s=round(time.monotonic() - started, 3))
        log.seek(0)
        clean_completion = diagnostics(log, summary)
        candidate = code in (139, -signal.SIGSEGV) and clean_completion and summary["errors"] == 0
        summary["raw_files"], recover = archive_raw(args["save_raw"] and (code == 0 or candidate),
                                                    candidate, outputs)
        if recover:
            summary.update(raw_exit_code=code, teardown_sigsegv=True)
            log.write(("seancer: recovered completed waveform after Spectre teardown SIGSEGV "
                       "(exit {})\n".format(code)).encode())
    with open("result.json", "x", encoding="utf-8") as f:
        json.dump({"verdict": "none", "summary": summary, "outputs": outputs}, f, allow_nan=False)
    if code and not recover:
        sys.exit("Spectre exited with status {}".format(code))


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError, tarfile.TarError) as exc:
        sys.exit("sim.spectre: {}".format(exc))
