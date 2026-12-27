"""Read-only remote probes. Sent on stdin, no remote installation."""
import hashlib
import json
import os
from pathlib import Path
import re
import sqlite3
import subprocess
import sys

action, unit, scope, binary, config, data, adapter, catalog, base, spectre = sys.argv[1:]


def db_path():
    try:
        import tomllib
    except ImportError:
        # Older Python: accept conventional quoted paths in the [server] table.
        server = {}
        inside = False
        for line in Path(config).read_text(encoding="utf-8").splitlines():
            if line.lstrip().startswith("["):
                inside = line.split("#", 1)[0].strip() == "[server]"
            elif inside and re.match(r"\s*db_path\s*=", line):
                value = re.fullmatch(r"""\s*db_path\s*=\s*("[^"]*"|'[^']*')\s*(?:#.*)?""", line)
                if not value:
                    raise ValueError("unsupported db_path")
                text = value.group(1)
                server["db_path"] = json.loads(text) if text.startswith('"') else text[1:-1]
    else:
        with open(config, "rb") as f:
            server = tomllib.load(f)["server"]
    return Path(server.get("db_path") or Path(data) / "db/seancer.sqlite3")


def users():
    db = sqlite3.connect(db_path().as_uri() + "?mode=ro", uri=True)
    # Older SQLite can read STRICT tables in compatibility mode. Keep both
    # the file handle and SQL statements read-only, including on this path.
    db.execute("PRAGMA query_only=ON")
    if sqlite3.sqlite_version_info < (3, 37):
        db.execute("PRAGMA writable_schema=ON")
    db.row_factory = sqlite3.Row
    columns = {row[1] for row in db.execute("PRAGMA table_info(users)")}
    limits = ", ".join("u." + col if col in columns else "NULL AS " + col
                       for col in ("max_cpu", "max_memory_mb"))
    rows = db.execute(f"""
        SELECT {limits}, u.username, u.disabled, u.quota_bytes, u.created_at,
               count(k.key_id) AS active_keys
        FROM users u LEFT JOIN api_keys k ON u.user_id=k.user_id AND k.revoked_at IS NULL
        GROUP BY u.user_id ORDER BY u.username""")
    return [dict(row, disabled=bool(row["disabled"])) for row in rows]


def pdks(details):
    if not catalog:
        return []
    with open(catalog, encoding="utf-8") as f:
        models = json.load(f)
    result = []
    for name, model in sorted(models.items()):
        groups = model.get("variants") or {"": model}
        corners = {v: sorted(group["corners"]) for v, group in groups.items()}
        item = dict(name=name, variant_count=len(model.get("variants", {})),
                    corner_count=sum(map(len, corners.values())))
        if details:
            root = Path(model["root"])
            if not root.is_absolute():
                raise ValueError("invalid model root")
            root = root.resolve()
            if base and root != Path(base).resolve() and Path(base).resolve() not in root.parents:
                raise ValueError("outside configured model tree")
            item.update(corners=corners, exists=root.is_dir())
            if item["exists"]:
                count = 0
                writable = os.access(str(root), os.W_OK)
                def failed(err):
                    raise err
                for directory, dirs, files in os.walk(str(root), onerror=failed):
                    for entry in dirs + files:
                        p = os.path.join(directory, entry)
                        if not os.path.islink(p):
                            writable |= os.access(p, os.W_OK)
                            count += int(os.path.isfile(p))
                item.update(file_count=count, read_only=not writable)
        result.append(item)
    return result


def sha(file):
    digest = hashlib.sha256()
    with open(file, "rb") as f:
        for chunk in iter(lambda: f.read(1024 * 1024), b""):
            digest.update(chunk)
    return digest.hexdigest()


def output(*args):
    return subprocess.check_output(args, stdin=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                   universal_newlines=True, timeout=20).strip()


def status():
    result = {}
    problems = []
    def probe(key, fn):
        try:
            result[key] = fn()
        except (OSError, subprocess.SubprocessError, ValueError, KeyError, TypeError):
            problems.append(key)

    def systemd():
        cmd = ["systemctl"]
        if scope == "user":
            cmd.append("--user")
            os.environ.setdefault("XDG_RUNTIME_DIR", "/run/user/" + str(os.getuid()))
        cmd.extend(["show", unit])
        for field in ("ActiveState", "SubState", "UnitFileState", "MainPID", "NRestarts"):
            cmd.extend(["-p", field])
        raw = output(*cmd)
        fields = dict(line.split("=", 1) for line in raw.splitlines() if "=" in line)
        return dict(active_state=fields["ActiveState"], sub_state=fields["SubState"],
                    enabled=fields.get("UnitFileState", ""), main_pid=int(fields["MainPID"]),
                    n_restarts=int(fields.get("NRestarts", 0)))

    def disk():
        sizes = output("df", "-PB1", data).splitlines()[-1].split()
        return dict(total_bytes=int(sizes[1]), used_bytes=int(sizes[2]), available_bytes=int(sizes[3]),
                    filesystem=output("findmnt", "-n", "-o", "FSTYPE", "-T", data))

    probe("systemd", systemd)
    probe("version", lambda: output(binary, "--version"))
    probe("sha256", lambda: sha(binary))
    probe("admin", lambda: output(binary, "admin", "--config", config, "status"))
    probe("disk", disk)
    probe("pdks", lambda: pdks(False))
    if spectre:
        result["spectre_executable"] = os.path.isfile(spectre) and os.access(spectre, os.X_OK)
    if adapter:
        probe("adapter_sha256", lambda: sha(Path(adapter) / "run.py"))
    result["unavailable"] = problems
    return result


if action == "users":
    print(json.dumps(users()))
elif action == "pdks":
    print(json.dumps(pdks(True)))
else:
    print(json.dumps(status()))
