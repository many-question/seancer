# layout.pa-verify-pex@1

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

The site sets `default_mode` to `c` or `rc` (default). Coupling defaults to true. The optional schematic is used for annotation.

```sh
seancer kind layout.pa-verify-pex
seancer run layout.pa-verify-pex@1 --in layout=./cell.gds --in schematic=./ref.sp \
  --set pdk=demo_pdk --set top=TOP --set mode=rc --set coupling=true
seancer result node/tsk_example --fetch all -o ./results
```

Successful extraction requires a nonempty `pex.sp`. Fetch the netlist or `pex.tar.gz` containing both the netlist and the sanitized `pex.json`. The summary reports net and component counts, total capacitance in fF and omitted unmatched net count. The verdict is `none`. Tool or protocol errors fail the task. Use batch mode for the default runtime, or set a shorter runtime within the call limit. Run `python3 test_adapter.py` on Linux for synthetic launcher tests.
