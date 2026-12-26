"""Install this directory under manifest_dirs. Set SPECTRE_BIN and any required
variables such as CDS_LIC_FILE in the env section of manifest.json.
"""
import json
import os
import subprocess

with open("args.json", encoding="utf-8") as stream:
    if json.load(stream):
        raise ValueError("no simulator options are supported")
inputs = json.loads(os.environ["SEANCER_INPUTS"])
subprocess.run([os.environ.get("SPECTRE_BIN", "spectre"), inputs["netlist"]], check=True)
with open("result.json", "w", encoding="utf-8") as stream:
    json.dump({"verdict": "none", "summary": {"exit_code": 0},
               "outputs": {"log": "sim.spectre.log"}}, stream)
