import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
import tempfile
import unittest
from unittest import mock

HERE = Path(__file__).resolve().parent


class AdapterTest(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.base = Path(temp.name)
        self.src = self.base / "test.scs"
        self.src.write_text("// standalone")
        self.catalog = json.loads((HERE / "pdks.example.json").read_text())
        self.shared = self.base / "shared"
        self.shared.mkdir()
        for key, model in self.catalog.items():
            root = self.base / key
            (root / "models").mkdir(parents=True)
            for name in ["models/core.scs", "models/common.scs", "standard.scs", "high.scs"]:
                (root / name).write_text("// placeholder")
            model["root"] = str(root)
        self.catalog["example28"]["extra_readonly_dirs"] = [str(self.shared)]
        self.config = self.base / "pdks.json"
        self.config.write_text(json.dumps(self.catalog))

    def launch(self, args, source=None, mode="sandbox", checkpoint=None):
        self.work = Path(tempfile.mkdtemp(dir=str(self.base)))
        (self.work / "args.json").write_text(json.dumps(args))
        env = dict(SEANCER_INPUTS=json.dumps({"netlist": str(source or self.src)}),
                   SPECTRE_BIN=str(HERE / "testdata/mock_spectre.py"),
                   SPECTRE_PDKS_FILE=str(self.config), SPECTRE_LAUNCHER_MODE=mode)
        if checkpoint:
            env["SEANCER_INPUTS"] = json.dumps(dict(netlist=str(self.src), checkpoint=str(checkpoint)))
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
                               "--", "seancer_run.scs", "-log", "-I", "_input"],
                              cwd=str(self.base), stderr=subprocess.PIPE)
        self.assertEqual(proc.returncode, 2)
        self.assertIn(b"SPECTRE-132", proc.stderr)

    def test_catalog(self):
        raw = subprocess.check_output([sys.executable, str(HERE / "run.py"), "--catalog"],
                                      cwd=str(self.base), env={"SPECTRE_PDKS_FILE": str(self.config)})
        self.assertEqual(json.loads(raw), {"pdks": {
            "example28": {"corners": ["ff", "ss", "tt"], "default_corner": "tt"},
            "example180": {"default_variant": "standard", "variants": {
                "high": {"corners": ["ff", "ss"], "default_corner": "ss"},
                "standard": {"corners": ["tt"], "default_corner": "tt"}}}}})

    def test_solver_options(self):
        for engine, flag in (("aps", "+aps"), ("aps++", "++aps")):
            self.simulate(dict(engine=engine))
            self.assertIn(flag, self.argv)
            for mode in ("default", "hpa", "upa", "legacy", "legacy_rf"):
                args = dict(engine=engine, errpreset="moderate", postlayout=mode,
                            threads=4, rcnet_fmax=12.0)
                summary = self.simulate(args)["summary"]
                self.assertEqual(self.argv[-4:], [flag + "=moderate",
                    "+postlayout" if mode == "default" else "+postlayout=" + mode,
                    "+rcnet_fmax=12", "+mt=4"])
                for key, value in args.items():
                    self.assertEqual(summary[key], value)
        for preset in ("cx", "ax", "mx", "lx", "vx"):
            s = self.simulate(dict(engine="spectrex", postlpreset=preset))["summary"]
            self.assertIn("+postlpreset=" + preset, self.argv)
            self.assertEqual(s["postlpreset"], preset)
        for engine in ("classic", "aps", "aps++"):
            self.reject(dict(engine=engine, postlpreset="cx"), "spectrex")
            self.reject(dict(engine=engine, preset="cx"), "spectrex")
        for engine in ("classic", "spectrex"):
            self.reject(dict(engine=engine, postlayout="hpa"), "postlayout")
        self.reject(dict(engine="aps", rcnet_fmax=1), "postlayout")
        self.reject(dict(engine="aps", postlayout="bad"), "postlayout")
        self.reject(dict(engine="spectrex", postlpreset="bad"), "postlpreset")
        for bad in (0, -1, True, "1", float("inf"), float("nan")):
            self.reject(dict(engine="aps++", postlayout="upa", rcnet_fmax=bad), "rcnet_fmax")

    def test_bad_catalog(self):
        for site in ({"corners": {}}, {"corners": ["tt"]}, {"variants": {}}, {"variants": ["v"]},
                     {"corners": {"tt": {}}, "default_corner": "bad"},
                     {"corners": {"tt": {}}, "default_corner": False},
                     {"corners": {"tt": {}}, "default_corner": ""},
                     {"variants": {"v": {"corners": {"tt": {}}}}, "default_variant": False},
                     {"variants": {"v": {"corners": {"tt": {}}}}, "default_variant": ""},
                     {"variants": {"v": {"corners": {"tt": {}}}}, "default_variant": "bad"},
                     {"variants": {"v": {"corners": {"tt": {}}}}, "default_corner": "bad"}):
            self.config.write_text(json.dumps({"demo": site}))
            p = subprocess.run([sys.executable, str(HERE / "run.py"), "--catalog"],
                               env=dict(os.environ, SPECTRE_PDKS_FILE=str(self.config)),
                               stdout=subprocess.PIPE, stderr=subprocess.PIPE)
            self.assertNotEqual(p.returncode, 0)

    def test_private_log(self):
        site = self.catalog["example28"]
        for bad in ([], [""], ["relative"], ["/secret\n"], [1], "/root"):
            site["redact_prefixes"] = bad
            self.config.write_text(json.dumps(self.catalog))
            self.reject(dict(pdk="example28"), "redact_prefixes")
        site["redact_prefixes"] = ["/legacy/"]
        self.config.write_text(json.dumps(self.catalog))
        self.src.write_text("// print-paths exit=139")
        p = self.launch(dict(pdk="example28"))
        output = p.communicate(timeout=10)[0]
        self.assertEqual(p.returncode, 0)
        log = (self.work / "sim.spectre.log").read_bytes()
        self.assertTrue(log.startswith(output))
        self.assertIn(b"relative/legacy/file -I[site]", log)
        self.assertEqual(log.count(b"[site]"), 6)
        self.assertIn(b"Current working directory: [site]", log)
        self.assertIn(b"Reading file: [site]", log)
        self.assertIn(b"[site] /opt/tool ./local.scs", log)
        for word in (str(self.base).encode(), str(self.work).encode(), b"seancer_run.scs", b"private.scs", b" /legacy", b"hidden"):
            self.assertNotIn(word, log)
        s = json.loads((self.work / "result.json").read_text())["summary"]
        self.assertTrue(s["teardown_sigsegv"])
        self.assertEqual((s["errors"], s["warnings"], s["analyses"]), (0, 2, ["tran"]))

    def test_flat(self):
        result = self.simulate(dict(pdk="example28", engine="aps", threads=3, temp=-40,
                                    vars={"voltage": 1.2, "width": "1.5u"},
                                    errpreset="conservative", format="psfascii"))
        root = self.base / "example28"
        self.assertEqual(self.argv[:6], ["--read-only", str(root), "--read-only",
                                         str(self.shared), "--", "seancer_run.scs"])
        self.assertEqual(self.argv[6:], ["-log", "-format", "psfascii", "-raw", "raw",
                                         "-I_input", "-I" + str(root / "models"), "+aps=conservative", "+mt=3"])
        self.assertEqual(self.wrapper, [
            "// Seancer Spectre wrapper", "simulator lang=spectre",
            'include "{}/models/core.scs" section=tt'.format(root),
            'include "{}/models/common.scs"'.format(root),
            "site_options options redefinedparams=ignore", "parameters voltage=1.2",
            "parameters width=1.5u", "seancer_temp options temp=-40", 'include "./_input/netlist.scs"'])
        s = result["summary"]
        self.assertNotIn(str(root), json.dumps(s))
        self.assertEqual((s["errors"], s["warnings"], s["analyses"], s["raw_files"]), (0, 2, ["tran"], 3))
        self.assertEqual((s["corner"], s["variant"], s["spectre_version"]), ("tt", None, "26.1.0.427"))
        with tarfile.open(str(self.work / result["outputs"]["raw_archive"])) as tar:
            self.assertIn(b"analysisInst", tar.extractfile("raw/logFile").read())
            for name in ("raw/tran.tran", "raw/nested/dc sweep.dc"):
                self.assertEqual(tar.extractfile(name).read(), b"HEADER\nVALUE\n0.0 1.0\nEND\n")

    def test_variants(self):
        s = self.simulate(dict(pdk="example180", engine="spectrex", threads=2))["summary"]
        self.assertEqual((s["variant"], s["corner"], s["preset"]), ("standard", "tt", "cx"))
        self.assertIn("+preset=cx", self.argv)
        self.assertIn("+mt=2", self.argv)
        s = self.simulate(dict(pdk="example180", variant="high", engine="spectrex",
                               preset="mx", format="nutascii"), mode="direct")["summary"]
        self.assertEqual((s["corner"], s["raw_files"]), ("ss", 1))
        self.assertIn('high.scs" section=ss', self.wrapper[2])
        self.assertEqual(self.argv[0], "seancer_run.scs")
        self.assertNotIn("--", self.argv)
        self.assertNotIn("--read-only", self.argv)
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
        self.assertEqual(self.wrapper[-2:], ["simulator lang=spice", '.include "./_input/main.sp"'])
        self.assertEqual(result["outputs"], {"log": "sim.spectre.log"})
        self.assertFalse((self.work / "raw").exists())
        self.assertEqual(self.argv[:2], ["--", "seancer_run.scs"])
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

    def test_normal_exit_does_not_verify(self):
        for fmt in ("psfascii", "psfxl"):
            for marker in ("", "missing-log"):
                self.src.write_text("// " + marker)
                data = self.simulate(dict(format=fmt))
                self.assertEqual(data["summary"]["exit_code"], 0)
                self.assertIn("raw_archive", data["outputs"])
                for field in ("waveform_verified", "teardown_sigsegv", "raw_exit_code"):
                    self.assertNotIn(field, data["summary"])

    def test_teardown(self):
        for marker, code in (("exit=139", 139), ("sigsegv", -11)):
            self.src.write_text("// " + marker)
            for mode in ("archive", "dir", "none"):
                with self.subTest(code=code, mode=mode):
                    data = self.simulate(dict(raw_mode=mode, format="psfascii"))
                    summary = data["summary"]
                    self.assertEqual((summary["exit_code"], summary["raw_exit_code"]), (code, code))
                    self.assertTrue(summary["teardown_sigsegv"])
                    self.assertTrue(summary["waveform_verified"])
                    self.assertEqual(data["verdict"], "none")
                    self.assertTrue((self.work / "sim.spectre.log").read_text().endswith(
                        "seancer: recovered verified waveform after Spectre teardown SIGSEGV (exit {})\n".format(code)))
                    self.assertEqual((self.work / "raw").is_dir(), mode == "dir")
                    self.assertEqual("raw_dir" in data["outputs"], mode == "dir")
                    self.assertEqual("raw_archive" in data["outputs"], mode == "archive")
                    if mode == "archive":
                        with tarfile.open(str(self.work / "raw.tar.gz")) as tar:
                            self.assertTrue(tar.extractfile("raw/tran.tran").read().endswith(b"END\n"))

    def test_binary_psf_and_large_ascii(self):
        self.src.write_text("// exit=139")
        for fmt in ("psfxl", "psfbin"):
            data = self.simulate(dict(format=fmt))
            self.assertTrue(data["summary"]["waveform_verified"])
            with tarfile.open(str(self.work / "raw.tar.gz")) as tar:
                self.assertEqual(tar.extractfile("raw/nested/dc sweep.dc").read(), b"\x00\xffwave")
        self.src.write_text("// exit=139 large-data")
        data = self.simulate(dict(format="psfascii", raw_mode="dir"))
        self.assertTrue(data["summary"]["waveform_verified"])
        self.assertGreater((self.work / "raw/nested/dc sweep.dc").stat().st_size, 5 * 1024**3)

    def failed_simulation(self, marker, **args):
        self.src.write_text("// " + marker)
        proc = self.launch(args)
        proc.communicate(timeout=10)
        self.assertNotEqual(proc.returncode, 0)
        data = json.loads((self.work / "result.json").read_text())
        for field in ("teardown_sigsegv", "raw_exit_code", "waveform_verified"):
            self.assertNotIn(field, data["summary"])
        self.assertEqual(data["outputs"], {"log": "sim.spectre.log"})
        self.assertFalse((self.work / "raw.tar.gz").exists())
        self.assertFalse(os.path.lexists(self.work / "raw"))
        return (self.work / "sim.spectre.log").read_text()

    def test_reject_incomplete(self):
        for marker in ("no-completion", "one-error", "counts-only", "late-error", "late-fatal", "late-count"):
            with self.subTest(marker=marker):
                log = self.failed_simulation("exit=139 " + marker)
                self.assertIn("refused Spectre teardown SIGSEGV recovery", log)
                self.assertIn("no clean simulation completion", log)
        for code in (1, 137, 143, 134, 7):
            self.assertNotIn("teardown SIGSEGV", self.failed_simulation("exit=" + str(code)))

    def test_invalid_psf(self):
        for marker in ("empty-raw", "zero-raw", "missing-raw", "link-raw", "nested-link", "missing-log",
                       "truncated-log", "link-log", "oversize-log", "no-value", "no-records", "empty-records",
                       "broken-record", "bad-log-header", "bad-header", "truncated-data", "partial-line",
                       "missing-data", "empty-data",
                       "traversal", "absolute", "backslash", "control", "link-data", "link-parent"):
            with self.subTest(marker=marker):
                log = self.failed_simulation("exit=139 " + marker, format="psfascii")
                self.assertIn("waveform integrity check failed", log)
        for mode in ("none", "dir"):
            log = self.failed_simulation("sigsegv truncated-data", format="psfascii", raw_mode=mode)
            self.assertIn("waveform integrity check failed", log)
        for fmt in ("nutascii", "nutbin", "sst2"):
            self.assertIn("waveform integrity check failed", self.failed_simulation("exit=139", format=fmt))
        for marker in ("missing-data", "empty-data"):
            self.assertIn("waveform integrity check failed", self.failed_simulation("exit=139 " + marker))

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

    def test_checkpoint_without_waveforms(self):
        self.src.write_text("// empty-raw")
        self.assertNotIn("raw_dir", self.simulate(dict(raw_mode="dir"))["outputs"])
        self.src.write_text("// empty-raw exit=139")
        for mode in ("archive", "dir", "none"):
            p = self.launch(dict(raw_mode=mode, checkpoint=True))
            self.assertIn(b"status 139", p.communicate(timeout=10)[0])
            self.assertNotEqual(p.returncode, 0)
            result = json.loads((self.work / "result.json").read_text())
            self.assertNotIn("teardown_sigsegv", result["summary"])
            self.assertEqual(set(result["outputs"]), {"log", "checkpoint"})
            self.assertEqual((self.work / result["outputs"]["checkpoint"]).read_bytes(), b"latest")

    def test_checkpoint_on_termination(self):
        self.src.write_text("// wait-term")
        p = self.launch(dict(checkpoint=True))
        while True:
            line = p.stdout.readline()
            self.assertTrue(line)
            if b"ready for term" in line:
                break
        p.terminate()
        p.communicate(timeout=5)
        self.assertNotEqual(p.returncode, 0)
        self.assertEqual((self.work / "checkpoint.ckpt").read_bytes(), b"flushed")

    def test_raw_modes_and_restart(self):
        for mode, save in (("dir", False), ("none", True), ("archive", False)):
            self.reject(dict(raw_mode=mode, save_raw=save), "conflicting")
        for bad in (dict(ckptclock_s=1), dict(checkpoint=True, ckptclock_s=0),
                    dict(flushpoints=1.5), dict(flushtime=float("inf")), dict(flushtime=0)):
            self.reject(bad, next(reversed(bad)))
        previous = self.base / "previous.ckpt"
        previous.write_bytes(b"old")
        link = self.base / "symlink"
        link.symlink_to(previous)
        self.reject({}, "regular file", checkpoint=link)
        for mode in ("dir", "archive", "none"):
            r = self.simulate(dict(raw_mode=mode, checkpoint=True, ckptclock_s=3, flushpoints=7,
                                   flushtime=0.5, errpreset="moderate"), checkpoint=previous)
            self.assertIn("+recover=./_input/recover.ckpt", self.argv)
            self.assertIn("seancer_ckpt options ckptclock=3", self.wrapper)
            self.assertEqual((self.work / "seancer_defaults.txt").read_text().splitlines(),
                             ["tran errpreset moderate", "tran flushtime 0.5", "tran flushpoints 7"])
            self.assertEqual((self.work / r["outputs"]["checkpoint"]).read_bytes(), b"latest")
            self.assertFalse((self.work / "raw0").exists())
            self.assertEqual((self.work / "raw").exists(), mode == "dir")
            self.assertEqual("raw_archive" in r["outputs"], mode == "archive")
            if mode == "dir":
                self.assertEqual(r["summary"]["raw_files"], 4)
                self.assertTrue((self.work / r["outputs"]["raw_dir"] / "tran.tran").is_file())
        self.src.write_text("// exit=139")
        self.assertEqual(self.simulate(dict(raw_mode="dir"))["outputs"]["raw_dir"], "raw")
        self.src.write_text("// nested-link")
        p = self.launch(dict(raw_mode="dir"))
        self.assertIn(b"invalid waveform", p.communicate(timeout=10)[0])
        self.assertNotEqual(p.returncode, 0)

    def test_archive_failure_preserves_raw(self):
        sys.path.insert(0, str(HERE))
        import run as adapter_run
        prev = os.getcwd()
        self.addCleanup(os.chdir, prev)
        for candidate in (False, True):
            with self.subTest(candidate=candidate):
                work = self.base / ("enospc_" + str(candidate))
                raw_dir = work / "raw"
                raw_dir.mkdir(parents=True)
                (raw_dir / "tran.tran").write_bytes(b"wave")
                os.chdir(str(work))
                with mock.patch.object(tarfile.TarFile, "add", side_effect=OSError("No space left on device")):
                    with self.assertRaises(OSError):
                        adapter_run.archive_raw(True, candidate, {})
                self.assertTrue((raw_dir / "tran.tran").is_file())
                self.assertFalse((work / "raw.tar.gz").exists())


if __name__ == "__main__":
    unittest.main()
