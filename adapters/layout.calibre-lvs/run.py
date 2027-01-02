#!/usr/bin/env python3
"""Seancer Calibre 2025.2 LVS adapter. Runs in a fresh task workspace."""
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


DECK = "seancer_lvs.rule"
LOG = Path("layout.calibre-lvs.log")
MANIFEST = json.loads(Path(__file__).with_name("manifest.json").read_text(encoding="utf-8"))


class Invalid(Exception):
    pass


def require(ok, message):
    if not ok:
        raise Invalid(message)


# The longest matching prefix controls both validation and in-place replacement.
SINGLE = {
    "LAYOUT CASE": "bool", "TEXT DEPTH": "count", "PORT DEPTH": "count",
    "VIRTUAL CONNECT COLON": "bool", "VIRTUAL CONNECT REPORT": "bool",
    "VIRTUAL CONNECT REPORT MAXIMUM": "count", "VIRTUAL CONNECT DEPTH": "count",
    "LVS GLOBALS ARE PORTS": "bool", "LVS FILTER UNUSED OPTION": "flags",
    "LVS RECOGNIZE GATES": "gates", "LVS REDUCE SPLIT GATES": "bool",
    "LVS ALL CAPACITOR PINS SWAPPABLE": "bool", "LVS ABORT ON SOFTCHK": "bool",
    "LVS ABORT ON SUPPLY ERROR": "bool", "LVS ABORT ON ERC ERROR": "bool",
    "LVS IGNORE PORTS": "bool", "LVS CHECK PORT NAMES": "bool",
    "LVS COMPARE CASE": "case", "SOURCE CASE": "bool", "LVS SPICE PREFER PINS": "bool",
    "LVS SPICE REPLICATE DEVICES": "bool", "LVS SPICE SLASH IS SPACE": "bool",
    "LVS REPORT OPTION": "flags", "LVS REPORT MAXIMUM": "count", "ERC MAXIMUM RESULTS": "count",
    **{"LVS " + op + " " + device: "bool" for op in ("FILTER UNUSED", "REDUCE PARALLEL")
       for device in ("MOS", "BIPOLAR", "CAPACITORS", "DIODES", "RESISTORS")},
    **{"LVS REDUCE SERIES " + device: "bool" for device in ("MOS", "CAPACITORS", "RESISTORS")},
}
ADDITIVE = {
    "EXCLUDE CELL", "EXPAND CELL", "VIRTUAL CONNECT NAME",
    "LVS POWER NAME", "LVS GROUND NAME", "LVS BOX", "LVS FILTER", "ERC SELECT CHECK", "ERC UNSELECT CHECK",
}
VERBS = SINGLE.keys() | ADDITIVE
NAME = r"[A-Za-z_][A-Za-z0-9_]{0,127}"
ATOM = r"[A-Za-z0-9_.+-]{1,128}"
PATTERN = r"[A-Za-z0-9_.*?+!:-]+"
NET = PATTERN + r"(?:\[[0-9:*?]{1,16}\])*"
DEVICE = r"[A-Za-z_]\w*\([A-Za-z_]\w*\)"


def verb(words):
    for n in (5, 4, 3, 2):
        if len(words) >= n:
            key = " ".join(words[:n])
            if key in VERBS:
                return key
    return None


def directive(line):
    require(isinstance(line, str) and re.fullmatch(r"[ -~]{1,512}", line), "invalid SVRF line")
    words = line.upper().split()
    normalized = " ".join(words)
    if re.match(r"(DRC|ERC) CHECK TEXT\b", normalized):
        raise Invalid("CHECK TEXT is forbidden")
    if re.match(r"# *(UN)?DEFINE\b|VARIABLE\b", normalized):
        raise Invalid("use defines or variables")
    if re.match(r"PEX (NETLIST|GROUND)\b", normalized):
        raise Invalid("use ground, ground_export, extract or netlist_format")
    require(not any(c in line for c in "{}\\$`;/#") and ".." not in line, "unsafe SVRF override")
    key = verb(words)
    require(key, "forbidden SVRF directive")
    args = words[len(key.split()):]
    shape = SINGLE.get(key)
    if shape == "bool":
        valid = args in (["YES"], ["NO"])
    elif shape == "count":
        valid = len(args) == 1 and (args[0] == "ALL" or args[0].isdigit())
    elif shape == "gates":
        valid = len(args) == 1 and args[0] in ("ALL", "NONE", "SIMPLE", "YES", "NO")
    elif shape == "case":
        valid = bool(args) and all(a in ("NAMES", "TYPES", "SUBTYPES", "VALUES", "YES", "NO") for a in args)
    elif shape == "flags":
        valid = bool(args) and all(re.fullmatch("[A-Z]+", a) for a in args)
    elif key == "LVS FILTER":
        valid = (bool(args) and args[0] != "UNUSED" and re.fullmatch(NAME + "|" + DEVICE, args[0])
                 and all(a in ("OPEN", "SHORT", "LAYOUT", "SOURCE", "BOTH") for a in args[1:]))
    else:
        token = NET if key.endswith(" NAME") or key.startswith("PEX EXTRACT ") else PATTERN
        valid = bool(args) and all(re.fullmatch(token + '|"' + token + '"', a) for a in args)
    require(valid, "invalid arguments for " + key)
    return key, line.strip().encode("ascii")


def overrides(args):
    defines, variables, commands = {}, {}, []
    for key, value in args.get("defines", {}).items():
        if type(value) is bool:
            line = ("#DEFINE " if value else "#UNDEFINE ") + key
        else:
            line = "#DEFINE {} {}".format(key, value)
        defines[key.encode()] = line.encode()
    for key, value in args.get("variables", {}).items():
        require(key.upper() not in variables, "duplicate variable")
        scalar = '"{}"'.format(value) if isinstance(value, str) else str(value)
        variables[key.upper()] = "VARIABLE {} {}".format(key, scalar).encode()
    seen = set()
    for line in args.get("svrf_overrides", []):
        key, text = directive(line)
        if key in SINGLE:
            require(key not in seen, "duplicate SVRF directive: " + key)
            seen.add(key)
        commands.append((key, text))
    return defines, variables, commands


def override_policy(rule, default):
    enabled = rule.get("allow_svrf_overrides", default)
    require(type(enabled) is bool, "invalid allow_svrf_overrides")
    return enabled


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
        if key in ("defines", "variables"):
            valid = isinstance(v, dict) and len(v) <= 64 and all(
                re.fullmatch(NAME, k) and (
                    (key == "defines" and type(x) is bool) or
                    (type(x) in (int, float) and math.isfinite(x)) or
                    (isinstance(x, str) and re.fullmatch(ATOM, x)))
                for k, x in v.items())
        elif key == "svrf_overrides":
            if isinstance(v, str):
                args[key] = v = [v]
            valid = isinstance(v, list) and 1 <= len(v) <= 64
        elif key == "window":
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


def overridden(args):
    return any(args.get(k) for k in ("defines", "variables", "svrf_overrides"))


def select(args, inputs, env):
    enabled = env.get("CALIBRE_ALLOW_SVRF_OVERRIDES", "true").lower() == "true"
    if "pdk" not in args:
        require(enabled or not overridden(args), "SVRF overrides disabled")
        require(env["CALIBRE_ALLOW_CUSTOM_RULE"].lower() == "true", "custom rules disabled")
        require("rule_file" in inputs, "pdk or rule_file required")
        return {"file": Path(inputs["rule_file"])}, [], []
    require("rule_file" not in inputs, "pdk and rule_file are mutually exclusive")
    with open(env["CALIBRE_PDKS_FILE"], encoding="utf-8") as f:
        site = json.load(f).get(args["pdk"])
    require(site is not None, "unknown PDK: " + args["pdk"])
    section = site.get("lvs")
    require(section and section.get("rules"), "PDK {} does not configure lvs rules".format(args["pdk"]))
    name = args.setdefault("rule", section.get("default_rule"))
    require(isinstance(name, str) and re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", name), "invalid default_rule")
    rule = section["rules"].get(name)
    require(rule is not None, "unknown rule: " + name)
    require(override_policy(rule, enabled) or not overridden(args), "SVRF overrides disabled")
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
    }
    if "window" in args:
        fields["LAYOUT PRIMARY"] += "\nLAYOUT WINDOW " + " ".join(map(str, args["window"]))
        if args["window_clip"]:
            fields["LAYOUT PRIMARY"] += "\nLAYOUT WINDOW CLIP YES"
    return {k.encode(): v.encode() for k, v in fields.items()}


# Token spans let us keep comments, whitespace and opaque bytes outside the
# replaced values. Never tokenize or decode the contents of an encrypted block.
TOKEN = re.compile(br'"(?:\\.|[^"\\])*"|//.*|/\*|[{}]|(?:[^\s{}"/]|/(?![/*]))+|.')
TCL_TOKEN = re.compile(br'"(?:\\.|[^"\\])*"|[{}]|[^\s{}"]+|.')


def tokens(line, comment, svrf=True):
    pos, found = 0, []
    while pos < len(line):
        if comment:
            stop = line.find(b"*/", pos)
            if stop < 0:
                break
            pos, comment = stop + 2, False
            continue
        token = (TOKEN if svrf else TCL_TOKEN).match(line, pos)
        pos = token.end()
        value = token.group()
        if svrf and value.startswith(b"//"):
            break
        if svrf and value == b"/*":
            comment = True
        elif not value.isspace():
            found.append(token)
    return found, comment


def rewrite(raw, fields, window, args=None):
    args = args or {}
    defines, variables, commands = overrides(args)
    singles = {k: text for k, text in commands if k in SINGLE}
    matched = set()
    ifdef_depth = bracket_depth = 0
    dropping_block = False
    tail = None
    tvf = raw.lower().startswith(b"#!tvf")
    newline = b"\r\n" if raw.partition(b"\n")[0].endswith(b"\r") else b"\n"
    out = bytearray()
    insert = None if tvf else 0
    depth, verbatim = 0, None
    comment = encrypted = False
    missing = dict(fields)
    for original in io.BytesIO(raw):
        svrf = not tvf or verbatim is not None
        if not svrf and original.lstrip().startswith(b"#"):
            out.extend(original)
            continue
        if encrypted or not comment and re.match(br"\s*#ENCRYPT\b", original, re.I):
            encrypted = not re.match(br"\s*#ENDCRYPT\b", original, re.I)
            out.extend(original)
            continue
        line = original.rstrip(b"\r\n")
        eol = original[len(line):]
        parts, comment = tokens(line, comment, svrf)
        words = [p.group().upper() for p in parts]
        if not words:
            if not dropping_block:
                out.extend(original)
            continue
        # Ignore statements inside device/tolerance blocks. When replacing
        # their owning singleton, discard its entire original tolerance list.
        if bracket_depth:
            for i, word in enumerate(words):
                if not word.startswith(b'"'):
                    bracket_depth += word.count(b"[") - word.count(b"]")
                if bracket_depth <= 0:
                    break
            if bracket_depth > 0:
                if not dropping_block:
                    out.extend(original)
                continue
            # A TVF closing brace may follow the last bracket on this line.
            if dropping_block:
                dropping_block = False
                line = line[parts[i].end():]
                if not line.strip():
                    continue
                parts, comment = tokens(line, False)
            else:
                parts = parts[i+1:]
            words = [p.group().upper() for p in parts]
        # Only edit direct statements in SVRF or a TVF VERBATIM block.
        first = 0 if depth == (verbatim if tvf else 0) else None
        stop = len(parts)
        closing = None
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
                    closing = len(line) - parts[i].start()
                    verbatim = None
                depth -= 1
        if first is not None:
            parts, words = parts[first:stop], words[first:stop]
            bracket_depth = sum(w.count(b"[") - w.count(b"]") for w in words if not w.startswith(b'"'))
            key = verb([w.decode("ascii", "replace") for w in words[:5]]) if singles else None
            replace = None
            if words and words[0].startswith(b"#"):
                directive_words = b" ".join(p.group() for p in parts[:3]).lstrip(b"# ").split()
                if directive_words:
                    op = directive_words[0].upper()
                    if op in (b"IF", b"IFDEF", b"IFNDEF"):
                        ifdef_depth += 1
                    elif op == b"ENDIF":
                        ifdef_depth = max(0, ifdef_depth - 1)
                    elif (not ifdef_depth and op in (b"DEFINE", b"UNDEFINE") and
                          len(directive_words) > 1 and directive_words[1] in defines):
                        replace = b""
            elif words[:1] == [b"VARIABLE"] and len(words) > 1:
                name = words[1].decode("ascii", "replace")
                if name in variables:
                    matched.add(("variable", name))
                    replace = variables[name]
            elif key in singles:
                dropping_block = bracket_depth > 0
                matched.add(key)
                replace = singles[key]
            if window and words[:2] == [b"LAYOUT", b"WINDOW"]:
                replace = b""
            if replace is not None:
                line = line[:parts[0].start()] + replace + line[parts[-1].end():]
                words = []
            for size in (3, 2):
                if len(words) <= size:
                    continue
                key = b" ".join(words[:size])
                if key not in fields:
                    continue
                value = words[size]
                if ((key == b"LVS REPORT" and value in (b"OPTION", b"MAXIMUM", b"WARNINGS", b"UNITS")) or
                        (key.endswith(b"RESULTS DATABASE") and value == b"PRECISION")):
                    break
                replacement = fields[key]
                last = parts[-1]
                if key == b"MASK SVDB DIRECTORY":
                    replacement, last = b'"svdb"', parts[size]
                line = line[:parts[size].start()] + replacement.replace(b"\n", eol or newline) + line[last.end():]
                missing.pop(key, None)
                break
        if closing is not None:
            tail = len(out) + len(line) - closing
        out.extend(line + eol)
    require(not encrypted, "unterminated encrypted block")
    require(not dropping_block, "unterminated tolerance block")
    # Insert the tail first so offsets into the first VERBATIM stay valid.
    suffix = [text for key, text in commands if key not in matched]
    if suffix:
        at = tail if tvf else len(out)
        require(at is not None, "TVF requires a closed VERBATIM block")
        separator = b"" if not at or out[at-1:at] == b"\n" else newline
        out[at:at] = separator + newline.join(suffix) + newline
    header = [k + b" " + v for k, v in missing.items()] + list(defines.values())
    header.extend(text for k, text in variables.items() if ("variable", k) not in matched)
    if header:
        require(insert is not None, "TVF requires a VERBATIM block")
        prefix = b"\n".join(header)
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
        if parallel or args["hier"]:
            cmd.append("--loopback-netns")
        cmd.append("--")
    turbo = ["-turbo", str(args["threads"])] if parallel else []
    hcell = ["-hcell", "./_input/hcell"] if "hcell" in inputs else []
    hier = ["-hier"] if args["hier"] else []
    return [("lvs", cmd + ["-lvs"] + hier + turbo + hcell + [DECK])]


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
    report = scratch / "lvs.rep"
    require(regular(report), "missing lvs.rep")
    status = None
    with report.open("rb") as f:
        remaining = 0
        for line in f:
            header = re.search(br"OVERALL\s+COMPARISON\s+RESULTS", line, re.I)
            if header:
                remaining = 24
                line = line[header.end():]
            if remaining:
                remaining -= 1
                match = re.fullmatch(br"[\s#*|:=/\\!.-]*(CORRECT|INCORRECT|NOT\s+COMPARED)"
                                     br"[\s#*|:=/\\!.-]*", line.strip(), re.I)
                if match:
                    status = "_".join(match[1].decode("ascii").lower().split())
                    break
    require(status and (code == 0 or status == "not_compared" and code == 4),
            "Calibre failed or invalid lvs.rep")
    summary["status"] = status
    outputs["report"] = report.name
    for key, name in (("erc_summary", "erc.sum"), ("erc_rdb", "erc.db")):
        if regular(scratch / name):
            outputs[key] = name
    return "pass" if status == "correct" else "fail"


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
    key = "CALIBRE_ALLOW_SVRF_OVERRIDES"
    enabled = os.environ.get(key, defaults.get(key, "true")).lower() == "true"
    pdks = {}
    with open(path, encoding="utf-8") as f:
        sites = json.load(f)
    for name, site in sites.items():
        section = site.get("lvs") or {}
        rules = section.get("rules")
        if not rules:
            continue
        require(isinstance(rules, dict) and all(re.fullmatch(r"[A-Za-z0-9_.-]{1,128}", key)
                                                 for key in [name, *rules]), "invalid catalog")
        entry = {"rules": sorted(rules)}
        disabled = sorted(k for k, rule in rules.items() if not override_policy(rule, True))
        if disabled:
            entry["svrf_overrides_disabled_rules"] = disabled
        if not enabled:
            allowed = sorted(k for k, rule in rules.items() if override_policy(rule, False))
            if allowed:
                entry["svrf_overrides_enabled_rules"] = allowed
        default = section.get("default_rule")
        if default:
            require(default in rules, "invalid default_rule")
            entry["default_rule"] = default
        pdks[name] = entry
    print(json.dumps(dict(custom_rule_allowed=custom.lower() == "true", svrf_overrides_allowed=enabled,
                          pdks=pdks), sort_keys=True))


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
    env.setdefault("CALIBRE_ALLOW_SVRF_OVERRIDES", os.environ.get("CALIBRE_ALLOW_SVRF_OVERRIDES", "true"))
    rule, dirs, prefixes = select(args, inputs, env)
    summary = {k: v for k, v in args.items() if k not in ("defines", "variables", "svrf_overrides")}
    summary.update(calibre_version=None, pdk=args.get("pdk"), rule=args.get("rule"),
                   window=args.get("window"), svrf_overridden=overridden(args))
    outputs = {"log": str(LOG)}
    scratch = workdir(env.get("CALIBRE_WORK_ROOT"), dirs)
    try:
        private = log_pattern([scratch] + dirs + [env["CALIBRE_BIN"], env["CALIBRE_PDKS_FILE"]], prefixes)
        layout = stage(args, inputs, rule, scratch)
        deck = rewrite(rule["file"].read_bytes(), declarations(args, layout), "window" in args, args)
        with (scratch / DECK).open("xb") as f:
            f.write(deck)
        del deck
        with LOG.open("ab") as log:
            for name, cmd in commands(args, inputs, rule, dirs, env):
                code = launch(cmd, log, private, summary, name, scratch)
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
        sys.exit("layout.calibre-lvs: " + str(exc))
    except (OSError, ValueError, KeyError, TypeError, AttributeError, OverflowError, RuntimeError, tarfile.TarError):
        # Host-side errors may contain private absolute paths.
        sys.exit("layout.calibre-lvs: invalid configuration, input or tool output")
