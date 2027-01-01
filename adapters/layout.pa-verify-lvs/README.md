# layout.pa-verify-lvs@1

Run pa-verify 0.30.14 with Python 3.9+ and the standard library. Install this directory's `run.py` and `manifest.json` together under a trusted manifest directory. Each adapter can be installed separately. All three use the same launcher and site file.

```toml
[kinds]
manifest_dirs = ["/etc/seancer/kinds.d"]

[[resources]]
type = "tool"
name = "pa-verify"
version = "0.30.14"
```

Install [the launcher example](../layout.pa-verify-drc/pa-verify-sandbox.example) as `/usr/local/bin/pa-verify-sandbox` and adjust the path to the complete runtime. Use bubblewrap with the runtime and models mounted read-only. Direct mode is for trusted tests only. Set `PA_VERIFY_WORK_ROOT` in the manifest to a private local scratch parent outside task and PDK directories, or leave it empty for the system temporary directory. Only selected outputs are atomically published to the task. Paths are masked in logs and JSON, including nested values.

Copy [the site example](pdks.example.json) to `/etc/seancer/pa-verify-pdks.json`. Each PDK defines an absolute `root`, optional absolute `extra_readonly_dirs` and optional `redact_prefixes`. An operation is available when its section exists and `enabled` is true or omitted. The catalog lists only enabled logical choices. Changes to the JSON file are picked up on subsequent catalog requests.

The site sets `default_threads` and `max_threads` (both default to one, maximum 16). Configure `threads_var` to forward a thread count to the deck. `fixed_vars` contains site-owned string values. Input, report, netlist and deck path variables are reserved. Users cannot supply tool variables.

```sh
seancer kind layout.pa-verify-lvs
seancer run layout.pa-verify-lvs@1 --in layout=./cell.gds --in schematic=./ref.sp \
  --set pdk=demo_pdk --set top=TOP --set threads=1
seancer result node/tsk_example --fetch all -o ./results
```

Use `schematic_top` to override the reference subcircuit. A match with zero mismatches passes. A mismatch yields a completed task with verdict `fail` and CLI exit 7. Fetch `lvs.json` and any generated `lvs.lvsdb` and `extracted.cir`. Disable optional outputs using `save_report=false` or `save_extracted=false`. Tool or protocol errors fail the task. Use batch mode for the default runtime, or set a shorter runtime within the call limit. Run `python3 test_adapter.py` on Linux for synthetic launcher tests.
