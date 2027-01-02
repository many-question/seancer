#!/usr/bin/env python3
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
    require(type(args.get("save_raw", True)) is bool, "invalid save_raw")
    mode = args.setdefault("raw_mode", "archive" if args.get("save_raw", True) else "none")
    require("save_raw" not in args or args["save_raw"] == (mode != "none"), "conflicting save_raw and raw_mode")
    require(type(args.setdefault("checkpoint", False)) is bool, "invalid checkpoint")
    for key in ("ckptclock_s", "flushpoints"):
        if key in args:
            require(type(args[key]) is int and args[key] >= 1, "invalid " + key)
    require("ckptclock_s" not in args or args["checkpoint"], "ckptclock_s requires checkpoint")
    if "flushtime" in args:
        require(number(args["flushtime"]) and args["flushtime"] > 0, "invalid flushtime")
    if engine == "spectrex":
        args.setdefault("preset", "cx")
        require("errpreset" not in args, "Spectre X uses preset instead of errpreset")
    else:
        require("preset" not in args, "preset requires spectrex")
        require("postlpreset" not in args, "postlpreset requires spectrex")
    if "postlayout" in args:
        require(engine in ("aps", "aps++"), "postlayout requires aps or aps++")
    if "rcnet_fmax" in args:
        require("postlayout" in args, "rcnet_fmax requires postlayout")
        require(number(args["rcnet_fmax"]) and args["rcnet_fmax"] > 0, "invalid rcnet_fmax")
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
    require(p.is_absolute() and p.is_dir(), "PDK mount must be an existing absolute directory")
    return p.resolve()


def model_path(root, name, is_dir=False):
    path = root / relative(name)
    resolved = path.resolve()
    require(root in resolved.parents or resolved == root, "model path escapes root")
    require(path.is_dir() if is_dir else path.is_file(), "missing model path")
    return path


def read_pdks():
    config = os.environ.get("SPECTRE_PDKS_FILE", "/etc/seancer/spectre-pdks.json")
    with open(config, encoding="utf-8") as f:
        return json.load(f)


def catalog():
    def corners(group, fallback=None):
        require(isinstance(group.get("corners"), dict) and group["corners"], "invalid corners")
        keys = sorted(logical_name(k, "corner") for k in group["corners"])
        result = {"corners": keys}
        default = group.get("default_corner", fallback)
        if "default_corner" in group or fallback is not None:
            require(default in keys, "invalid default_corner")
            result["default_corner"] = logical_name(default, "default_corner")
        return result

    pdks = {}
    for name, site in read_pdks().items():
        logical_name(name, "pdk")
        if "variants" not in site:
            pdks[name] = corners(site)
            continue
        require(isinstance(site["variants"], dict) and site["variants"], "invalid variants")
        variants = {logical_name(k, "variant"): corners(v, site.get("default_corner"))
                    for k, v in site["variants"].items()}
        pdks[name] = {"variants": variants}
        if "default_variant" in site:
            require(site["default_variant"] in variants, "invalid default_variant")
            pdks[name]["default_variant"] = logical_name(site["default_variant"], "default_variant")
    print(json.dumps({"pdks": pdks}, sort_keys=True))


def models(args, lines, search, private, explicit):
    if "pdk" not in args:
        return []
    pdk = read_pdks().get(logical_name(args["pdk"], "pdk"))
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
    if "redact_prefixes" in pdk:
        prefixes = pdk["redact_prefixes"]
        require(isinstance(prefixes, list) and prefixes and
                all(isinstance(p, str) and p.startswith("/") and not re.search(r"[\x00-\x1f\x7f-\x9f]", p)
                    for p in prefixes), "invalid redact_prefixes")
        explicit.update(prefixes)
    private.add(pdk["root"])
    private.update(pdk.get("extra_readonly_dirs", []))
    root = directory(pdk["root"])
    mounts = [root] + [directory(d) for d in pdk.get("extra_readonly_dirs", [])]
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
    return mounts


def command(args, target):
    lines = ["// Seancer Spectre wrapper", "simulator lang=spectre"]
    search = [STAGE]
    private, prefixes = {str(Path.cwd()), str(Path.cwd().resolve())}, set()
    mounts = models(args, lines, search, private, prefixes)
    private.update(map(str, mounts))
    for key, value in sorted(args.get("vars", {}).items()):
        lines.append("parameters {}={}".format(key, value))
    if "temp" in args:
        lines.append("seancer_temp options temp={}".format(args["temp"]))
    if "ckptclock_s" in args:
        lines.append("seancer_ckpt options ckptclock={}".format(args["ckptclock_s"]))
    if target.suffix.lower() in SPICE:
        lines.append("simulator lang=spice")
        lines.append(".include " + quoted("./" + str(target)))
    else:
        lines.append("include " + quoted("./" + str(target)))
    WRAPPER.write_text("\n".join(lines) + "\n", encoding="utf-8")

    cmd = [os.environ.get("SPECTRE_BIN", "/usr/local/bin/spectre261-sandbox")]
    mode = os.environ.get("SPECTRE_LAUNCHER_MODE", "sandbox")
    require(mode in ("direct", "sandbox"), "invalid SPECTRE_LAUNCHER_MODE")
    if mode == "sandbox":
        for mount in mounts:
            cmd.extend(["--read-only", str(mount)])
        cmd.append("--")
    cmd.extend([str(WRAPPER), "-log", "-format", args["format"], "-raw", str(RAW)])
    for path in search:
        cmd.append("-I" + str(path))
    if args["engine"] in ("aps", "aps++"):
        flag = "++aps" if args["engine"] == "aps++" else "+aps"
        cmd.append(flag + "=" + args["errpreset"] if "errpreset" in args else flag)
        if "postlayout" in args:
            mode = args["postlayout"]
            cmd.append("+postlayout" if mode == "default" else "+postlayout=" + mode)
        if "rcnet_fmax" in args:
            cmd.append("+rcnet_fmax=" + format(args["rcnet_fmax"], ".15g"))
    elif args["engine"] == "spectrex":
        cmd.append("+preset=" + args["preset"])
        if "postlpreset" in args:
            cmd.append("+postlpreset=" + args["postlpreset"])
    keys = ("errpreset", "flushtime", "flushpoints") if args["engine"] == "classic" else ("flushtime", "flushpoints")
    params = ["tran {} {}\n".format(key, args[key]) for key in keys if key in args]
    if params:
        defaults = Path("seancer_defaults.txt")
        defaults.write_text("".join(params), encoding="ascii")
        cmd.extend(["+paramdefault", str(defaults)])
    if args["engine"] != "classic" and "threads" in args:
        cmd.append("+mt=" + str(args["threads"]))
    if args["checkpoint"]:
        cmd.extend(["+checkpoint", "-savestate"])
    inputs = json.loads(os.environ["SEANCER_INPUTS"])
    if "checkpoint" in inputs:
        src = Path(inputs["checkpoint"])
        require(stat.S_ISREG(src.lstat().st_mode), "checkpoint must be a regular file")
        shutil.copyfile(src, STAGE / "recover.ckpt")
        cmd.append("+recover=./_input/recover.ckpt")
    boundary = br"(?:(?<![\w./-])|(?<=-I))"
    patterns = [(boundary if p not in private else b"") + re.escape(os.fsencode(p)) + br'[^\s"\'<>|;,)]*'
                for p in sorted(private | prefixes, key=len, reverse=True)]
    return cmd, re.compile(b"|".join(patterns)) if patterns else None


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


def collect_checkpoint(outputs):
    # Recovery can leave the original raw directory with only restart files.
    resumed = Path("raw0")
    candidates = list(Path(".").glob("*.ckpt"))
    for folder in (RAW, resumed):
        if not folder.is_symlink() and folder.is_dir():
            candidates.extend(folder.rglob("*.ckpt"))
    latest = max((p for p in candidates if stat.S_ISREG(p.lstat().st_mode) and p.stat().st_size),
                 key=lambda p: p.stat().st_mtime_ns, default=None)
    if latest:
        dst = Path("checkpoint.ckpt")
        if latest != dst:
            if dst.exists() or dst.is_symlink():
                dst.unlink()
            shutil.copyfile(latest, dst)
        outputs["checkpoint"] = str(dst)
    if resumed.is_symlink() or not resumed.is_dir() or not any(resumed.iterdir()):
        return
    if RAW.is_symlink():
        return
    if RAW.exists():
        if not RAW.is_dir():
            return
        for path in RAW.rglob("*"):
            if path.is_symlink() or not (path.is_dir() or path.is_file()):
                return
            if path.is_file() and path.suffix != ".ckpt" and path.stat().st_size:
                return
        shutil.rmtree(RAW)
    resumed.rename(RAW)


# Tokenize quoted strings as units, including escaped quotes and embedded newlines.
# The alternatives inside a string are disjoint, even for a malformed index.
PSF_TOKEN = re.compile(r'"[^"\\]*(?:\\.[^"\\]*)*"|[^\s"()]+|[()"]', re.S)


def analysis_files(text):
    text = text.strip()
    require(text.partition("\n")[0].strip() == "HEADER" and text.rpartition("\n")[2].strip() == "END",
            "incomplete PSF logFile")
    value = re.search(r"(?m)^[ \t]*VALUE[ \t]*$", text)
    require(value, "missing PSF VALUE")
    tokens = (m.group() for m in PSF_TOKEN.finditer(text, value.end()))
    previous = ""
    depth = 0
    for token in tokens:
        require(token != '"', "unterminated PSF string")
        if token == '"analysisInst"' and depth == 0:
            require(previous.startswith('"') and next(tokens, "") == "(", "invalid analysisInst")
            kind, data = next(tokens, ""), next(tokens, "")
            require(all(len(v) >= 2 and v.startswith('"') for v in (kind, data)), "invalid analysis fields")
            if data != '""':
                yield data[1:-1]
            depth = 1
        elif token == "(":
            depth += 1
        elif token == ")":
            depth -= 1
            require(depth >= 0, "unexpected PSF delimiter")
        previous = token
    require(depth == 0, "incomplete PSF record")


def ascii_complete(path, size):
    # Keep both line boundaries in the sample: a partial last line ending in
    # "END" at the seek boundary must not pass as a standalone terminator.
    with path.open("rb") as f:
        head = f.read(1024).lstrip()
        f.seek(max(0, size - 4096))
        tail = f.read(4096).rstrip()
    return (b"\n" in head and head.partition(b"\n")[0].strip() == b"HEADER"
            and b"\n" in tail and tail.rpartition(b"\n")[2].strip() == b"END")


def verify_waveforms(fmt):
    if fmt not in ("psfascii", "psfxl", "psfbin"):
        return False
    try:
        if not stat.S_ISDIR(RAW.lstat().st_mode):
            return False
        index = RAW / "logFile"
        info = index.lstat()
        limit = 4 * 1024 * 1024
        if not stat.S_ISREG(info.st_mode) or not 0 < info.st_size <= limit:
            return False
        with index.open("rb") as f:
            content = f.read(limit + 1)
        if len(content) != info.st_size:
            return False
        found = False
        for name in analysis_files(content.decode("utf-8").replace("\r\n", "\n")):
            if re.search(r"[\x00-\x1f\x7f-\x9f]", name):
                return False
            path = RAW
            for part in relative(name).parts:
                path /= part
                info = path.lstat()
                if stat.S_ISLNK(info.st_mode):
                    return False
            if path == RAW or path == index or path.suffix == ".ckpt":
                return False
            if not stat.S_ISREG(info.st_mode) or not info.st_size:
                return False
            if fmt == "psfascii" and not ascii_complete(path, info.st_size):
                return False
            found = True
        return found
    except (ValueError, OSError):
        return False


def archive_raw(save, candidate, outputs, keep_dir=False):
    archive = Path("raw.tar.gz")
    count = 0
    nonempty = False
    if not RAW.exists() and not RAW.is_symlink():
        return 0, False
    directory = not RAW.is_symlink() and RAW.is_dir()
    if keep_dir and save and not directory and not candidate:
        raise ValueError("raw_mode=dir requires directory waveforms")
    created = False
    if save or candidate:
        try:
            with ExitStack() as stack:
                if save and not keep_dir:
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
                    nonempty |= path.suffix != ".ckpt" and info.st_size > 0
                    if save:
                        count += 1
                    if tar:
                        tar.add(str(path), recursive=False)
        except BaseException:
            if created and archive.exists():
                archive.unlink()
            raise
        if save and keep_dir:
            if directory and count and (not candidate or nonempty):
                outputs["raw_dir"] = str(RAW)
                return count, candidate
            count, nonempty = 0, False
        elif save:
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
    cmd, private = command(args, target)
    summary = {key: args.get(key) for key in (
        "pdk", "variant", "corner", "temp", "engine", "preset", "threads", "errpreset", "format",
        "postlayout", "rcnet_fmax", "postlpreset", "raw_mode", "flushtime", "flushpoints",
        "checkpoint", "ckptclock_s")}
    summary.update(spectre_version=None, errors=0, warnings=0)
    outputs = {"log": str(LOG)}
    # LocalBackend has already attached both stdout and stderr to LOG. Open it
    # before the launcher runs and parse that same inode after the child exits.
    with LOG.open("a+b") as log:
        started = time.monotonic()
        attached = os.path.samestat(os.fstat(sys.stdout.fileno()), os.fstat(log.fileno()))
        with subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as proc:
            if args["checkpoint"]:
                signal.signal(signal.SIGTERM, lambda signum, frame: proc.send_signal(signum))
            # Assemble complete lines before redaction, including split pipe writes.
            for line in proc.stdout:
                if private:
                    line = private.sub(b"[site]", line)
                sys.stdout.buffer.write(line)
                sys.stdout.buffer.flush()
                if not attached:
                    log.write(line)
                    log.flush()
            code = proc.wait()
            if args["checkpoint"]:
                signal.signal(signal.SIGTERM, signal.SIG_DFL)
        summary.update(exit_code=code, wall_time_s=round(time.monotonic() - started, 3))
        log.seek(0)
        clean_completion = diagnostics(log, summary)
        segfault = code in (139, -signal.SIGSEGV)
        candidate = segfault and clean_completion and summary["errors"] == 0
        collect_checkpoint(outputs)
        if RAW.is_symlink() and not segfault:
            raise ValueError("unexpected raw symlink")
        verified = candidate and verify_waveforms(args["format"])
        mode = args["raw_mode"]
        summary["raw_files"], recover = archive_raw(mode != "none" and (code == 0 or verified),
                                                    verified, outputs, keep_dir=mode == "dir")
        if recover:
            summary.update(raw_exit_code=code, teardown_sigsegv=True, waveform_verified=True)
            log.write(("seancer: recovered verified waveform after Spectre teardown SIGSEGV "
                       "(exit {})\n".format(code)).encode())
        elif segfault:
            reason = "waveform integrity check failed" if candidate else "no clean simulation completion"
            log.write(("seancer: refused Spectre teardown SIGSEGV recovery "
                       "(exit {}): {}\n".format(code, reason)).encode())
    with open("result.json", "x", encoding="utf-8") as f:
        json.dump({"verdict": "none", "summary": summary, "outputs": outputs}, f, allow_nan=False)
    if code and not recover:
        if segfault and attached:
            sys.exit(1)
        sys.exit("Spectre exited with status {}".format(code))


if __name__ == "__main__":
    try:
        if sys.argv[1:] == ["--catalog"]:
            catalog()
        else:
            main()
    except ValueError as exc:
        sys.exit("sim.spectre: {}".format(exc))
    except (OSError, KeyError, TypeError, AttributeError, OverflowError, RuntimeError, tarfile.TarError):
        sys.exit("sim.spectre: invalid configuration, input or tool output")
