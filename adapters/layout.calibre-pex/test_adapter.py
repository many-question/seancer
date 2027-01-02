"""Run with python3 test_adapter.py on Linux. No license or site files needed."""
import json
import os
from pathlib import Path
import shutil
import signal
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
        b'PEX NETLIST "old net" HSPICE GROUND GND SOURCENAMES SIMPLE\n'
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
        self.rule["xcell"] = "xcell"
        (self.site / "xcell").write_text("TOP\n")
        self.model = dict(root=str(self.site), extra_readonly_dirs=[str(self.extra)])
        self.model["pex"] = dict(default_rule="fixed", rules={"fixed": self.rule})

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
            self.assertIn(b'PEX NETLIST "pex.netlist" HSPICE GROUND GND SOURCENAMES SIMPLE', out)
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
                "PEX REDUCE ANALOG YES",
                "PEX EXTRACT INCLUDE bus[*]",
        ):
            run.directive(text)

    def test_ground_rewrite(self):
        fields = {b"PEX NETLIST": b'"pex.spef" SPEF'}
        original = (b'PEX NETLIST LUMPED "l" HSPICE GROUND "bulk" RCNAMED\n'
                    b'PEX NETLIST DISTRIBUTED "d" HSPICE RCNAMED GROUND VSS LOCATION\n'
                    b'PEX NETLIST SIMPLE "s" HSPICE GROUND old RCNAMED\n'
                    b'PEX NETLIST CONNECTION GROUND old\n// PEX NETLIST "c" HSPICE GROUND old\n')
        for extract in ("rc", "rcc", "c"):
            ref = {}
            out = run.rewrite(original, fields, False, extract, dict(ground="VSUB_CHIP"), ref)
            self.assertEqual(ref["deck_default"], "VSS")
            self.assertEqual(out.count(b"GROUND VSUB_CHIP"), 2)
            self.assertNotIn(b"RCNAMED", next(l for l in out.splitlines() if b"SPEF" in l))
            self.assertEqual(out.count(b"RCNAMED"), 2)
            self.assertIn(b"LOCATION", out)
            self.assertIn(b"SIMPLE \"pex.simple.out\" HSPICE GROUND old RCNAMED", out)
            self.assertTrue(out.endswith(original[original.index(b"PEX NETLIST CONNECTION"):]))
        tvf = b'#!tvf\ntvf::VERBATIM {\nPEX NETLIST "x" HSPICE LAYOUT\n}\n'
        self.assertIn(b'SPEF GROUND "0" LAYOUT', run.rewrite(tvf, fields, False, args=dict(ground="0")))
        self.assertIn(b'SPEF GROUND VSS', run.rewrite(b"", fields, False, args=dict(ground="VSS")))
        fields = {b"PEX NETLIST": b'"pex.netlist" HSPICE'}
        out = run.rewrite(original + b"PEX NETLIST GLOBAL NETS ABC\n", fields, False,
                          args=dict(ground_export="global"))
        self.assertIn(b"GLOBAL NETS ABC VSS\n", out)
        self.assertEqual(out.count(b"GLOBAL NETS"), 1)
        self.assertIn(b'GROUND "bulk"', out)

    def test_measured_reference(self):
        self.input("rule_file", b'PEX NETLIST DISTRIBUTED "main" HSPICE GROUND VSS\n'
                                b'PEX NETLIST LUMPED "cap" HSPICE GROUND other\n')
        def measure(**params):
            return self.execute("reference", **params)["summary"]["reference_net"]
        ref = measure()
        self.assertEqual((ref["requested"], ref["deck_default"], ref["binding"]), (None, "VSS", "floating_internal"))
        self.assertIn("Floating", str(ref["warnings"]))
        for fmt in ("spice", "hspice", "dspf", "spef"):
            for extraction in ("c", "rc", "rcc"):
                ref = measure(netlist_format=fmt, extract=extraction, ground="VSUB_CHIP")
                self.assertEqual((ref["binding"], ref["self_cap_count"]), ("port", 1))
                if fmt != "spef":
                    self.assertIn("Net name conflict", ref["warnings"])
                self.assertNotIn("private detail", str(ref))
        for value in (0, "0"):
            ref = measure(ground=value)
            self.assertEqual((ref["requested"], ref["effective"], ref["binding"]), ("0", "0", "node_0"))
            self.assertEqual(measure(ground=value, netlist_format="spef")["binding"], "implicit_ground")
        self.input("schematic", b".subckt top in\n* comment\n+ B / VSS=1\n.ends\n")
        self.assertEqual(measure(ground_export="global")["binding"], "global")

    def test_export_guards(self):
        for ground in (1, -1, False, True, 0.0, "space here", "a;end", "a"*257):
            self.execute(fail=True, ground=ground)
            self.assertFalse(self.calls)
        for values in ({}, {"ground": 0}, {"ground": "VSS", "netlist_format": "spef"}, {"ground": "VSS"}):
            self.execute(fail=True, ground_export="global", **values)
            self.assertFalse(self.calls)
        self.input("schematic", b".SUBCKT top a\n* skip\n+ vss b w=1\n.ENDS\n")
        self.assertIn(b"port", self.execute(fail=True, ground="VSS", ground_export="global"))
        self.input("schematic", b".subckt TOP a VSS W = parameters\n.ends\n")
        self.assertIn(b"port", self.execute(fail=True, ground="vss", ground_export="global"))
        del self.inputs["rule_file"]
        self.assertIn(b"port", self.execute(fail=True, pdk="example28", schematic_top="Extra",
                                             ground="A", ground_export="global"))

    def test_cdl_ports(self):
        for ports in ("OUT IN VSS", "OUT / IN VSS", "OUT / $ inputs\n* comment\n+ IN vSs W=1",
                      "(OUT,IN,VSS) W = 2u", "OUT / IN VSS W =2u", "OUT /IN/VSS", "(OUT,IN"):
            with self.subTest(ports=ports):
                self.input("schematic", (".SUBCKT TOP " + ports + "\n.ENDS\n").encode())
                self.assertIn(b"port", self.execute(fail=True, ground="VSS", ground_export="global"))
                self.assertFalse(self.calls)
        for suffix in ("VSS=1", "W = 1 VSS=1", "W =1 VSS=1", "PARAMS: VSS=1"):
            self.input("schematic", (".SUBCKT TOP OUT / " + suffix + "\n.ends\n").encode())
            self.execute(ground="VSS", ground_export="global")

    def test_pex_options(self):
        for text in ("REDUCE TICER NO", "REDUCE TICER 40e9", "REDUCE TICER 20",
                     "REDUCE MINRES 0.1", "REDUCE MINRES SHORT 1e-2", "REDUCE MINRES COMBINE 2",
                     "REDUCE MINCAP .1", "REDUCE MINCAP REMOVE 1e-18", "REDUCE MINCAP COMBINE 1",
                     "REDUCE LUMP 1e-16", "IGNORE CAPACITANCE C(MIM)", "IGNORE RESISTANCE R(SH)",
                     "EXTRACT FLOATING NETS YES", "EXTRACT FLOATING NETS NO",
                     "EXTRACT FLOATING NETS ALL", "EXTRACT FLOATING NETS REDUCED"):
            run.directive("PEX " + text)
        for text in ("REDUCE TICER YES", "REDUCE TICER 0", "REDUCE TICER 1e999", "REDUCE TICER 1GHz",
                     "REDUCE MINRES REMOVE 1", "REDUCE MINRES SHORT", "REDUCE MINCAP SHORT 1",
                     "REDUCE MINCAP -1", "REDUCE LUMP SHORT 2", "REDUCE LUMP 0",
                     "EXTRACT FLOATING NETS MAYBE", "IGNORE RESISTANCE", "IGNORE CAPACITANCE C(X Y)"):
            with self.subTest(text=text), self.assertRaises(run.Invalid):
                run.directive("PEX " + text)

    def test_quoted_reference_and_conditional_defaults(self):
        fields = {b"PEX NETLIST": b'"pex.netlist" HSPICE'}
        raw = (b'#IFDEF USE_A\nPEX NETLIST "a" HSPICE GROUND A_REF\n'
               b'PEX NETLIST GLOBAL NETS OLD\n#ELSE\nPEX NETLIST "b" HSPICE GROUND B_REF\n#ENDIF\n')
        ref = {}
        run.rewrite(raw, fields, False, reference=ref)
        self.assertIsNone(ref["deck_default"])
        self.assertTrue(ref["warnings"])
        with self.assertRaisesRegex(run.Invalid, "specify ground"):
            run.rewrite(raw, fields, False, args=dict(ground_export="global"))
        for name in ("gnd!", "VSS-1", "1", "VSS"):
            args = dict(ground=name, ground_export="global")
            self.input("schematic", b".SUBCKT TOP OUT\n.ENDS\n")
            self.execute(**args)
            out = run.rewrite(raw, fields, False, args=args, reference=ref)
            token = b'VSS' if name == "VSS" else b'"' + name.encode() + b'"'
            self.assertEqual(out.count(b"GROUND " + token), 2)
            self.assertIn(b"GLOBAL NETS OLD\n#ELSE", out)
            self.assertTrue(out.endswith(b"#ENDIF\nPEX NETLIST GLOBAL NETS " + token + b"\n"))
            self.assertEqual(ref["effective"], name)
        raw = b'PEX NETLIST "a" HSPICE GROUND "gnd!"\nPEX NETLIST GLOBAL NETS "gnd!"\n'
        out = run.rewrite(raw, fields, False, args=dict(ground_export="global"))
        self.assertEqual(out.count(b'"gnd!"'), 2)

    def measure(self, text, fmt="spice"):
        path = self.scratch / "test.net"
        path.write_text(text)
        ref = dict(effective="VSS", warnings=[], binding="unknown")
        run.measure_reference(path, dict(netlist_format=fmt, schematic_top="SCH", top="TOP"), ref)
        return ref

    def test_instance_parameters_nested_scopes_and_top_fallback(self):
        (self.scratch / "cell.pex").write_text(".subckt child p n\nC1 p n 1f\n.ends child\n")
        main = (".include cell.pex\n.subckt TOP OUT / VSS\n.subckt local out\nC2 VSS VSS 1f\n.ends\n"
                ".include top.pxi\nC3 VSS VSS 1f\n.ends TOP\n")
        for suffix in ("W = 2u", "W =2u", "W=2u", "PARAMS: W=2u"):
            (self.scratch / "top.pxi").write_text("X1 VSS VSS / child " + suffix + "\n")
            ref = self.measure(main)
            self.assertEqual((ref["binding"], ref["self_cap_count"]), ("port", 2))
        self.assertEqual(self.measure(main + ".subckt SCH OUT\n.ends\n")["binding"], "unused")
        self.assertEqual(self.measure(main.split(".ends TOP")[0])["binding"], "unknown")

    def test_spef_comments_and_truncation(self):
        text = ("*SPEF demo\n*NAME_MAP\n*1 VSS // reference\n*GROUND_NETS *1 // location\n"
                "*PORTS\n*1 I\n*D_NET *1 1\n*CAP\n1 *1 *1 1 // $x=1\n*END // end\n")
        ref = self.measure(text, "spef")
        self.assertEqual((ref["binding"], ref["self_cap_count"]), ("port", 1))
        for bad in ("*SPEF demo\n", text.split("*END")[0], text + "*D_NET *2 1\n"):
            self.assertEqual(self.measure(bad, "spef")["binding"], "unknown")

    def test_scan_limits(self):
        # Two includes per level reach the same leaf through many distinct paths.
        for i in range(9):
            (self.scratch / str(i)).write_text(".include {}\n".format(i + 1) * 2)
        (self.scratch / "9").write_text("* leaf\n")
        main = ".subckt TOP VSS\nC1 OUT VSS 1f\n.ends\n"
        for target in ("0", "oversized"):
            with (self.scratch / "oversized").open("wb") as f:
                f.truncate(256 * 1024**2 + 1)
            ref = self.measure(".include " + target + "\n" + main)
            self.assertEqual(ref["binding"], "unknown")
            self.assertIn("limit", str(ref["warnings"]))
        from unittest.mock import patch
        with patch.object(run, "spice_caps", side_effect=lambda *args: signal.raise_signal(signal.SIGALRM)):
            ref = self.measure(main)
        self.assertIn("limit", str(ref["warnings"]))
        self.assertEqual(self.measure(main)["binding"], "port")

    def test_log_hints_and_spef_map(self):
        log = {"MOCK_LOG": "shorted intrinsic capacitors; not a valid GND net; private detail"}
        data = self.execute("reference", env=log, ground="VSS", netlist_format="spef")
        ref = data["summary"]["reference_net"]
        self.assertEqual(ref["binding"], "floating_internal")
        for hint in ("shorted intrinsic capacitors", "not a valid GND net"):
            self.assertEqual(ref["warnings"].count(hint), 1)
        self.assertNotIn("private detail", str(ref))

    def test_unconnected_local_nodes_and_unreadable_includes(self):
        netlist = self.scratch / "pex.netlist"
        netlist.write_text(".subckt unit A\nC1 VSS VSS 1\n.ends\n.subckt top out VSS\nX1 out unit\n.ends\n")
        args = dict(netlist_format="spice", schematic_top="top")
        ref = dict(effective="vss", warnings=[])
        run.measure_reference(netlist, args, ref)
        self.assertEqual(ref["binding"], "unused")
        (self.scratch / "linked").symlink_to(self.site / "deck")
        for path in ("../private/deck", "linked"):
            netlist.write_text(".include {}\n".format(path))
            ref["binding"] = "unknown"
            run.measure_reference(netlist, args, ref)
            self.assertEqual(ref["binding"], "unknown")

    def test_catalog(self):
        path = self.root / "catalog.json"
        path.write_text(json.dumps({
            "demo_pdk": {"root": "/private/models", "redact_prefixes": ["/private/"],
                         "pex": {"default_rule": "cell", "rules": {
                            "chip": {"file": "secret", "allow_svrf_overrides": False},
                            "cell": {"source_added": "secret", "xcell": "secret", "allow_svrf_overrides": True}}}},
            "empty": {"pex": {"rules": {}}}, "other": {"root": "secret"}}))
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
                        {"extract": "x"}, {"netlist_format": "raw"}, {"hier": True},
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
        del self.model["pex"]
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
        self.assertEqual(self.calls, [
            prefix + ["-xrc", "-phdb", "-turbo", "2", "-hcell", "./_input/hcell", run.DECK],
            prefix + ["-xrc", "-pdb", "-rcc", "-turbo", "2", "-xcell", str(self.site / "xcell"), run.DECK],
            prefix + ["-xrc", "-fmt", "-all", run.DECK]])
        self.rule["loopback_netns"] = True
        self.execute(pdk="example28")
        self.assertTrue(all("--loopback-netns" in call for call in self.calls))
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

    def test_netlist_modes(self):
        fields = {b"PEX NETLIST": b'"pex.dspf" DSPF'}
        options = b" LAYOUT GROUND VSS MASK DIRECT LOCATION RCNAMED\r\n"
        keep = (b"PEX NETLIST LPE USING EXTMODE YES\nPEX NETLIST CONNECTION HSPICE\n"
                b'PEX NETLIST SIMPLE "other" UNKNOWN\n')
        decks = (b'PEX NETLIST DISTRIBUTED "old d" HSPICE' + options +
                 b'PEX NETLIST LUMPED "old l" HSPICE' + options +
                 b'PEX NETLIST SIMPLE "old s" HSPICE' + options + keep)
        for extract in ("c", "rc", "rcc"):
            main = b"LUMPED" if extract == "c" else b"DISTRIBUTED"
            out = run.rewrite(decks, fields, False, extract)
            self.assertIn(keep, out)
            self.assertEqual(out.count(b'"pex.dspf"'), 1)
            for mode in (b"LUMPED", b"DISTRIBUTED", b"SIMPLE"):
                name = b"pex.dspf" if mode == main else b"pex." + mode.lower() + b".out"
                fmt = b"DSPF" if mode == main else b"HSPICE"
                self.assertIn(b'PEX NETLIST ' + mode + b' "' + name + b'" ' + fmt + options, out)
            self.input("rule_file", decks)
            data = self.execute(extract=extract, netlist_format="dspf")
            self.assertEqual(data["outputs"]["netlist"], "pex.dspf")
            flag = "-c" if extract == "c" else "-all"
            self.assertEqual(self.calls[2], ["--", "-xrc", "-fmt", flag, run.DECK])
            self.assertEqual((self.work / "pex.dspf").read_bytes(), main)

        for mode in (b"SIMPLE", b"LUMPED"):
            out = run.rewrite(b'PEX NETLIST ' + mode + b' "old" ELDO\n', fields, False, "rc")
            self.assertTrue(out.startswith(b'PEX NETLIST "pex.dspf" DSPF\n'))
            self.assertIn(b'pex.' + mode.lower() + b'.out" ELDO', out)
        for fmt in b"HSPICE SPICE DSPF SPEF ELDO SPECTRE SIMPLE CALIBREVIEW CALIBRE_VIEW RSPF".split():
            line = b'PEX NETLIST "old" ' + fmt + b' LAYOUTNAMES GROUND VSS LOCATION RCNAMED\n'
            self.assertEqual(run.rewrite(line, fields, False),
                             b'PEX NETLIST "pex.dspf" DSPF LAYOUTNAMES GROUND VSS LOCATION RCNAMED\n')

    def test_capacitance_output(self):
        self.input("rule_file", b'PEX NETLIST DISTRIBUTED "d" HSPICE\n'
                                b'PEX NETLIST LUMPED "l" HSPICE\n'
                                b'PEX NETLIST SIMPLE "s" HSPICE\n')
        data = self.execute(extract="c")
        self.assertEqual(self.calls[1], ["--", "-xrc", "-pdb", "-c", run.DECK])
        self.assertEqual(self.calls[2], ["--", "-xrc", "-fmt", "-c", run.DECK])
        self.assertEqual((self.work / "pex.netlist").read_bytes(), b"LUMPED")
        with tarfile.open(str(self.work / data["outputs"]["pex_archive"])) as f:
            self.assertIn("pex.netlist.pxi", f.getnames())

    def test_results(self):
        for fmt, suffix in (("spice", "netlist"), ("hspice", "netlist"), ("dspf", "dspf"), ("spef", "spef")):
            data = self.execute(netlist_format=fmt, extract="rc")
            self.assertEqual(data["verdict"], "none")
            self.assertTrue(all(cmd[0] == "--" for cmd in self.calls))
            self.assertEqual(self.calls[1], ["--", "-xrc", "-pdb", "-rc", run.DECK])
            self.assertEqual(data["outputs"]["netlist"], "pex." + suffix)
            self.assertEqual([s["stage"] for s in data["summary"]["stages"]], ["phdb", "pdb", "fmt"])
            with tarfile.open(str(self.work / "pex.tar.gz")) as f:
                self.assertEqual(sorted(f.getnames()), sorted("pex." + suffix + ext for ext in
                                 ("", ".pex", ".pxi", ".lvs.ext", ".pex.report1",
                                  ".INV_T180.pxi", ".inv_t28.pxi", ".cell$1.pxi")))
        for i, stage in enumerate(("-phdb", "-pdb", "-fmt"), 1):
            self.execute(stage, fail=True)
            self.assertEqual(len(self.calls), i)
        for case in ("empty", "missing"):
            self.execute(case, fail=True)


if __name__ == "__main__":
    unittest.main()
