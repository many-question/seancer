#!/usr/bin/env python3
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

HERE = Path(__file__).resolve().parent


class Simulation(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.input = self.base / "test.cir"
        self.input.write_text("EXTRA")
        self.model = self.base / "models"
        self.model.mkdir()
        self.extra = self.base / "shared"
        self.extra.mkdir()
        for name in ("devices.lib", "passives.inc"):
            (self.model / name).touch()
        self.pdks = json.loads((HERE / "pdks.example.json").read_text())
        for site in self.pdks.values():
            site["root"] = str(self.base)
        self.site = self.pdks["demo_pdk"]
        self.site["extra_readonly_dirs"] = [str(self.extra)]
        self.config = self.base / "site.json"
        self.env = dict(os.environ, NGSPICE_BIN=str(HERE / "testdata/mock_ngspice.py"),
                        NGSPICE_PDKS_FILE=str(self.config), NGSPICE_LAUNCHER_MODE="sandbox",
                        NGSPICE_OSDI_DIR="/runtime/lib/ngspice")

    def execute(self, args, error=None):
        self.config.write_text(json.dumps(self.pdks))
        self.work = Path(tempfile.mkdtemp(dir=self.base))
        (self.work / "args.json").write_text(json.dumps(args))
        env = dict(self.env, SEANCER_INPUTS=json.dumps(dict(netlist=str(self.input))))
        p = subprocess.run([sys.executable, str(HERE / "run.py")], cwd=self.work, env=env,
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=10)
        self.assertNotIn(str(self.base).encode(), p.stdout)
        if error:
            self.assertNotEqual(p.returncode, 0)
            self.assertIn(error.encode(), p.stdout)
            return
        self.assertEqual(p.returncode, 0, p.stdout[-300:])
        self.argv = json.loads((self.work / "argv.json").read_text())
        self.init = (self.work / ".spiceinit").read_text()
        self.wrapper = (self.work / "seancer_run.cir").read_text()
        self.assertEqual(p.stdout, (self.work / "sim.ngspice.log").read_bytes())
        return json.loads((self.work / "result.json").read_text())

    def test_models_and_archive(self):
        result = self.execute(dict(pdk="demo_pdk", temp=-20, vars={"bias": "2u", "v": 1.2},
                                   threads=4, filetype="ascii"))
        self.assertEqual(self.argv[:5], ["--read-only", str(self.base), "--read-only", str(self.extra), "--"])
        self.assertIn('set sourcepath = ( . ./_input "{}" )'.format(self.model), self.init)
        for line in ("set num_threads=4", "set filetype=ascii", "set ngbehavior=hsa",
                     "osdi /runtime/lib/ngspice/demo.osdi"):
            self.assertIn(line, self.init.splitlines())
        for line in ('.lib "{}/devices.lib" tt'.format(self.model), '.include "{}/passives.inc"'.format(self.model),
                     ".option reltol=0.001", ".param bias=2u", ".param v=1.2", ".option temp=-20"):
            self.assertIn(line, self.wrapper.splitlines())
        s = result["summary"]
        self.assertEqual((s["corner"], s["ngspice_version"], s["errors"], s["warnings"]), ("tt", "47.1", 0, 1))
        self.assertEqual(s["measurements"], {"delay": 2.75e-9, "vmax": -1.25})
        self.assertEqual(s["raw_files"], 3)
        with tarfile.open(self.work / result["outputs"]["raw_archive"]) as archive:
            self.assertEqual(archive.extractfile("raw/ngspice.raw").read(), b"binary data")
            self.assertEqual(archive.extractfile("raw/ngspice-1.raw").read(), b"write output")
        self.assertFalse(list(self.work.glob("*.raw")))
        self.assertFalse((self.work / "raw").exists())
        log = (self.work / "sim.ngspice.log").read_text()
        self.assertIn("[site]", log)
        self.assertNotIn("/srv/legacy/", log)
        self.assertNotIn(str(HERE), log)

    def test_directory_and_archive_entry(self):
        self.input = self.base / "src"
        self.input.mkdir()
        for name in ("top.sp", "tb.cir", "top.cir", "other.net"):
            (self.input / name).write_text("MANY")
        result = self.execute({"raw_mode": "dir"})
        self.assertTrue(self.wrapper.endswith('.include "./_input/top.cir"\n'))
        self.assertEqual(len(result["summary"]["measurements"]), 200)
        self.assertEqual(result["outputs"]["raw_dir"], "raw")
        self.assertTrue((self.work / "raw/ngspice.raw").is_file())
        self.execute({"entry": "other.net", "raw_mode": "none"})
        self.assertFalse((self.work / "raw").exists())
        self.assertIn('"./_input/other.net"', self.wrapper)
        self.input = self.input / "tb.cir"
        self.env["SEANCER_INPUT_REFS"] = json.dumps(dict(netlist=dict(file="bundle.tar", entry="tb.cir")))
        self.execute({})
        self.assertTrue((self.work / "_input/other.net").exists())
        self.assertIn("./_input/tb.cir", self.wrapper)

    def test_no_corner_and_direct(self):
        self.env.update(NGSPICE_LAUNCHER_MODE="direct", NGSPICE_OSDI_DIR="")
        self.execute(dict(pdk="demo_pdk", corner="none", save_raw=False))
        self.assertEqual(self.argv, ["-b", "seancer_run.cir"])
        self.assertIn("osdi demo.osdi", self.init)
        self.assertNotIn(".lib ", self.wrapper)
        self.assertFalse((self.work / "raw").exists())
        del self.site["default_corner"]
        self.execute(dict(pdk="demo_pdk"))
        self.assertNotIn(".lib ", self.wrapper)
        s = self.execute(dict(pdk="demo_variant"))["summary"]
        self.assertEqual((s["variant"], s["corner"]), ("standard", "tt"))

    def test_top_level_measurements(self):
        self.input.write_text("RC low pass filter\n.meas tran peak MAX v(out)\n.end\n")
        result = self.execute(dict(raw_mode="none"))
        self.assertEqual(self.argv, ["--", "-b", "seancer_run.cir"])
        self.assertEqual(result["summary"]["measurements"]["peak"], 0.975)
        self.assertEqual(set(result["outputs"]), {"log"})
        for mode in ("archive", "dir"):
            self.execute(dict(raw_mode=mode))
            self.assertEqual(self.argv, ["--", "-b", "-r", "raw/ngspice.raw", "seancer_run.cir"])

    def test_entry_title(self):
        tail = b'\r\n.include "parts.inc"\r\n.end\n'
        for title in ("RC low pass filter", "  R\u00e9seau RC", " * comment", ".title Example", ""):
            raw = title.encode() + tail
            self.input.write_bytes(raw)
            self.execute({})
            expected = b"* " + raw if title.strip().startswith("R") else raw
            self.assertEqual((self.work / "_input/netlist.cir").read_bytes(), expected)
            self.assertEqual(self.input.read_bytes(), raw)

    def test_catalog(self):
        self.config.write_text(json.dumps(self.pdks))
        raw = subprocess.check_output([sys.executable, str(HERE / "run.py"), "--catalog"], env=self.env)
        self.assertEqual(json.loads(raw)["pdks"], {
            "demo_pdk": {"corners": ["none", "tt"], "default_corner": "tt"},
            "demo_variant": {"default_variant": "standard", "variants": {
                "standard": {"corners": ["tt"], "default_corner": "tt"}}}})

    def test_invalid(self):
        for args, reason in (({"threads": True}, "threads"), ({"threads": 65}, "threads"),
                             ({"variant": "v"}, "require pdk"), ({"pdk": "bad"}, "unknown PDK"),
                             ({"corner": "x", "pdk": "demo_pdk"}, "unknown corner"),
                             ({"temp": float("nan")}, "temp"), ({"vars": {"v": "a\n.end"}}, "value"),
                             ({"vars": {"a=b": 1}}, "name"), ({"exec": "tool"}, "unknown parameter"),
                             ({"save_raw": False, "raw_mode": "dir"}, "conflicting")):
            self.execute(args, reason)
        for key, value, reason in (("include_dirs", ["../x"], "relative path"),
                                   ("osdi", ["../module.osdi"], "OSDI"), ("spinit_lines", ["a\nb"], "spinit"),
                                   ("redact_prefixes", ["relative"], "redact")):
            self.execute_bad_site(key, value, reason)
        for name in ("bad dir", "bad)"):
            (self.base / name).mkdir()
            self.execute_bad_site("include_dirs", [name], "unsafe")
        self.input = self.model
        self.execute(dict(entry="../test.cir"), "relative path")
        (self.input / "bad").symlink_to(self.base)
        self.execute(dict(entry="bad/test.cir"), "symlink")

    def execute_bad_site(self, key, value, reason):
        old, self.site[key] = self.site[key], value
        self.execute(dict(pdk="demo_pdk"), reason)
        self.site[key] = old

    def test_model_escape(self):
        outside = self.base / "outside.inc"
        outside.touch()
        self.site["root"] = str(self.model)
        self.site["include_dirs"] = []
        (self.model / "escaped.inc").symlink_to(outside)
        self.site["corners"]["tt"]["includes"] = [{"file": "escaped.inc"}]
        self.execute(dict(pdk="demo_pdk"), "escapes root")

    def test_tool_failure(self):
        for msg in ("Fatal error", "run simulation(s) aborted", "tran simulation(s) aborted",
                    "ac simulation aborted", "dc simulations aborted", "couldn't be loaded", "BROKEN"):
            self.input.write_text(msg)
            self.execute({}, "simulation failed")
            s = json.loads((self.work / "result.json").read_text())["summary"]
            self.assertTrue(s["exit_code"] or s["errors"])
        for tag in ("LINK", "ROOTLINK"):
            self.input.write_text(tag)
            self.execute({}, "invalid")


if __name__ == "__main__":
    unittest.main()
