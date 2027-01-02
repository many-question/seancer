"""Run with python3 test_adapter.py on Linux. No license or site files needed."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tarfile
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
        b'SOURCE SYSTEM SPICE\nSOURCE PATH x\nSOURCE PRIMARY old\nLVS REPORT "old"\n'
        b'ERC RESULTS DATABASE old ASCII\nERC SUMMARY REPORT old REPLACE\n'
        b'DRC RESULTS DATABASE "keep" ASCII\nMASK SVDB DIRECTORY "old svdb" QUERY XCALIBRATE SI\n'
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
        self.input("schematic", b"* example\n.SUBCKT Cell a\n.ENDS\n.END\n")
        self.input("hcell", b"TOP TOP\n")
        self.rule["source_added"] = "add"
        (self.site / "add").write_bytes(b".subckt CELL b\n.ends\n.SUBCKT extra a\n.ENDS\n.subckt EXTRA b\n.ends\n")
        self.model = dict(root=str(self.site), extra_readonly_dirs=[str(self.extra)])
        self.model["lvs"] = dict(default_rule="fixed", rules={"fixed": self.rule})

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
        cmd = [sys.executable, str(getattr(self, "script", HERE / "run.py"))]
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
            self.assertIn(b'DRC RESULTS DATABASE "keep" ASCII', out)
            self.assertIn(b'MASK SVDB DIRECTORY "svdb" QUERY XCALIBRATE SI', out)
            self.assertIn(b'SOURCE PRIMARY "SCHEM"', out)
            self.assertEqual(out.count(b'LVS REPORT "lvs.rep"'), 1)
        tvf = b"#!tvf\r\ntvf::VERBATIM {\r\n// comment\r\n}\r\n"
        self.assertTrue(run.rewrite(tvf, fields, True).startswith(b"#!tvf\r\ntvf::VERBATIM {\r\nLAYOUT SYSTEM"))
        inline = run.rewrite(b"#!tvf\ntvf::VERBATIM { LAYOUT PRIMARY old }\n", fields, True)
        self.assertEqual(inline.count(b"LAYOUT PRIMARY"), 1)
        self.assertIn(b'LAYOUT PRIMARY "TOP"', inline)
        self.assertTrue(inline.endswith(b" }\n"))
        with self.assertRaises(run.Invalid):
            run.rewrite(b"#ENCRYPT\n", fields, False)

    def test_zones(self):
        args = dict(defines={"MyFlag": False, "ACTIVE": True, "Level": 2, "STYLE": "chip"},
                    variables={"width": 3, "COLOR": "red"},
                    svrf_overrides=["layout CASE YES", "VIRTUAL CONNECT REPORT NO",
                                    "EXCLUDE CELL block*", "TEXT DEPTH ALL", "VIRTUAL CONNECT NAME BUS[15:0]"])
        first = (b"# DEFINE MyFlag\r\n#DEFINE MYFLAG\r\n#UNDEFINE ACTIVE\r\n"
                 b"#ifdef A\r\n# IFNDEF B\r\n#DEFINE MyFlag\r\n# ENDIF\r\n#endif\r\n"
                 b'VARIABLE WIDTH 1 // keep\r\nLAYOUT CASE NO\r\n'
                 b'VIRTUAL CONNECT REPORT MAXIMUM 30\r\nVIRTUAL CONNECT REPORT YES\r\n')
        last = (b"CHECK {\r\nVARIABLE width 9\r\n}\r\n// TEXT DEPTH 1\r\n"
                b"#ENCRYPT\r\n\xffLAYOUT CASE NO\r\n#ENDCRYPT\r\n")
        extra = b"EXCLUDE CELL block*\r\nTEXT DEPTH ALL\r\nVIRTUAL CONNECT NAME BUS[15:0]\r\n"
        for tvf in (False, True):
            head = b"#!tvf\r\ntvf::VERBATIM {\r\n" if tvf else b""
            mid = b"}\r\nputs test\r\ntvf::VERBATIM {\r\n" if tvf else b""
            end = b"}\r\nputs tail\r\n" if tvf else b""
            out = run.rewrite(head + first + mid + last + end, {}, False, args=args)
            self.assertTrue(out.startswith(head + b"#UNDEFINE MyFlag\r\n#DEFINE ACTIVE\r\n"
                                           b'#DEFINE Level 2\r\n#DEFINE STYLE chip\r\nVARIABLE COLOR "red"\r\n'))
            self.assertNotIn(b"# DEFINE MyFlag", out)
            self.assertNotIn(b"#UNDEFINE ACTIVE", out)
            self.assertIn(b"#DEFINE MYFLAG", out)
            self.assertEqual(out.count(b"#DEFINE MyFlag"), 1)
            self.assertIn(b"VARIABLE width 3 // keep\r\nlayout CASE YES", out)
            self.assertIn(b"VIRTUAL CONNECT REPORT MAXIMUM 30\r\nVIRTUAL CONNECT REPORT NO", out)
            self.assertTrue(out.endswith(mid + last + extra + end))
        self.assertEqual(run.rewrite(b"VIRTUAL CONNECT REPORT YES\nVIRTUAL CONNECT REPORT MAXIMUM 3\n",
                                     {}, False, args=dict(svrf_overrides=["virtual connect report maximum ALL"])),
                         b"VIRTUAL CONNECT REPORT YES\nvirtual connect report maximum ALL\n")

    def test_tvf_tcl_comments(self):
        outer = (b"#!tvf\n  # /pdk/rules/*\nset files [glob $dir/*]\n"
                 b"puts http://example.invalid\ntvf::VERBATIM {\n")
        hidden = b"/*\ntvf::VERBATIM {\nLAYOUT PRIMARY ignored\n}\n*/\n"
        raw = outer + hidden + b"LAYOUT PRIMARY old\n}\n"
        out = run.rewrite(raw, {b"LAYOUT PRIMARY": b'"TOP"'}, False)
        self.assertEqual(out, outer + hidden + b'LAYOUT PRIMARY "TOP"\n}\n')
        self.assertEqual(run.rewrite(hidden, {}, False), hidden)

    def test_script_only_upgrade(self):
        self.script = self.root / "run.py"
        shutil.copyfile(HERE / "run.py", self.script)
        old = json.loads((HERE / "manifest.json").read_text())
        old["env"].pop("CALIBRE_ALLOW_SVRF_OVERRIDES")
        for key in ("defines", "variables", "svrf_overrides", "ground", "ground_export"):
            old["params"]["properties"].pop(key, None)
        (self.root / "manifest.json").write_text(json.dumps(old))
        self.assertFalse(self.execute()["summary"]["svrf_overridden"])
        del self.inputs["rule_file"]
        self.execute(pdk="example28")
        raw = subprocess.check_output([sys.executable, str(self.script), "--catalog"],
                                      env={"CALIBRE_PDKS_FILE": str(self.root / "site.json")})
        self.assertTrue(json.loads(raw)["svrf_overrides_allowed"])

    def test_multiline_singleton(self):
        device = (b'DEVICE M [\n  "ignore ]"\n  /* ] */\n  LVS REDUCE PARALLEL MOS YES\n'
                  b'  LAYOUT PRIMARY hidden\n]\n')
        report = b"LVS REPORT WARNINGS YES\nLVS REPORT UNITS MICRONS\n"
        old = b"LVS REDUCE PARALLEL MOS YES [\n TOLERANCE l 0 // ]\n effective w,l\n]\n"
        args = dict(svrf_overrides=["LVS REDUCE PARALLEL MOS NO", "TEXT DEPTH ALL"])
        fields = {b"LVS REPORT": b'"lvs.rep"', b"LAYOUT PRIMARY": b'"TOP"'}
        for tvf in (True, False):
            head = b"#!tvf\ntvf::VERBATIM {\n" if tvf else b""
            end = b"}\n" if tvf else b""
            raw = head + device + old + report + b'LAYOUT PRIMARY old\n' + end
            out = run.rewrite(raw, fields, False, args=args)
            self.assertIn(device, out)
            self.assertIn(b'LVS REPORT "lvs.rep"', out)
            self.assertIn(report, out)
            self.assertIn(b"LVS REDUCE PARALLEL MOS NO\n", out)
            self.assertNotIn(b"effective w,l", out)
            self.assertTrue(out.endswith(b'LAYOUT PRIMARY "TOP"\nTEXT DEPTH ALL\n' + end))
            self.assertEqual(out.count(b"]"), device.count(b"]"))

    def test_policy(self):
        off = {"CALIBRE_ALLOW_SVRF_OVERRIDES": "false"}
        self.assertFalse(self.execute(env=off)["summary"]["svrf_overridden"])
        for values in (dict(defines={"X": True}), dict(variables={"a": 2}),
                       dict(svrf_overrides="TEXT DEPTH ALL")):
            self.assertIn(b"disabled", self.execute(env=off, fail=True, **values))
            self.assertFalse(self.calls)
        self.assertTrue(self.execute(svrf_overrides="TEXT DEPTH 3")["summary"]["svrf_overridden"])
        del self.inputs["rule_file"]
        self.rule["allow_svrf_overrides"] = False
        self.assertIn(b"disabled", self.execute(pdk="example28", defines={"X": False}, fail=True))
        self.rule["allow_svrf_overrides"] = "true"
        self.assertIn(b"invalid allow_svrf_overrides", self.execute(pdk="example28", fail=True))
        self.rule["allow_svrf_overrides"] = True
        summary = self.execute(env=off, pdk="example28", variables={"Y": "red"})["summary"]
        self.assertTrue(summary["svrf_overridden"])
        self.assertNotIn("variables", summary)

    def test_firewall(self):
        for text in ("DRC CHECK TEXT YES", "ERC CHECK TEXT ALL", "PEX GROUND LAYER g", "PEX NETLIST file",
                     "INCLUDE file", "#INCLUDE file", "#IF a", "#ENCRYPT", "#DEFINE F", "VARIABLE x 1",
                     "LAYER m 1", "DEVICE X", "CONNECT M1 M2", "LAYOUT PATH file", "LAYOUT CASE MAYBE",
                     "TEXT DEPTH YES", "VIRTUAL CONNECT REPORT MAXIMUM NO", 'DRC MAXIMUM RESULTS ALL'):
            with self.subTest(text=text), self.assertRaises(run.Invalid):
                run.directive(text)
        for value in ("bad/one", "a..b", "{}", "}", "\\", "$x", ";", "a\nb", "/*x*/", "//x",
                      "[exec id]", "BUS[x]", "B[1 2]", '"open', "`x`", "(x)", "a\tb", "a"*513):
            with self.subTest(value=value), self.assertRaises(run.Invalid):
                run.directive("EXCLUDE CELL " + value)
        for values in (dict(defines={"9bad": True}), dict(defines={"X": "bad word"}),
                       dict(variables={"X": True}), dict(variables={"X": float("inf")}),
                       dict(defines={f"X{i}": 1 for i in range(65)}), dict(svrf_overrides=[]),
                       dict(svrf_overrides=["EXPAND CELL x"] * 65),
                       dict(svrf_overrides=["TEXT DEPTH 3", "text  depth ALL"])):
            self.execute(fail=True, **values)
            self.assertFalse(self.calls)
        for text in (
                "LAYOUT CASE YES",
                "TEXT DEPTH ALL",
                "VIRTUAL CONNECT NAME BUS[15:0]",
                "LVS ALL CAPACITOR PINS SWAPPABLE YES",
                "LVS FILTER R(SH) SHORT",
                "LVS RECOGNIZE GATES ALL",
        ):
            run.directive(text)

    def test_catalog(self):
        path = self.root / "catalog.json"
        path.write_text(json.dumps({
            "demo_pdk": {"root": "/private/models", "redact_prefixes": ["/private/"],
                         "lvs": {"default_rule": "cell", "rules": {
                            "chip": {"file": "secret", "allow_svrf_overrides": False},
                            "cell": {"source_added": "secret", "xcell": "secret", "allow_svrf_overrides": True}}}},
            "empty": {"lvs": {"rules": {}}}, "other": {"root": "secret"}}))
        for allowed in ("true", "false"):
            env = dict(os.environ, CALIBRE_ALLOW_CUSTOM_RULE=allowed, CALIBRE_PDKS_FILE=str(path),
                       CALIBRE_ALLOW_SVRF_OVERRIDES=allowed)
            raw = subprocess.check_output([sys.executable, str(HERE / "run.py"), "--catalog"],
                                          env=env, cwd=str(self.root))
            entry = {"default_rule": "cell", "rules": ["cell", "chip"],
                     "svrf_overrides_disabled_rules": ["chip"]}
            if allowed == "false":
                entry["svrf_overrides_enabled_rules"] = ["cell"]
            self.assertEqual(json.loads(raw), {
                "custom_rule_allowed": allowed == "true", "svrf_overrides_allowed": allowed == "true",
                "pdks": {"demo_pdk": entry}})

    def test_validation(self):
        for invalid in ({"top": ""}, {"top": "a\nb"}, {"top": "a b"}, {"top": '"'},
                        {"top": "$a"}, {"top": "a\\b"}, {"top": "[cmd]"}, {"top": "x"*257},
                        {"threads": 0}, {"threads": 65}, {"threads": True}, {"threads": 1.2},
                        {"window": [0, 1, 0, 2]}, {"window": [1, 0, 2, 0]}, {"window": [1, 2, 3]},
                        {"window": [1, 2, float("inf"), 3]}, {"window": [False, 2, 3, 4]},
                        {"window_clip": True}, {"window_clip": 1, "window": [0, 0, 1, 1]},
                        {"rule": "fixed"}, {"pdk": "../"}, {"rule": "a/b", "pdk": "example28"},
                        {"define": "X"}, {"variable": 1}, {"loopback_netns": True},
                        {"schematic_top": "bad;cell"}, {"save_svdb": 1},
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
        del self.model["lvs"]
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
        self.assertEqual(self.calls, [prefix + ["-lvs", "-hier", "-turbo", "2", "-hcell", "./_input/hcell", run.DECK]])
        self.execute(pdk="example28", rule="fixed", threads=2, env={"CALIBRE_LAUNCHER_MODE": "direct"})
        self.assertTrue(all(not any(arg.startswith("--") for arg in call) for call in self.calls))

    def test_source_and_svdb(self):
        source = b".SUBCKT CELL a\n.ENDS\n.END\n.SUBCKT EXTRA b\n.ENDS\n"
        self.assertEqual(run.merge_source(source, self.site / "add"),
                         source.replace(b".END\n", b".SUBCKT extra a\n.ENDS\n.END\n"))
        self.assertEqual(run.merge_source(b".SUBCKT CELL a\n.ENDS", self.site / "add"),
                         b".SUBCKT CELL a\n.ENDS\n.SUBCKT extra a\n.ENDS\n")
        self.execute()
        self.assertFalse((self.work / "svdb").exists())
        data = self.execute(save_svdb=True)
        with tarfile.open(str(self.work / data["outputs"]["svdb_archive"])) as f:
            self.assertEqual(f.getnames(), ["svdb/cache"])
        self.assertFalse((self.work / "svdb").exists())

    def test_ascii_banner(self):
        for banner, status in ((r"# #     CORRECT       #", "correct"),
                               (r"#   #         #    INCORRECT    #", "incorrect"),
                               (r"# \ / #  NOT   COMPARED   #", "not_compared")):
            data = self.execute(env={"MOCK_BANNER": banner})
            self.assertEqual(data["summary"]["status"], status)
        self.execute(fail=True, env={"MOCK_BANNER": "# other text: CORRECT #"})

    def test_results(self):
        for case, status in (("", "correct"), ("mismatch", "incorrect"),
                             ("not", "not_compared"), ("not4", "not_compared")):
            result = self.execute(case)
            self.assertEqual(result["verdict"], "pass" if case == "" else "fail")
            self.assertEqual(result["summary"]["status"], status)
            self.assertIn("report", result["outputs"])
            self.assertIn("--loopback-netns", self.calls[0])
        self.execute(hier=False)
        self.assertEqual(self.calls[0][:2], ["--", "-lvs"])
        self.execute(hier=False, threads=3)
        self.assertIn("--loopback-netns", self.calls[0])
        for case in ("missing", "fatal", "invalid"):
            self.execute(case, fail=True)


if __name__ == "__main__":
    unittest.main()
