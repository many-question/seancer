import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest

HERE = Path(__file__).resolve().parent


class AdapterTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name)
        self.src = self.base / "test.scs"
        self.src.write_text("// standalone")
        self.catalog = json.loads((HERE / "pdks.example.json").read_text())
        for key, model in self.catalog.items():
            root = self.base / key
            (root / "models").mkdir(parents=True)
            for name in ["models/core.scs", "models/common.scs", "standard.scs", "high.scs"]:
                (root / name).write_text("// placeholder")
            model["root"] = str(root)
        self.config = self.base / "pdks.json"
        self.config.write_text(json.dumps(self.catalog))

    def launch(self, args, source=None):
        self.work = Path(tempfile.mkdtemp(dir=str(self.base)))
        (self.work / "args.json").write_text(json.dumps(args))
        env = dict(SEANCER_INPUTS=json.dumps({"netlist": str(source or self.src)}),
                   SPECTRE_BIN=str(HERE / "testdata/mock_spectre.py"),
                   SPECTRE_PDKS_FILE=str(self.config))
        return subprocess.Popen([sys.executable, str(HERE / "run.py")], env=env,
                                cwd=str(self.work), stdout=subprocess.PIPE, stderr=subprocess.STDOUT)

    def simulate(self, *args, **kwargs):
        proc = self.launch(*args, **kwargs)
        out = proc.communicate(timeout=10)[0]
        self.assertEqual(proc.returncode, 0, out)
        self.argv = json.loads((self.work / "argv.json").read_text())
        self.assertIn("-I_input", self.argv)
        self.assertNotIn("-I", self.argv)
        self.wrapper = (self.work / "seancer_run.scs").read_text().splitlines()
        return json.loads((self.work / "result.json").read_text())

    def reject(self, args, expected, **kwargs):
        proc = self.launch(args, **kwargs)
        out = proc.communicate(timeout=10)[0].decode()
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(expected, out)
        self.assertFalse((self.work / "argv.json").exists())

    def test_mock_rejects_split_include(self):
        proc = subprocess.run([sys.executable, str(HERE / "testdata/mock_spectre.py"),
                               "seancer_run.scs", "-log", "-I", "_input"],
                              cwd=str(self.base), stderr=subprocess.PIPE)
        self.assertEqual(proc.returncode, 2)
        self.assertIn(b"SPECTRE-132", proc.stderr)

    def test_flat(self):
        result = self.simulate(dict(pdk="example28", engine="aps", threads=3, temp=-40,
                                    vars={"voltage": 1.2, "width": "1.5u"},
                                    errpreset="conservative", format="psfascii"))
        root = self.base / "example28"
        self.assertEqual(self.argv, ["seancer_run.scs", "-log", "-format", "psfascii", "-raw", "raw",
                                     "-I_input", "-I" + str(root / "models"), "+aps=conservative", "+mt=3"])
        self.assertEqual(self.wrapper, [
            "// Seancer Spectre wrapper", "simulator lang=spectre",
            'include "{}/models/core.scs" section=tt'.format(root),
            'include "{}/models/common.scs"'.format(root),
            "site_options options redefinedparams=ignore", "parameters voltage=1.2",
            "parameters width=1.5u", "seancer_temp options temp=-40", 'include "./_input/netlist.scs"'])
        s = result["summary"]
        self.assertNotIn(str(root), json.dumps(s))
        self.assertEqual((s["errors"], s["warnings"], s["analyses"], s["raw_files"]), (0, 2, ["tran"], 2))
        self.assertEqual((s["corner"], s["variant"], s["spectre_version"]), ("tt", None, "26.1.0.427"))
        with tarfile.open(str(self.work / result["outputs"]["raw_archive"])) as tar:
            self.assertEqual(tar.extractfile("raw/tran.tran").read(), b"wave")
            self.assertEqual(tar.extractfile("raw/nested/index").read(), b"info")

    def test_variants(self):
        s = self.simulate(dict(pdk="example180", engine="spectrex", threads=2))["summary"]
        self.assertEqual((s["variant"], s["corner"], s["preset"]), ("standard", "tt", "cx"))
        self.assertIn("+preset=cx", self.argv)
        self.assertIn("+mt=2", self.argv)
        s = self.simulate(dict(pdk="example180", variant="high", engine="spectrex",
                               preset="mx", format="nutascii"))["summary"]
        self.assertEqual((s["corner"], s["raw_files"]), ("ss", 1))
        self.assertIn('high.scs" section=ss', self.wrapper[2])
        self.assertEqual(self.argv[0], "seancer_run.scs")
        self.assertIn("+preset=mx", self.argv)
        self.simulate(dict(pdk="example180", variant="high", corner="ff", engine="aps"))
        self.assertIn('high.scs" section=ff', self.wrapper[2])
        self.assertIn("+aps", self.argv)

    def test_bundle(self):
        self.config.unlink()
        src = self.base / "bundle"
        (src / "tb").mkdir(parents=True)
        (src / "models").mkdir()
        (src / "models/cell.scs").write_text("// bundled")
        (src / "tb/demo.scs").write_text('include "../models/cell.scs"')
        self.simulate({"entry": "tb/demo.scs"}, src)
        self.assertEqual(self.wrapper[-1], 'include "./_input/tb/demo.scs"')
        (src / "main.sp").write_text("* spice")
        result = self.simulate(dict(save_raw=False, errpreset="moderate"), src)
        self.assertEqual(result["outputs"], {"log": "sim.spectre.log"})
        self.assertFalse((self.work / "raw").exists())
        self.assertEqual(self.argv[0], "seancer_run.scs")
        self.assertEqual(self.argv[-2:], ["+paramdefault", "seancer_defaults.txt"])
        self.assertEqual((self.work / "seancer_defaults.txt").read_text(), "tran errpreset moderate\n")
        (src / "top.scs").touch()
        self.simulate({}, src)
        self.assertEqual(self.wrapper[-1], 'include "./_input/top.scs"')
        (src / "tb.scs").touch()
        self.reject({}, "set entry", source=src)
        for entry in ["../test.scs", "/etc/hosts", 'bad"\nfile', "missing.scs"]:
            self.reject({"entry": entry}, "sim.spectre:", source=src)
        (src / "escape").symlink_to(self.src)
        self.reject({"entry": "top.scs"}, "symlink", source=src)

    def test_invalid(self):
        for args, msg in [
            ({"pdk": "unknown"}, "unknown PDK"), ({"corner": "tt"}, "require pdk"),
            ({"variant": "high"}, "require pdk"), ({"pdk": "example28", "corner": "bad"}, "corner"),
            ({"pdk": "example180", "variant": "bad"}, "variant"),
            ({"threads": 2}, "classic"), ({"threads": True}, "integer"),
            ({"engine": "aps", "threads": 65}, "integer"), ({"preset": "mx"}, "spectrex"),
            ({"engine": "spectrex", "errpreset": "liberal"}, "Spectre X"),
            ({"format": "-h"}, "format"), ({"extra": 1}, "unknown"),
            ({"temp": True}, "temp"), ({"vars": {"bad;key": 1}}, "variable name")
        ]:
            with self.subTest(args=args):
                self.reject(args, msg)
        for value in ['a"', "1\ninclude", "1;end", "x y", True, {"x": 1}]:
            self.reject({"vars": {"safe": value}}, "variable value")
        pdk = self.catalog["example28"]
        root = Path(pdk["root"])
        (root / "escape").symlink_to(self.src)
        for name in ["../test.scs", str(self.src), "escape"]:
            pdk["corners"]["tt"]["includes"][0]["file"] = name
            self.config.write_text(json.dumps(self.catalog))
            self.reject({"pdk": "example28"}, "path")
        pdk["root"] = "relative"
        self.config.write_text(json.dumps(self.catalog))
        self.reject({"pdk": "example28"}, "absolute directory")

    def test_live_and_failure(self):
        self.src.write_text("// wait-for-test")
        proc = self.launch({})
        self.assertIn(b"Version", proc.stdout.readline())
        self.assertIsNone(proc.poll())
        (self.work / "continue").touch()
        self.assertIn(b"warnings", proc.communicate(timeout=10)[0])
        self.assertEqual(proc.returncode, 0)
        self.src.write_text("// sim-error")
        proc = self.launch({})
        out = proc.communicate(timeout=10)[0]
        self.assertNotEqual(proc.returncode, 0)
        self.assertIn(b"status 7", out)
        s = json.loads((self.work / "result.json").read_text())["summary"]
        self.assertEqual((s["exit_code"], s["errors"]), (7, 1))


if __name__ == "__main__":
    unittest.main()
