#!/usr/bin/env python3
"""Trusted SRR reader executed by cdspython with a read-only database."""
import csv
import fnmatch
import json
from pathlib import Path
import sys

from cdspythonsrr.core import pysrr


class NotReady(Exception):
    pass


LIMIT_ERROR = "slice exceeds max_output_mb, use envelope/uniform or narrow x_min and x_max"


def unavailable(spec, message):
    if spec["live_wait"]:
        raise NotReady
    raise ValueError(message)


def select(db, spec):
    names = sorted(db.dataSetNameList())
    if spec["op"] == "list":
        items = []
        remaining = 256
        for name in names:
            ds = db.getDataSet(name)
            kind = ds.getAnalysisType()
            if spec["live"] and kind != "tran":
                continue
            available = ds.getSignalNameList()
            if spec["live"] and not available:
                unavailable(spec, "no transient signals")
            signals = fnmatch.filter(available, spec.get("pattern", "*"))
            shown = signals[:remaining]
            remaining -= len(shown)
            items.append(dict(name=name, type=kind, signals=shown, total_signals=len(signals),
                              truncated=len(shown) < len(signals)))
        if spec["live"] and not items:
            unavailable(spec, "no transient analysis")
        return {"analyses": items}
    name = spec["analysis"]
    if name not in names:
        matches = [n for n in names if n.startswith(name)]
        if len(matches) != 1:
            if not matches and spec["live"] and name.startswith("tran"):
                unavailable(spec, "no matching transient analysis")
            raise ValueError("select one analysis: " + ", ".join(matches or names))
        name = matches[0]
    ds = db.getDataSet(name)
    if spec["live"] and ds.getAnalysisType() != "tran":
        raise ValueError("live reads only support tran")
    available = ds.getSignalNameList()
    if not available:
        unavailable(spec, "no signals available")
    signals = spec.get("signals", available[:32])
    if any(s not in available for s in signals):
        raise ValueError("unknown signal")
    return dict(analysis=name, signals=signals, truncated="signals" not in spec and len(available) > 32)


def curves(ds, name, spec):
    value = ds.evalSignal(name).getValue()
    if value is None or (isinstance(value, list) and not value):
        unavailable(spec, "no signal data")
    values = value if isinstance(value, list) else [value]
    index = spec.get("iteration")
    # Scalar Monte Carlo sweeps use a single iteration axis instead of a list.
    if (index and isinstance(value, dict) and str(value.get("xname", "")).lower() == "iteration"):
        if index > len(value["x"]):
            raise ValueError("iteration out of range")
        value = dict(value, x=value["x"][index-1:index], y=value["y"][index-1:index])
        values = [value]
        index = None
    if index and index > len(values):
        raise ValueError("iteration out of range")
    if len(values) > 1 and not index and spec["op"] == "slice" and spec["format"] == "csv":
        raise ValueError("select an iteration or export multiple curves to npz")
    for i, item in enumerate(values, 1):
        if index and i != index:
            continue
        if isinstance(item, dict):
            x = np.asarray(item["x"], dtype=float)
            y = np.asarray(item["y"])
            meta = {k: str(item[k]) for k in ("xname", "yname", "xunit", "yunit", "valuetype") if k in item}
        else:
            x, y, meta = np.array([0.]), np.array([item]), {"scalar": True}
        if not np.issubdtype(y.dtype, np.number):
            raise ValueError("non-numeric signal: " + name)
        if x.ndim != 1 or y.shape != x.shape:
            raise ValueError("expected scalar or one-dimensional curve")
        if "x_min" in spec or "x_max" in spec:
            keep = (x >= spec.get("x_min", -np.inf)) & (x <= spec.get("x_max", np.inf))
            x, y = x[keep], y[keep]
        if not x.size:
            unavailable(spec, "no points in range")
        yield spec.get("iteration", i), x, y, meta


def db_phase(y):
    with np.errstate(divide="ignore"):
        return 20 * np.log10(np.abs(y)), np.angle(y, deg=True)


def summarize(rows):
    out = dict(iterations=0, points=0)
    for _, x, y, meta in rows:
        out.update(meta)
        out["iterations"] += 1
        out["points"] += len(x)
        fields = {"x": x}
        if np.iscomplexobj(y):
            fields["mag"] = np.abs(y)
            fields["mag_db"], fields["phase_deg"] = db_phase(y)
        else:
            fields["y"] = y
        for key, values in fields.items():
            finite = values[np.isfinite(values)]
            if finite.size:
                low, high = key + "_min", key + "_max"
                out[low] = min(out.get(low, np.inf), float(finite.min()))
                out[high] = max(out.get(high, -np.inf), float(finite.max()))
    return out


def sample(x, y, mode, points):
    if mode == "raw":
        return x, y
    if mode == "uniform":
        if len(x) < 2 or not np.all(np.isfinite(x)):
            raise ValueError("uniform sampling requires a finite non-degenerate axis")
        if x[0] > x[-1]:
            x, y = x[::-1], y[::-1]
        if np.any(np.diff(x) <= 0):
            raise ValueError("uniform sampling requires a strictly monotone axis")
        grid = np.linspace(x[0], x[-1], points)
        return grid, np.interp(grid, x, y)
    if len(x) <= points:
        return x, y
    # Keep extrema in acquisition order. Complex envelopes use magnitude.
    level = np.abs(y) if np.iscomplexobj(y) else y
    indices = []
    edges = np.linspace(0, len(x), points // 2 + 1, dtype=int)
    for a, b in zip(edges, edges[1:]):
        part = level[a:b]
        finite = np.flatnonzero(np.isfinite(part))
        if not finite.size:
            indices.append(a)
            continue
        valid = part[finite]
        indices.extend(sorted({a + finite[valid.argmin()], a + finite[valid.argmax()]}))
    return x[indices], y[indices]


def export(ds, signals, spec, path):
    arrays = {}
    size = count = 0
    with path.open("wb" if spec["format"] == "npz" else "w") as f:
        if spec["format"] == "csv":
            writer = csv.writer(f)
            writer.writerow(["signal", "iteration", "x", "value", "re", "im", "mag_db", "phase_deg"])
        for name in signals:
            for iteration, x, y, meta in curves(ds, name, spec):
                if not meta.get("scalar"):
                    x, y = sample(x, y, spec["mode"], spec["points"])
                if spec["format"] == "npz":
                    size += x.nbytes + y.nbytes
                    if size > spec["limit"]:
                        raise ValueError(LIMIT_ERROR)
                    prefix = "curve{}_".format(count)
                    arrays[prefix + "x"] = x
                    arrays[prefix + "y"] = y
                    arrays[prefix + "meta"] = json.dumps(dict(meta, signal=name, iteration=iteration))
                else:
                    if np.iscomplexobj(y):
                        db, phase = db_phase(y)
                        rows = ((a, "", b.real, b.imag, d, p) for a, b, d, p in zip(x, y, db, phase))
                    else:
                        rows = ((a, b, "", "", "", "") for a, b in zip(x, y))
                    for row in rows:
                        writer.writerow((name, iteration) + row)
                        if f.tell() > spec["limit"]:
                            raise ValueError(LIMIT_ERROR)
                count += 1
        if not count:
            raise ValueError("no curves to export")
        if spec["format"] == "npz":
            np.savez(f, **arrays)
        if f.tell() > spec["limit"]:
            raise ValueError(LIMIT_ERROR)
    return count


def main(raw, spec):
    path = Path("data." + spec["format"])
    outputs = {"log": "post.waveform.log"}
    try:
        db = pysrr.srrDataBase(raw)
        if not db.isValid():
            unavailable(spec, "invalid waveform database")
        result = select(db, spec)
        result.update(live=spec["live"], ready=True)
        if spec["op"] != "list":
            ds = db.getDataSet(result["analysis"])
            if spec["op"] == "summary":
                result["statistics"] = {s: summarize(curves(ds, s, spec)) for s in result["signals"]}
            else:
                result["curves"] = export(ds, result["signals"], spec, path)
                outputs["data"] = str(path)
    except NotReady:
        result = dict(live=True, ready=False, message="Waiting for transient data to flush")
    finally:
        if "data" not in outputs and path.exists():
            path.unlink()
    # Go encoding/json expands each HTML-sensitive ASCII character to six bytes.
    encoded = json.dumps(result, allow_nan=False, separators=(",", ":"))
    if len(encoded) + 5 * sum(encoded.count(c) for c in "<>&") > 65536:
        if "data" in outputs:
            path.unlink()
        raise ValueError("summary too large, narrow the signal selection")
    Path("result.json").write_text(json.dumps(dict(verdict="none", outputs=outputs, summary=result)))


if __name__ == "__main__":
    try:
        request = json.loads(Path(sys.argv[2]).read_text())
        if request["op"] != "list":
            import numpy as np
        main(sys.argv[1], request)
    except ValueError as exc:
        sys.exit("post.waveform: {}".format(exc))
