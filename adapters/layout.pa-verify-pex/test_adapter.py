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
OP = "pex"


class Verification(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.base = Path(tmp.name)
        self.scratch = self.base / "scratch"
        self.root = self.base / "site"
        self.extra = self.base / "shared"
        for folder in (self.root, self.scratch, self.extra):
            folder.mkdir()
        self.config = self.base / "site.json"
        self.site = json.loads((HERE / "pdks.example.json").read_text())["demo_pdk"]
        self.site.update(root=str(self.root), extra_readonly_dirs=[str(self.extra)])
        self.section = self.site[OP]
        self.env = dict(os.environ, PA_VERIFY_BIN=str(HERE / "testdata/mock_pa_verify.py"),
                        PA_VERIFY_PDKS_FILE=str(self.config), PA_VERIFY_WORK_ROOT=str(self.scratch),
                        PA_VERIFY_LAUNCHER_MODE="sandbox")
        self.inputs = {"layout": str(self.base / "source.oas")}
        if OP == "lvs":
            self.inputs["schematic"] = str(self.base / "source.sp")
        for name, path in self.inputs.items():
            Path(path).write_text(name)

    def execute(self, fail=False, **params):
        self.config.write_text(json.dumps({"demo_pdk": self.site}))
        self.work = Path(tempfile.mkdtemp(dir=self.base))
        args = dict(pdk="demo_pdk", top="TOP")
        args.update(params)
        (self.work / "args.json").write_text(json.dumps(args))
        p = subprocess.run([sys.executable, str(HERE / "run.py")], cwd=self.work, timeout=10,
                           env=dict(self.env, SEANCER_INPUTS=json.dumps(self.inputs)),
                           stdout=subprocess.PIPE, stderr=subprocess.STDOUT)
        self.assertEqual(list(self.scratch.iterdir()), [])
        self.assertNotIn(str(self.base).encode(), p.stdout)
        self.assertNotIn(str(HERE).encode(), p.stdout)
        self.assertNotIn(b"/srv/legacy/", p.stdout)
        if fail:
            self.assertNotEqual(p.returncode, 0, p.stdout)
            self.assertFalse((self.work / "result.json").exists())
            return
        self.assertEqual(p.returncode, 0, p.stdout)
        self.assertIn(b"[site]", p.stdout)
        data = json.loads((self.work / "result.json").read_text())
        self.assertEqual(p.stdout, (self.work / data["outputs"]["log"]).read_bytes())
        self.assertEqual(sorted(p.name for p in self.work.iterdir()),
                         sorted(["result.json", "args.json", *data["outputs"].values()]))
        for file in self.work.iterdir():
            self.assertNotIn(str(self.base).encode(), file.read_bytes())
        self.payload = json.loads((self.work / data["outputs"]["summary"]).read_text())
        self.assertEqual(self.payload["nested"], [{"[site]": "[site]"}])
        self.assertEqual(self.payload["layout"], "./_input/layout.oas")
        return data

    def test_catalog(self):
        self.config.write_text(json.dumps({"demo_pdk": self.site, "disabled": {OP: {"enabled": False}},
                                           "missing": {"root": str(self.root)}}))
        raw = subprocess.check_output([sys.executable, str(HERE / "run.py"), "--catalog"], env=self.env)
        self.assertNotIn(b"/", raw)
        self.assertEqual(list(json.loads(raw)["pdks"]), ["demo_pdk"])
        self.section["enabled"] = False
        self.execute(fail=True)

    def test_rejections(self):
        for args in (dict(pdk="missing"), dict(top="a b"), dict(top="a\nb"), dict(override="bad")):
            self.execute(fail=True, **args)
        for top in ("BROKEN", "ERROR", "INVALID", "LINK"):
            self.execute(top=top, fail=True)
        self.site["root"] = "../site"
        self.execute(fail=True)
        self.site["root"] = str(self.root)
        self.site["extra_readonly_dirs"] = ["relative"]
        self.execute(fail=True)
        self.site["extra_readonly_dirs"] = []
        link = self.base / "link"
        link.symlink_to(self.inputs["layout"])
        self.inputs["layout"] = str(link)
        self.execute(fail=True)

    def test_missing_launcher(self):
        self.env["PA_VERIFY_BIN"] = str(self.base / "missing")
        self.execute(fail=True)

    def test_direct(self):
        self.env["PA_VERIFY_LAUNCHER_MODE"] = "direct"
        self.execute()
        self.assertEqual(self.payload["mounted"], 0)

    def test_extraction(self):
        self.section["default_mode"] = "c"
        data = self.execute()
        self.assertFalse(self.payload["schematic"])
        self.assertTrue(self.payload["coupling"])
        self.assertEqual(self.payload["mode"], "c")
        schematic = self.base / "source.cir"
        schematic.write_text("schematic")
        self.inputs["schematic"] = str(schematic)
        data = self.execute(coupling=False, mode="rc")
        self.assertTrue(self.payload["schematic"])
        self.assertFalse(self.payload["coupling"])
        self.assertEqual(data["verdict"], "none")
        summary = data["summary"]
        self.assertEqual((summary["archive_files"], summary["resistors_count"], summary["total_cap_fF"],
                          summary["omitted_unmatched_nets_count"]), (2, 1, 5.5, 1))
        with tarfile.open(self.work / data["outputs"]["pex_archive"]) as archive:
            self.assertEqual(archive.getnames(), ["pex.sp", "pex.json"])
            for name in archive.getnames():
                self.assertEqual(archive.extractfile(name).read(), (self.work / name).read_bytes())
        for args in (dict(top="MISSING"), dict(top="FAIL"), dict(mode="bad"), dict(coupling=1)):
            self.execute(fail=True, **args)


if __name__ == "__main__":
    unittest.main()
