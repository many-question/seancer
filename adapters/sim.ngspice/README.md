# sim.ngspice@1

Run ngspice 47 in batch mode from a Seancer call or batch task. The adapter requires Python 3.9+ and uses only the standard library.

Install `run.py` and `manifest.json` together under a trusted manifest directory. Install the [launcher example](ngspice47-sandbox.example) as an executable at `/usr/local/bin/ngspice47-sandbox` after adapting its runtime path. It uses bubblewrap with private namespaces, read-only models and a writable task directory. Netlists can contain control commands. Reserve direct mode for trusted tests. As with other external adapters, the host-side wrapper runs under the service account.

```toml
[kinds]
manifest_dirs = ["/etc/seancer/kinds.d"]

[[resources]]
type = "tool"
name = "ngspice"
version = "47"
```

Copy [the site example](pdks.example.json) to `/etc/seancer/ngspice-pdks.json`. Replace the synthetic paths, model names and OSDI list. `seancer kind sim.ngspice` shows only logical names and defaults. Updating the file refreshes the catalog on the next lookup.

- Each PDK has an absolute `root`, optional absolute `extra_readonly_dirs`, relative `include_dirs` for sourcepath, trusted single-line `spinit_lines`, optional `osdi` filenames and optional absolute `redact_prefixes`. Use simple path components without spaces or shell punctuation.
- Use `corners` directly or give each variant its own corners. Choose defaults via `default_variant` and `default_corner`. An include with a section emits `.lib`, otherwise it emits `.include`. Optional corner `extra_lines` follow the includes. Use an empty include list or omit the corner and its default for a netlist that selects its own libraries.
- Set the manifest's `NGSPICE_OSDI_DIR` to `/runtime/lib/ngspice` for the example launcher. The adapter writes `.spiceinit` before starting the launcher. An empty value emits bare module names. The launcher also exports the in-sandbox directory.
- Paths are masked in the log. Site paths can still appear in generated input files. Only mount models that the submitting account may read.

```sh
seancer run sim.ngspice@1 --in netlist=./test.cir
seancer run sim.ngspice@1 --in netlist=./design --set entry=top.sp \
  --set pdk=demo_pdk --set corner=tt --set temp=27 --set threads=2 \
  --set vars.bias=5u --set filetype=binary --set raw_mode=archive
seancer result node/tsk_example --fetch raw_archive,log -o ./results
```

Directories and unpacked archives are staged under `_input/`. An explicit entry takes precedence, followed by the selected archive member, then top-level `top.cir`, `tb.cir`, `top.sp`, `tb.sp` in order, or a single supported netlist. Symlinks are rejected.

ngspice skips top-level `.meas` / `.measure` statements in batch mode with `-r`. For measurements alone use `--set raw_mode=none`, which omits `-r`. For both waveforms and measurements, use `run`, `meas` and `write` inside a `.control` block and write the waveform to a top-level `*.raw` file.

The defaults are one thread, binary raw format and gzip archiving. `raw_mode=dir` keeps a local directory reference, `none` discards waveforms after execution, and the legacy `save_raw` switch selects archive or discard. Control-block writes to top-level `*.raw` files are collected without replacing an existing waveform. The summary records up to 200 finite measurement values. Version is null when the simulator omits its banner. Nonzero exits and fatal diagnostics fail the task. For call mode set `--set resources.max_runtime_s=60` or another value within site limits.

Run `python3 test_adapter.py` on Linux for synthetic launcher tests.
