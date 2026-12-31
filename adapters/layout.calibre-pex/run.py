#!/usr/bin/env python3
"""Seancer Calibre 2025.2 PEX adapter. Runs in a fresh task workspace."""
import io
import json
import math
import os
from pathlib import Path
import re
import shutil
import signal
import subprocess
import sys
import tarfile
import tempfile
import time


DECK = "seancer_pex.rule"
LOG = Path("layout.calibre-pex.log")
MANIFEST = json.loads(Path(__file__).with_name("manifest.json").read_text(encoding="utf-8"))


class Invalid(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Invalid(message)


def parameters():
    args = json.loads(Path("args.json").read_text(encoding="utf-8"))
    props = MANIFEST["params"]["properties"]
    require(isinstance(args, dict) and args.keys() <= props.keys(), "unknown parameter")
    require("top" in args, "top required")
    require("rule" not in args or "pdk" in args, "rule requires pdk")
    require("window_clip" not in args or "window" in args, "window_clip requires window")
    for key, spec in props.items():
        if "default" in spec:
            args.setdefault(key, spec["default"])
        if key not in args:
            continue
        v = args[key]
        if key == "window":
            valid = (isinstance(v, list) and len(v) == 4 and
                     all(type(n) in (int, float) and math.isfinite(n) for n in v) and
                     v[0] < v[2] and v[1] < v[3])
        elif key == "threads":
            valid = type(v) is int and 1 <= v <= 64
        elif spec["type"] == "boolean":
            valid = type(v) is bool
        elif "enum" in spec:
            valid = v in spec["enum"]
        else:
            valid = isinstance(v, str) and re.fullmatch(spec["pattern"], v)
        require(valid, "invalid " + key)
    args.setdefault("schematic_top", args["top"])
    return args


def directory(name):
    path = Path(name)
    require(path.is_absolute() and path.is_dir(), "invalid PDK directory")
    return path.resolve()


def site_file(root, name):
    path = Path(name)
    require(not path.is_absolute() and ".." not in path.parts, "invalid PDK file")
    target = (root / path).resolve()
    require(root in target.parents and target.is_file(), "invalid PDK file")
    return target


def select(args, inputs, env):
    if "pdk" not in args:
        require(env["CALIBRE_ALLOW_CUSTOM_RULE"].lower() == "true", "custom rules disabled")
        require("rule_file" in inputs, "pdk or rule_file required")
        return {"file": Path(inputs["rule_file"])}, [], []
    require("rule_file" not in inputs, "pdk and rule_file are mutually exclusive")
    with open(env["CALIBRE_PDKS_FILE"], encoding="utf-8") as f:
        site = json.load(f).get(args["pdk"])
    require(site is not None, "unknown PDK: " + args["pdk"])
    section = site.get("pex")
    require(section and section.get("rules"), "PDK {} does not configure pex rules".format(args["pdk"]))
    name = args.setdefault("rule", section.get("default_rule"))
    require(isinstance(name, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", name), "invalid default_rule")
    rule = section["rules"].get(name)
    require(rule is not None, "unknown rule: " + name)
    root = directory(site["root"])
    extra = site.get("extra_readonly_dirs", [])
    require(isinstance(extra, list), "invalid extra_readonly_dirs")
    prefixes = site.get("redact_prefixes", [])
    if "redact_prefixes" in site:
        require(isinstance(prefixes, list) and prefixes and
                all(isinstance(p, str) and p.startswith("/") and not re.search(r"[\x00-\x1f\x7f-\x9f]", p)
                    for p in prefixes), "invalid redact_prefixes")
    paths = {"file": site_file(root, rule["file"])}
    for key in ("source_added", "xcell"):
        if key in rule:
            paths[key] = site_file(root, rule[key])
    paths["loopback_netns"] = rule.get("loopback_netns", False)
    require(type(paths["loopback_netns"]) is bool, "invalid loopback_netns")
    return paths, [root] + [directory(d) for d in extra], prefixes


def merge_source(source, added):
    definition = re.compile(br"^\s*\.subckt\s+(\S+)", re.I)
    end = re.compile(br"^\s*\.end(?:\s|$)", re.I)
    existing = set()
    before = 0
    for line in io.BytesIO(source):
        if end.match(line):
            break
        before += len(line)
        match = definition.match(line)
        if match:
            existing.add(match[1].lower())
    blocks = []
    block = []
    with added.open("rb") as f:
        for line in f:
            match = definition.match(line)
            if match:
                require(not block, "nested source_added definition")
                name = match[1].lower()
                block = [line]
            elif block:
                block.append(line)
                if re.match(br"^\s*\.ends(?:\s|$)", line, re.I):
                    if name not in existing:
                        blocks.append(b"".join(block).rstrip(b"\r\n") + b"\n")
                        existing.add(name)
                    block = []
    require(not block, "incomplete source_added definition")
    if not blocks:
        return source
    prefix = source[:before]
    if prefix and not prefix.endswith(b"\n"):
        prefix += b"\n"
    return prefix + b"".join(blocks) + source[before:]


def stage(args, inputs, rule, scratch):
    staged = scratch / "_input"
    staged.mkdir()
    layout = "layout.gds" if args["format"] == "gdsii" else "layout.oas"
    shutil.copyfile(inputs["layout"], str(staged / layout))
    schematic = staged / "schematic.cdl"
    shutil.copyfile(inputs["schematic"], str(schematic))
    if "source_added" in rule:
        schematic.write_bytes(merge_source(schematic.read_bytes(), rule["source_added"]))
    if "hcell" in inputs:
        shutil.copyfile(inputs["hcell"], str(staged / "hcell"))
    return layout


NETLISTS = {"spice": ("pex.netlist", "HSPICE"), "hspice": ("pex.netlist", "HSPICE"),
            "dspf": ("pex.dspf", "DSPF"), "spef": ("pex.spef", "SPEF")}


def declarations(args, layout):
    fields = {
        "LAYOUT SYSTEM": args["format"].upper(),
        "LAYOUT PATH": '"./_input/{}"'.format(layout),
        "LAYOUT PRIMARY": '"{}"'.format(args["top"]),
        "SOURCE SYSTEM": "SPICE",
        "SOURCE PATH": '"./_input/schematic.cdl"',
        "SOURCE PRIMARY": '"{}"'.format(args["schematic_top"]),
        "LVS REPORT": '"lvs.rep"',
        "ERC RESULTS DATABASE": '"erc.db" ASCII',
        "ERC SUMMARY REPORT": '"erc.sum" REPLACE',
        "MASK SVDB DIRECTORY": '"svdb" QUERY',
        "PEX NETLIST": '"{}" {}'.format(*NETLISTS[args["netlist_format"]]),
    }
    if "window" in args:
        fields["LAYOUT PRIMARY"] += "\nLAYOUT WINDOW " + " ".join(map(str, args["window"]))
        if args["window_clip"]:
            fields["LAYOUT PRIMARY"] += "\nLAYOUT WINDOW CLIP YES"
    return {k.encode(): v.encode() for k, v in fields.items()}


# Token spans let us keep comments, whitespace and opaque bytes outside the
# replaced values. Never tokenize or decode the contents of an encrypted block.
TOKEN = re.compile(br'"(?:\\.|[^"\\])*"|//.*|/\*|[{}]|(?:[^\s{}"/]|/(?![/*]))+|.')


def tokens(line, comment):
    pos, found = 0, []
    while pos < len(line):
        if comment:
            stop = line.find(b"*/", pos)
            if stop < 0:
                break
            pos, comment = stop + 2, False
            continue
        token = TOKEN.match(line, pos)
        pos = token.end()
        value = token.group()
        if value.startswith(b"//"):
            break
        if value == b"/*":
            comment = True
        elif not value.isspace():
            found.append(token)
    return found, comment


PEX_FORMATS = {b"HSPICE", b"SPICE", b"DSPF", b"SPEF", b"ELDO", b"SPECTRE",
               b"SIMPLE", b"CALIBREVIEW", b"CALIBRE_VIEW", b"RSPF"}


def rewrite(raw, fields, window, extract="rcc"):
    primary = b"LUMPED" if extract == "c" else b"DISTRIBUTED"
    tvf = raw.lower().startswith(b"#!tvf")
    newline = b"\r\n" if raw.partition(b"\n")[0].endswith(b"\r") else b"\n"
    out = bytearray()
    insert = None if tvf else 0
    depth, verbatim = 0, None
    comment = encrypted = False
    missing = dict(fields)
    for original in io.BytesIO(raw):
        if encrypted or not comment and re.match(br"\s*#ENCRYPT\b", original, re.I):
            encrypted = not re.match(br"\s*#ENDCRYPT\b", original, re.I)
            out.extend(original)
            continue
        line = original.rstrip(b"\r\n")
        eol = original[len(line):]
        parts, comment = tokens(line, comment)
        words = [p.group().upper() for p in parts]
        if not words or words[0].startswith(b"#"):
            out.extend(original)
            continue
        # Only direct statements in SVRF or TVF VERBATIM blocks are I/O.
        first = 0 if depth == (verbatim if tvf else 0) else None
        stop = len(parts)
        for i, word in enumerate(words):
            if word == b"{":
                depth += 1
                if tvf and i and words[i-1] == b"TVF::VERBATIM":
                    verbatim = depth
                    first = i + 1
                    if insert is None:
                        insert = len(out) + parts[i].end()
            elif word == b"}":
                if depth == verbatim:
                    stop = i
                    verbatim = None
                depth -= 1
        if first is not None:
            parts, words = parts[first:stop], words[first:stop]
            if window and words[:2] == [b"LAYOUT", b"WINDOW"]:
                out.extend(line[:parts[0].start()] + line[parts[-1].end():] + eol)
                continue
            for size in (3, 2):
                if len(words) <= size:
                    continue
                key = b" ".join(words[:size])
                if key not in fields:
                    continue
                value = words[size]
                if ((key == b"LVS REPORT" and value in (b"OPTION", b"MAXIMUM")) or
                        (key.endswith(b"RESULTS DATABASE") and value == b"PRECISION")):
                    break
                replacement = fields[key]
                last = parts[-1]
                if key == b"MASK SVDB DIRECTORY":
                    replacement, last = b'"svdb"', parts[size]
                main = True
                if key == b"PEX NETLIST":
                    # Only a target followed by a known format is a file declaration.
                    if value in (b"LPE", b"CONNECTION"):
                        break
                    if value in (b"DISTRIBUTED", b"LUMPED", b"SIMPLE"):
                        size += 1
                        if value != primary:
                            main = False
                            replacement = b'"pex.' + value.lower() + b'.out"'
                    if len(words) <= size + 1 or words[size + 1] not in PEX_FORMATS:
                        break
                    # Secondary modes may reject the requested main format.
                    last = parts[size + 1] if main else parts[size]
                line = line[:parts[size].start()] + replacement.replace(b"\n", eol or newline) + line[last.end():]
                if main:
                    missing.pop(key, None)
                break
        out.extend(line + eol)
    require(not encrypted, "unterminated encrypted block")
    if missing:
        require(insert is not None, "TVF requires a VERBATIM block")
        prefix = b"\n".join(k + b" " + v for k, v in missing.items())
        prefix = prefix.replace(b"\n", newline)
        if tvf:
            prefix = newline + prefix
            if out[insert:insert+1] not in (b"\r", b"\n"):
                prefix += newline
        else:
            prefix += newline
        out[insert:insert] = prefix
    return out


def commands(args, inputs, rule, dirs, env):
    mode = env["CALIBRE_LAUNCHER_MODE"]
    require(mode in ("direct", "sandbox"), "invalid launcher mode")
    cmd = [env["CALIBRE_BIN"]]
    parallel = args["threads"] > 1
    if mode == "sandbox":
        for path in dirs:
            cmd.extend(["--read-only", str(path)])
        if parallel or rule.get("loopback_netns"):
            cmd.append("--loopback-netns")
        cmd.append("--")
    turbo = ["-turbo", str(args["threads"])] if parallel else []
    hcell = ["-hcell", "./_input/hcell"] if "hcell" in inputs else []
    xcell = ["-xcell", str(rule["xcell"])] if "xcell" in rule else []
    return [
        ("phdb", cmd + ["-xrc", "-phdb"] + turbo + hcell + [DECK]),
        ("pdb", cmd + ["-xrc", "-pdb", "-" + args["extract"]] + turbo + xcell + [DECK]),
        ("fmt", cmd + ["-xrc", "-fmt", "-c" if args["extract"] == "c" else "-all", DECK]),
    ]


def log_pattern(paths, prefixes):
    # Consume the whole path before matching exact site directories. A prefix
    # inside another path (e.g. ../home/) is not an absolute path start.
    patterns = [br"(?<![\w./-])" + re.escape(p.encode()) + br'[^\s"\'<>|;,)]*'
                for p in sorted(prefixes, key=len, reverse=True)]
    exact = sorted((os.fsencode(p) for p in paths if p), key=len, reverse=True)
    patterns.extend(re.escape(p) for p in exact)
    return re.compile(b"|".join(patterns))


def launch(cmd, log, private, summary, stage, scratch):
    # LocalBackend already redirects stdout to LOG. Tee only in standalone runs.
    attached = os.path.samestat(os.fstat(sys.stdout.fileno()), os.fstat(log.fileno()))

    def emit(line):
        line = private.sub(b"[site]", line)
        sys.stdout.buffer.write(line)
        sys.stdout.buffer.flush()
        if not attached:
            log.write(line)
            log.flush()

    emit(("=== {} ===\n".format(stage.upper())).encode())
    with subprocess.Popen(cmd, cwd=str(scratch), stdout=subprocess.PIPE, stderr=subprocess.STDOUT) as proc:
        try:
            for line in proc.stdout:
                emit(line)
                if not summary["calibre_version"]:
                    version = re.search(br"\bCalibre\b.*?\b[vV]?(\d{4}\.\d+[\w.-]*)", line, re.I)
                    if version:
                        summary["calibre_version"] = version[1][:64].decode("ascii")
            return proc.wait()
        finally:
            # On SIGTERM unwind the reader, then let Popen.__exit__ reap the child.
            if proc.poll() is None:
                proc.terminate()


def regular(path):
    require(not path.is_symlink(), "unexpected output symlink")
    return path.is_file()


def archive(scratch, name, files):
    count = 0
    with tarfile.open(str(scratch / name), "x:gz", compresslevel=1) as tar:
        for path in files:
            require(not path.is_symlink(), "unexpected archive symlink")
            if path.is_dir():
                continue
            require(path.is_file(), "invalid archive member")
            tar.add(str(path), arcname=str(path.relative_to(scratch)), recursive=False)
            count += 1
    return count


def svdb(save, outputs, scratch):
    root = scratch / "svdb"
    require(not root.is_symlink(), "unexpected svdb symlink")
    if save and root.is_dir() and archive(scratch, "svdb.tar.gz", root.rglob("*")):
        outputs["svdb_archive"] = "svdb.tar.gz"


def finish(args, summary, outputs, code, scratch):
    main = scratch / NETLISTS[args["netlist_format"]][0]
    require(regular(main) and main.stat().st_size, "missing or empty PEX netlist")
    files = [main]
    for path in sorted(scratch.glob("pex.*")):
        if re.fullmatch(r"pex(?:\.[\w$+-]+)*\.(?:pex|pxi|lvs\.ext|pex\.report[\w.-]*)", path.name, re.I):
            if not path.name.lower().endswith((".tmp", ".bak", ".temp")) and regular(path):
                files.append(path)
    summary["archive_files"] = archive(scratch, "pex.tar.gz", files)
    summary["netlist_bytes"] = main.stat().st_size
    outputs.update(netlist=main.name, pex_archive="pex.tar.gz")
    if regular(scratch / "lvs.rep"):
        outputs["lvs_report"] = "lvs.rep"
    return "none"


def workdir(root, dirs):
    parent = Path(root or tempfile.gettempdir())
    require(parent.is_absolute() and parent.is_dir(), "invalid CALIBRE_WORK_ROOT")
    parent = parent.resolve()
    for path in [Path.cwd()] + dirs:
        require(parent != path and path not in parent.parents and parent not in path.parents,
                "scratch root overlaps task or read-only directory")
    return Path(tempfile.mkdtemp(prefix="seancer-calibre-", dir=str(parent)))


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


def terminate(signum, frame):
    signal.signal(signum, signal.SIG_IGN)
    raise SystemExit(128 + signum)


def catalog():
    defaults = MANIFEST["env"]
    path = os.environ.get("CALIBRE_PDKS_FILE", defaults["CALIBRE_PDKS_FILE"])
    custom = os.environ.get("CALIBRE_ALLOW_CUSTOM_RULE", defaults["CALIBRE_ALLOW_CUSTOM_RULE"])
    pdks = {}
    with open(path, encoding="utf-8") as f:
        sites = json.load(f)
    for name, site in sites.items():
        section = site.get("pex") or {}
        rules = section.get("rules")
        if not rules:
            continue
        require(isinstance(rules, dict) and all(re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", key)
                                                 for key in [name, *rules]), "invalid catalog")
        entry = {"rules": sorted(rules)}
        default = section.get("default_rule")
        if default:
            require(default in rules, "invalid default_rule")
            entry["default_rule"] = default
        pdks[name] = entry
    print(json.dumps(dict(custom_rule_allowed=custom.lower() == "true", pdks=pdks), sort_keys=True))


def main():
    start = time.monotonic()
    args = parameters()
    inputs = json.loads(os.environ["SEANCER_INPUTS"])
    require(isinstance(inputs, dict) and inputs.keys() <= MANIFEST["inputs"].keys(), "unknown input")
    for name in MANIFEST["required_inputs"]:
        require(name in inputs, "missing input: " + name)
    for name, path in inputs.items():
        require(not Path(path).is_symlink() and Path(path).is_file(), "invalid input: " + name)
    if "format" not in args:
        ref = json.loads(os.environ.get("SEANCER_INPUT_REFS", "{}")).get("layout")
        if isinstance(ref, dict):
            ref = ref.get("entry") or ref.get("file")
        suffix = Path(ref or inputs["layout"]).suffix.lower()
        args["format"] = "oasis" if suffix in (".oas", ".oasis") else "gdsii"
    env = {key: os.environ.get(key, value) for key, value in MANIFEST["env"].items()}
    rule, dirs, prefixes = select(args, inputs, env)
    summary = dict(args, calibre_version=None, pdk=args.get("pdk"), rule=args.get("rule"),
                   window=args.get("window"))
    outputs = {"log": str(LOG)}
    summary["stages"] = []
    scratch = workdir(env.get("CALIBRE_WORK_ROOT"), dirs)
    try:
        private = log_pattern([scratch] + dirs + [env["CALIBRE_BIN"], env["CALIBRE_PDKS_FILE"]], prefixes)
        layout = stage(args, inputs, rule, scratch)
        deck = rewrite(rule["file"].read_bytes(), declarations(args, layout), "window" in args, args["extract"])
        with (scratch / DECK).open("xb") as f:
            f.write(deck)
        del deck
        with LOG.open("ab") as log:
            for name, cmd in commands(args, inputs, rule, dirs, env):
                started = time.monotonic()
                code = launch(cmd, log, private, summary, name, scratch)
                summary["stages"].append(dict(stage=name, exit_code=code,
                                              duration_s=round(time.monotonic() - started, 3)))
                require(code == 0, "Calibre failed at " + name)
        summary["exit_code"] = code
        verdict = finish(args, summary, outputs, code, scratch)
        svdb(args["save_svdb"], outputs, scratch)
        publish(scratch, outputs)
    finally:
        shutil.rmtree(str(scratch), ignore_errors=True)
    summary["duration_s"] = round(time.monotonic() - start, 3)
    with open("result.json", "x", encoding="utf-8") as f:
        json.dump(dict(summary=summary, verdict=verdict, outputs=outputs), f, allow_nan=False)


if __name__ == "__main__":
    signal.signal(signal.SIGTERM, terminate)
    try:
        if sys.argv[1:] == ["--catalog"]:
            catalog()
        else:
            main()
    except Invalid as exc:
        sys.exit("layout.calibre-pex: " + str(exc))
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError, RuntimeError, tarfile.TarError):
        # Host-side errors may contain private absolute paths.
        sys.exit("layout.calibre-pex: invalid configuration, input or tool output")
