#!/usr/bin/env python3
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile
import unittest

import numpy as np

HERE = Path(__file__).resolve().parent


class Waveforms(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name)
        self.raw = self.base / "bundle/raw"
        self.raw.mkdir(parents=True)
        (self.raw / "tran.tran").touch()

    def extract(self, op, live=False, fail=None, state="running", **kwargs):
        self.work = Path(tempfile.mkdtemp(dir=str(self.base)))
        env = dict(os.environ, WAVEFORM_LAUNCHER_MODE="direct", WAVEFORM_BIN=sys.executable,
                   PYTHONPATH=str(HERE / "testdata") + os.pathsep + os.environ.get("PYTHONPATH", ""),
                   SEANCER_INPUTS=json.dumps({} if live else {"raw": str(self.raw.parent)}))
        if live:
            env["SEANCER_LIVE_TASK_RAW"] = str(self.raw)
            env["SEANCER_LIVE_TASK_RAW_STATE"] = state
            kwargs["live_task"] = "tsk_live"
        (self.work / "args.json").write_text(json.dumps(dict(op=op, **kwargs)))
        p = subprocess.run([sys.executable, str(HERE / "run.py")], env=env,
                           cwd=str(self.work), stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        if fail:
            self.assertNotEqual(p.returncode, 0)
            self.assertIn(fail.encode(), p.stdout)
            self.assertFalse(list(self.work.glob("data.*")))
            return
        self.assertEqual(p.returncode, 0, p.stdout)
        return json.loads((self.work / "result.json").read_text())["summary"]

    def test_list_and_summary(self):
        first = self.extract("list", pattern="v*")["analyses"][0]
        self.assertEqual((len(first["signals"]), first["total_signals"], first["truncated"]), (256, 300, True))
        for name, key, expected in [("dcOp", "y_max", 1.5), ("loop", "mag_min", np.sqrt(5)),
                                    ("tran", "y_min", -5), ("ac", "phase_deg_max", 168.69006752598),
                                    ("mc", "y_max", 27)]:
            stats = self.extract("summary", analysis=name, signals=["out"])["statistics"]["out"]
            self.assertAlmostEqual(stats[key], expected)
        self.assertEqual(self.extract("summary", analysis="mc", signals=["out"], iteration=2)
                         ["statistics"]["out"]["y_max"], 18)
        single = self.extract("summary", analysis="scalar-mc", signals=["out"], iteration=3)
        self.assertEqual(single["statistics"]["out"]["y_min"], 9)
        s = self.extract("summary", analysis="tran")
        self.assertTrue(s["truncated"])
        self.assertEqual(len(s["statistics"]), 32)

    def test_slice(self):
        for mode, expected in [("raw", 6), ("uniform", 4), ("envelope", 4)]:
            self.extract("slice", analysis="tran", signals=["out"], mode=mode, points=4)
            with np.load(str(self.work / "data.npz")) as d:
                self.assertEqual(len(d["curve0_x"]), expected)
                if mode == "envelope":
                    self.assertIn(9., d["curve0_y"])
                    self.assertIn(-5., d["curve0_y"])
        self.extract("slice", analysis="ac", signals=["out"], mode="uniform", points=3, x_min=1, x_max=4)
        with np.load(str(self.work / "data.npz")) as d:
            np.testing.assert_allclose(d["curve0_x"], [1., 2.5, 4.])
            self.assertEqual(d["curve0_y"].dtype, np.complex128)
        self.extract("slice", analysis="ac", signals=["out"], format="csv")
        self.assertIn("re,im,mag_db,phase_deg", (self.work / "data.csv").read_text())
        self.extract("slice", analysis="mc", signals=["out"])
        with np.load(str(self.work / "data.npz")) as d:
            self.assertEqual(max(d["curve2_y"]), 27)
        self.extract("slice", analysis="mc", signals=["out"], format="csv", iteration=2)
        self.assertIn("out,2,2.0,18.0", (self.work / "data.csv").read_text())

    def test_live(self):
        items = self.extract("list", live=True)["analyses"]
        self.assertEqual([item["name"] for item in items], ["tran-tran"])
        for op in ("summary", "slice"):
            self.extract(op, live=True, analysis="ac", signals=["out"], fail="only support tran")
            self.assertFalse(self.extract(op, live=True, analysis="tran", signals=["pending"])["ready"])
            self.assertTrue(self.extract(op, live=True, analysis="tran", signals=["out"])["ready"])
        (self.raw / "tran.tran").unlink()
        self.assertFalse(self.extract("list", live=True)["ready"])
        self.raw.rmdir()
        self.assertFalse(self.extract("list", live=True)["ready"])

    def test_completed_live_target(self):
        self.extract("summary", live=True, state="succeeded", analysis="ac", fail="only support tran")
        self.extract("summary", live=True, state="succeeded", analysis="tran", signals=["pending"],
                     fail="no signal data")
        (self.raw / "tran.tran").unlink()
        self.extract("list", live=True, state="succeeded", fail="invalid waveform database")
        self.raw.rmdir()
        self.extract("list", live=True, state="succeeded", fail="raw_archive")

    def test_sampling_with_gaps(self):
        for name in ("gaps", "complex_gaps"):
            self.extract("slice", analysis="tran", signals=[name], points=4)
            with np.load(str(self.work / "data.npz")) as data:
                np.testing.assert_array_equal(data["curve0_x"], [1, 2, 3])
        for name in ("nan_x", "inf_x", "flat_x", "mixed_x"):
            self.extract("slice", analysis="tran", signals=[name], mode="uniform", fail="uniform sampling")

    def test_empty_and_non_numeric(self):
        for op in ("slice", "summary"):
            args = dict(analysis="tran", signals=["empty"])
            self.assertFalse(self.extract(op, live=True, **args)["ready"])
            self.extract(op, **args, fail="no signal data")
            self.extract(op, analysis="tran", signals=["info"], fail="non-numeric signal: info")
        (self.raw / "tran.tran").write_bytes(b"header")
        for op in ("slice", "summary"):
            args = dict(analysis="tran", signals=["out"])
            self.assertFalse(self.extract(op, live=True, **args)["ready"])
            self.extract(op, live=True, state="succeeded", **args, fail="no signals available")

    def test_summary_html_escaping(self):
        # Each four-character token takes 19 bytes after Go HTML escaping.
        (self.raw / "tran.tran").write_bytes(b"bus")
        self.assertTrue(self.extract("list", live=True)["ready"])
        (self.raw / "tran.tran").write_bytes(b"large_bus")
        self.extract("list", live=True, fail="summary too large")

    def test_invalid(self):
        self.extract("fft", fail="invalid op")
        self.extract("list", live_task="tsk_bad", fail="exactly one")
        self.extract("summary", analysis="dc", fail="dc-sweep, dcOp-dc")
        self.extract("summary", analysis="mc", iteration=9, fail="iteration")
        self.extract("slice", fail="analysis")
        self.extract("slice", analysis="ac", fail="signals")
        self.extract("list", x_min=2, x_max=1, fail="range")
        self.extract("list", max_output_mb=51, fail="max_output_mb")
        for fmt in ("csv", "npz"):
            self.extract("slice", analysis="ac", signals=["out"], format=fmt,
                         max_output_mb=.00001, fail="exceeds")


if __name__ == "__main__":
    unittest.main()
