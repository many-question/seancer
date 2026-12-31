"""Run with python3 test_adapter.py on Linux. No license or site files needed."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
import time
import unittest

import run


HERE = Path(__file__).resolve().parent
ENCRYPTED = b"#ENCRYPT\r\n\x80\x00\xfe\r\nLAYOUT PRIMARY secret\n#ENDCRYPT\r\n"
UNCHANGED = (b"// LAYOUT PRIMARY commented\r\n/*\nLAYOUT SYSTEM ignored\n*/\n"
             b"#IFDEF CELL\n#DEFINE MODE\nVARIABLE X 1\n#ENDIF\n"
             b"CHECK {\nLAYOUT PRIMARY nested\n}\n"
             b"DRC RESULTS DATABASE PRECISION 1000\nLVS REPORT OPTION A\nLVS REPORT MAXIMUM 10\n")
DECK = (UNCHANGED + ENCRYPTED +
        b'LAYOUT SYSTEM GDSII\r\nLAYOUT PATH "old file" // tail\nLAYOUT PRIMARY old\r\n'
        b'LAYOUT WINDOW 1 2 3 4\nLAYOUT WINDOW CLIP NO\n'
        b'DRC RESULTS DATABASE "old.db" GDSII\nDRC SUMMARY REPORT old.sum REPLACE\n'
        b'ERC RESULTS DATABASE "keep" ASCII\n'
        )


class Adapter(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.scratch = self.root / "scratch"
        self.scratch.mkdir()
        self.site = self.root / "private"
        self.site.mkdir()
        self.extra = self.root / "extra"
        self.extra.mkdir()
        self.mock = self.root / "mock"
        self.mock.write_bytes((HERE / "testdata/mock_calibre.py").read_bytes().replace(b"\r\n", b"\n"))
        self.mock.chmod(0o700)
        self.inputs = {}
        self.input("layout", b"layout")
        self.input("rule_file", b"// custom\n")
        self.rule = {"file": "deck"}
        (self.site / "deck").write_bytes(DECK)
        self.model = dict(root=str(self.site), extra_readonly_dirs=[str(self.extra)])
        self.model["drc"] = dict(default_rule="fixed", rules={"fixed": self.rule})

    def input(self, name, content):
        path = self.root / name
        path.write_bytes(content)
        self.inputs[name] = str(path)

    def execute(self, case="", fail=False, env=None, **params):
        self.work = Path(tempfile.mkdtemp(dir=str(self.root)))
        config = self.root / "site.json"
        config.write_text(json.dumps({"example28": self.model}))
        (self.work / "args.json").write_text(json.dumps(dict({"top": "TOP"}, **params)))
        calls = self.root / (self.work.name + ".jsonl")
        opts = dict(os.environ, SEANCER_INPUTS=json.dumps(self.inputs), MOCK_CASE=case,
                    CALIBRE_WORK_ROOT=str(self.scratch), MOCK_TRACE=str(calls), SEANCER_INPUT_REFS="{}",
                    CALIBRE_BIN=str(self.mock), CALIBRE_PDKS_FILE=str(config),
                    CALIBRE_LAUNCHER_MODE="sandbox", CALIBRE_ALLOW_CUSTOM_RULE="true")
        opts.update(env or {})
        cmd = [sys.executable, str(HERE / "run.py")]
        if case == "hold":
            with subprocess.Popen(cmd, cwd=str(self.work), env=opts, stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT) as proc:
                try:
                    ready = calls.with_suffix(".ready")
                    until = time.monotonic() + 3
                    while not ready.exists() and proc.poll() is None and time.monotonic() < until:
                        time.sleep(0.01)
                    self.assertTrue(ready.exists())
                    scratch, = self.scratch.iterdir()
                    self.assertTrue((scratch / run.DECK).is_file())
                    self.assertTrue((scratch / "_input").is_dir())
                    self.assertTrue((scratch / "unpublished.tmp").exists())
                    self.assertEqual(set(self.work.iterdir()), {self.work / "args.json", self.work / run.LOG})
                finally:
                    proc.terminate()
                    output, _ = proc.communicate(timeout=8)
            self.assertEqual(proc.returncode, 143, output)
            self.assertTrue(calls.with_suffix(".stopped").exists())
        else:
            proc = subprocess.run(cmd, cwd=str(self.work), env=opts, stdout=subprocess.PIPE,
                                  stderr=subprocess.STDOUT, timeout=10)
            output = proc.stdout
        self.assertEqual(list(self.scratch.iterdir()), [])
        self.assertNotIn(str(self.root).encode(), output)
        self.assertNotIn(b"seancer-calibre-", output)
        self.assertEqual(proc.returncode != 0, fail, output)
        self.calls = [json.loads(v) for v in calls.read_text().splitlines()] if calls.exists() else []
        result = self.work / "result.json"
        if fail:
            self.assertFalse(result.exists())
            self.assertTrue({p.name for p in self.work.iterdir()} <= {"args.json", run.LOG.name})
            return output
        self.assertNotIn(str(self.root), result.read_text())
        data = json.loads(result.read_text())
        self.assertEqual(data["summary"]["calibre_version"], "2025.2_1")
        for file in data["outputs"].values():
            self.assertTrue((self.work / file).is_file())
        self.assertEqual((self.work / data["outputs"]["log"]).read_bytes(), output)
        self.assertEqual({p.name for p in self.work.iterdir()},
                         {"args.json", "result.json"} | set(data["outputs"].values()))
        return data

    def test_private_workspace(self):
        del self.inputs["rule_file"]
        self.execute("hold", fail=True, pdk="example28")
        for path in (self.root, self.site, self.extra):
            msg = self.execute(fail=True, env={"CALIBRE_WORK_ROOT": str(path)}, pdk="example28")
            self.assertIn(b"overlaps", msg)
            self.assertFalse(self.calls)
        self.execute(fail=True, pdk="example28", env={"CALIBRE_WORK_ROOT": "", "TMPDIR": str(self.site)})
        self.assertFalse(self.calls)
        self.execute(pdk="example28", env={"CALIBRE_WORK_ROOT": "", "TMPDIR": str(self.scratch)})
        self.assertIn(b"Scratch [site]", (self.work / run.LOG).read_bytes())

    def test_format(self):
        self.assertEqual(self.execute()["summary"]["format"], "gdsii")
        for ref in ("cell.OAS", {"file": "cell.oasis"}, {"file": "layout.zip", "entry": "tb/cell.oas"}):
            env = {"SEANCER_INPUT_REFS": json.dumps({"layout": ref})}
            self.assertEqual(self.execute(env=env)["summary"]["format"], "oasis")
        self.assertEqual(self.execute(env=env, format="gdsii")["summary"]["format"], "gdsii")
        self.input("cell.OASIS", b"layout")
        self.inputs["layout"] = self.inputs.pop("cell.OASIS")
        self.assertEqual(self.execute()["summary"]["format"], "oasis")

    def test_rewrite(self):
        fields = run.declarations(dict(top="TOP", schematic_top="SCHEM", format="oasis",
                                       window=[-1, 2, 3, 4], window_clip=True,
                                       netlist_format="spice"), "layout.oas")
        for source in (DECK, b"#!tvf\nset x 1\ntvf::VERBATIM {\n" + DECK + b"}\n"):
            out = run.rewrite(source, fields, True)
            self.assertIn(UNCHANGED + ENCRYPTED, out)
            self.assertIn(b'LAYOUT SYSTEM OASIS\r\nLAYOUT PATH "./_input/layout.oas" // tail\n', out)
            self.assertIn(b'LAYOUT PRIMARY "TOP"\r\nLAYOUT WINDOW -1 2 3 4\r\nLAYOUT WINDOW CLIP YES\r\n', out)
            self.assertEqual(out.count(b"LAYOUT WINDOW"), 2)
            self.assertEqual(out.count(b"LAYOUT SYSTEM OASIS"), 1)
            self.assertIn(b'ERC RESULTS DATABASE "keep" ASCII', out)
            self.assertIn(b'DRC RESULTS DATABASE "drc.db" ASCII', out)
        tvf = b"#!tvf\r\ntvf::VERBATIM {\r\n// comment\r\n}\r\n"
        self.assertTrue(run.rewrite(tvf, fields, True).startswith(b"#!tvf\r\ntvf::VERBATIM {\r\nLAYOUT SYSTEM"))
        inline = run.rewrite(b"#!tvf\ntvf::VERBATIM { LAYOUT PRIMARY old }\n", fields, True)
        self.assertEqual(inline.count(b"LAYOUT PRIMARY"), 1)
        self.assertIn(b'LAYOUT PRIMARY "TOP"', inline)
        self.assertTrue(inline.endswith(b" }\n"))
        with self.assertRaises(run.Invalid):
            run.rewrite(b"#ENCRYPT\n", fields, False)

    def test_catalog(self):
        path = self.root / "catalog.json"
        path.write_text(json.dumps({
            "demo_pdk": {"root": "/private/models", "redact_prefixes": ["/private/"],
                         "drc": {"default_rule": "cell", "rules": {
                            "chip": {"file": "secret"}, "cell": {"source_added": "secret", "xcell": "secret"}}}},
            "empty": {"drc": {"rules": {}}}, "other": {"root": "secret"}}))
        for allowed in ("true", "false"):
            env = dict(os.environ, CALIBRE_ALLOW_CUSTOM_RULE=allowed, CALIBRE_PDKS_FILE=str(path))
            raw = subprocess.check_output([sys.executable, str(HERE / "run.py"), "--catalog"],
                                          env=env, cwd=str(self.root))
            self.assertEqual(json.loads(raw), {"custom_rule_allowed": allowed == "true", "pdks": {
                "demo_pdk": {"default_rule": "cell", "rules": ["cell", "chip"]}}})

    def test_validation(self):
        for invalid in ({"top": ""}, {"top": "a\nb"}, {"top": "a b"}, {"top": '"'},
                        {"top": "$a"}, {"top": "a\\b"}, {"top": "[cmd]"}, {"top": "x"*257},
                        {"threads": 0}, {"threads": 65}, {"threads": True}, {"threads": 1.2},
                        {"window": [0, 1, 0, 2]}, {"window": [1, 0, 2, 0]}, {"window": [1, 2, 3]},
                        {"window": [1, 2, float("inf"), 3]}, {"window": [False, 2, 3, 4]},
                        {"window_clip": True}, {"window_clip": 1, "window": [0, 0, 1, 1]},
                        {"rule": "fixed"}, {"pdk": "../"}, {"rule": "a/b", "pdk": "example28"},
                        {"define": "X"}, {"variable": 1}, {"loopback_netns": True},
                        {"save_rdb": "true"},
                        {"format": "raw"}):
            with self.subTest(params=invalid):
                self.execute(fail=True, **invalid)
                self.assertFalse(self.calls)
        self.execute(fail=True, env={"CALIBRE_ALLOW_CUSTOM_RULE": "false"})
        self.execute(fail=True, pdk="example28")
        del self.inputs["rule_file"]
        self.execute(fail=True)
        self.assertIn(b"unknown PDK", self.execute(fail=True, pdk="bad"))
        self.assertIn(b"unknown rule", self.execute(fail=True, pdk="example28", rule="bad"))
        (self.site / "link").symlink_to(self.root / "layout")
        for value in ("link", "../layout", "/absent", "missing", "."):
            self.rule["file"] = value
            self.execute(fail=True, pdk="example28")
        self.rule["file"] = "deck"
        self.model["extra_readonly_dirs"] = ["relative"]
        self.execute(fail=True, pdk="example28")
        del self.model["drc"]
        self.assertIn(b"does not configure", self.execute(fail=True, pdk="example28"))

    def test_redact_prefixes(self):
        del self.inputs["rule_file"]
        echo = ('// INCLUDE "/home/legacy/rules/main" (/archive.v1+/rev/path), '
                './rules/local ../home/example /opt/tools/home/file /opt/bin/tool')
        self.model["redact_prefixes"] = ["/home/", "/home/legacy/", "/archive.v1+/"]
        self.execute(pdk="example28", env={"MOCK_LOG": echo})
        log = (self.work / run.LOG).read_text()
        self.assertIn('// INCLUDE "[site]" ([site]), ./rules/local ../home/example '
                      '/opt/tools/home/file /opt/bin/tool', log)
        self.assertNotIn("legacy/rules", log)
        self.assertIn("Site directory [site]", log)
        del self.model["redact_prefixes"]
        self.execute(pdk="example28", env={"MOCK_LOG": echo})
        self.assertIn(echo, (self.work / run.LOG).read_text())
        for invalid in (None, "/home/", [], [""], [1], ["relative"], ["/bad\n"], ["/bad\x7f"]):
            self.model["redact_prefixes"] = invalid
            self.assertIn(b"invalid redact_prefixes", self.execute(fail=True, pdk="example28"))
            self.assertFalse(self.calls)

    def test_site(self):
        del self.inputs["rule_file"]
        result = self.execute(pdk="example28", threads=2, format="oasis",
                              window=[-1, 0, 1, 1], window_clip=True, env={"CHECK_MERGE": "1"})
        self.assertEqual(result["summary"]["rule"], "fixed")
        self.assertEqual((self.site / "deck").read_bytes(), DECK)
        self.assertFalse((self.work / run.DECK).exists())
        prefix = ["--read-only", str(self.site), "--read-only", str(self.extra), "--loopback-netns", "--"]
        self.assertEqual(self.calls, [prefix + ["-drc", "-hier", "-turbo", "2", run.DECK]])
        self.execute(pdk="example28", rule="fixed", threads=2, env={"CALIBRE_LAUNCHER_MODE": "direct"})
        self.assertTrue(all(not any(arg.startswith("--") for arg in call) for call in self.calls))

    def test_results(self):
        data = self.execute()
        self.assertEqual(self.calls, [["--", "-drc", "-hier", run.DECK]])
        self.assertEqual(data["verdict"], "pass")
        self.assertIn("rdb", data["outputs"])
        data = self.execute("violations", save_rdb=False, hier=False)
        self.assertNotIn("-hier", self.calls[0])
        self.assertEqual(data["verdict"], "fail")
        self.assertFalse((self.work / "drc.db").exists())
        self.assertNotIn("rdb", data["outputs"])
        self.assertEqual(data["summary"]["violations_total"], sum(range(210)))
        self.assertEqual(len(data["summary"]["by_rule"]), 200)
        self.assertEqual(data["summary"]["by_rule"][0], {"rule": "check@cell/209$", "violations": 209})
        for case in ("missing", "fatal", "invalid"):
            self.execute(case, fail=True)


if __name__ == "__main__":
    unittest.main()
