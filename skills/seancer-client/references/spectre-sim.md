# `sim.spectre@1` Circuit Simulation Reference (Spectre 26.1)

This document strictly matches the server-side `sim.spectre` (version `1`, requiring node resource `tool: spectre@26.1`) manifest and adapter implementation. Both `batch` and `call` modes are supported (`service` is unsupported because it holds a `spectre` license). Default resource requests are `cpu = 2`, `memory_mb = 4096`, and `max_runtime_s = 300`, and the required input is `netlist`.

## 1. Parameter Quick Reference and Combination Constraints (All 12 Fields)

`params` enforces `additionalProperties: false` and accepts only the following 12 fields:

| Parameter | Type / Allowed Values | Default | Validation Rules & Behavior |
|---|---|---|---|
| `pdk` | string (`[A-Za-z0-9_.-]{1,128}`) | None (optional) | Server-side logical process name (e.g., site-configured `example180`, `example28`; verify actual names with `seancer servers`). Omit to run self-contained netlists without loading site models |
| `variant` | string (`[A-Za-z0-9_.-]{1,128}`) | Per PDK config | **Requires `pdk`**. Only valid for multi-variant processes (e.g., different voltage/device subsets); passing `variant` to a flat process with no variants returns an error |
| `corner` | string (`[A-Za-z0-9_.-]{1,128}`) | Per PDK (typically `tt`) | **Requires `pdk`**. Logical process corner name (e.g., `tt`, `ss`, `ff`, `sf`, `fs`) |
| `temp` | number (finite float/int) | None (netlist/Spectre default) | Simulation temperature in Celsius (`°C`), injected by the wrapper netlist as `seancer_temp options temp=<temp>` |
| `engine` | `"classic"` \| `"aps"` \| `"spectrex"` | `"classic"` | Solver engine: `classic`, `aps` (`+aps`), or Spectre X (`+preset=<preset>`) |
| `preset` | `"cx"` \| `"ax"` \| `"mx"` \| `"lx"` \| `"vx"` | `"cx"` under `spectrex` | **Allowed only when `engine = "spectrex"` is explicitly specified**; passing `preset` with any other engine is rejected |
| `threads` | integer (`1..64`) | None (single-threaded) | **`classic` allows only omitting `threads` or setting `1`**; under `aps` and `spectrex`, passes `+mt=<threads>` (set `resources.cpu >= threads` to match) |
| `errpreset` | `"liberal"` \| `"moderate"` \| `"conservative"` | None | Applies only to `classic` (sets default `tran` accuracy) and `aps` (`+aps=<errpreset>`); **forbidden when `engine = "spectrex"`** |
| `format` | `"psfxl"` \| `"psfascii"` \| `"psfbin"` \| `"nutbin"` \| `"nutascii"` \| `"sst2"` | `"psfxl"` | Waveform output format (`-format <format>`) |
| `entry` | string (relative path, no `..` or `\`) | Auto-inferred | **Allowed only when `netlist` is a directory or archive**; passing `entry` for a single-file input returns an error |
| `vars` | object `{identifier: number \| string}` | `{}` | Injects top-level `parameters <k>=<v>`. Keys match `^[A-Za-z_][A-Za-z0-9_]*$`; values must be finite numbers, numeric literals with optional unit suffixes (e.g., `"1.8"`, `"500n"`, `"-3e-3"`), or simple identifiers—**arithmetic expressions are not supported** |
| `save_raw` | boolean | `true` | When `true` and exit is clean (or recovered after teardown SIGSEGV), packs non-empty waveforms into `raw.tar.gz` (`outputs.raw_archive`); set `false` to discard waveforms and save quota and archiving time |

- **`call` Mode Runtime Limit Note**: `sim.spectre@1` sets `default_resources.max_runtime_s` to `300`, whereas server-side `call` mode caps are typically `60` seconds (and MCP `mcp.max_wait` defaults to `30` seconds). When using `--mode call` for sub-minute operating-point/DC queries, explicitly lower `--set resources.max_runtime_s=60` (`<= 30` under MCP). Use the default `batch` mode for any longer simulation.

---

## 2. Logical PDK, Variant, and Corner Selection

Available logical `pdk` names, variants, corners, and device model names are maintained by site administrators in server-side `spectre-pdks.json`. Before submitting, inspect `seancer servers` (confirm the target node's `resources` include `tool: spectre@26.1` and the desired `pdk` resource) and `seancer kind sim.spectre@1` to verify node capabilities:

| Process Shape Example | `variant` Value | Common Logical `corner` | Notes |
|---|---|---|---|
| Flat process (e.g., `example180`) | **Must be omitted** | `tt` (default), `ss`, `ff`, `sf`, `fs` (plus optional statistical libraries such as `mc`/`mismatch`) | Resolved directly by `pdk` + `corner`; statistical corners require explicit Monte Carlo sampling in the netlist |
| Multi-variant process (e.g., `example28`) | Site-defined (e.g., `v18` default / `v25`) | `tt` (default), `ss`, `ff`, `sf`, `fs` | Omitting `variant` selects the server-configured `default_variant` |
| *(omitting `pdk`)* | **Must be omitted** | **Must be omitted** | Self-contained netlists with ideal sources, passive RLCs, Verilog-A, or bundled local models |

---

## 3. Netlist Authoring Guidelines and Minimal Runnable Example

1. **Never hardcode server-side PDK `include` paths in netlists**: the server generates an outer wrapper netlist `seancer_run.scs` that assembles sections in the order "site model libraries & `-I` search directories -> `vars` parameters -> `temp` option -> user entry netlist" pointing at server-configured read-only model directories.
2. **Language switching and multi-file entry (`entry`)**: `.scs` files are parsed as Spectre language; `.sp`, `.cir`, and `.spi` automatically switch to `simulator lang=spice` prior to inclusion. When the input is a directory or auto-packed archive and `entry` is omitted, the adapter prefers the entry recorded by client packing, falling back to a unique root `top.scs` / `tb.scs` or single netlist file; if multiple candidate netlists exist, pass `--set entry=tb/top.scs` explicitly (input bundles must not contain symlinks).
3. **`vars` parameter precedence convention**: `vars` are emitted before the user netlist. To override parameters dynamically from the CLI via `--set vars.vdd=0.9`, avoid unconditionally redefining `parameters vdd=...` inside your netlist (or verify the site corner enables `redefinedparams=ignore`), otherwise the netlist statement will overwrite the CLI value.

**Minimal path-free netlist example (`tb_inv.scs`; replace device names for your target process and run with `--set vars.vdd=0.9 --set vars.wn=1u`)**:

```spectre
simulator lang=spectre
global 0

vsup (vdd 0) vsource dc=vdd
vin  (in  0) vsource dc=0.45 type=pulse val0=0 val1=vdd period=2n rise=50p fall=50p width=950p
MP0  (out in vdd vdd) pmos_core w=2u l=30n
MN0  (out in 0   0  ) nmos_core w=wn l=30n
cload (out 0) capacitor c=10f

dcOp dc
tran1 tran stop=4n
save vdd in out MP0:d MN0:d
```

```bash
# Multi-variant process (default variant) + Spectre X 4-thread transient simulation
seancer run sim.spectre@1 --in netlist=./tb_inv.scs \
  --set pdk=example28 --set corner=tt --set temp=27 \
  --set vars.vdd=0.9 --set vars.wn=1u \
  --set engine=spectrex --set preset=cx --set threads=4 --set resources.cpu=4

# Flat-process single-file fast DC query (call mode with explicit max_runtime_s<=60, discard waveforms)
seancer run sim.spectre@1 --mode call --in netlist=./tb_bias.scs \
  --set pdk=example180 --set corner=ss --set temp=125 --set save_raw=false \
  --set resources.max_runtime_s=30
```

---

## 4. Multi-Corner PVT Batch Workflow (`pvt.yaml`) and MCP Invocation Example

Submit a multi-corner sweep atomically with a workflow file (`seancer run -f pvt.yaml --run-id run-pvt-01 --wait 0`):

```yaml
tasks:
  tt_27:
    kind: sim.spectre@1
    inputs: {netlist: ./tb_inv.scs}
    params: {pdk: example28, variant: v18, corner: tt, temp: 27, engine: aps, threads: 2, vars: {vdd: 0.9, wn: 1u}}
    resources: {cpu: 2, memory: 4GiB, max_runtime: 10m}
    labels: {campaign: inv-pvt-1}
  ss_125:
    kind: sim.spectre@1
    inputs: {netlist: ./tb_inv.scs}
    params: {pdk: example28, variant: v18, corner: ss, temp: 125, engine: aps, threads: 2, vars: {vdd: 0.81, wn: 1u}}
    resources: {cpu: 2, memory: 4GiB, max_runtime: 10m}
    labels: {campaign: inv-pvt-1}
  ff_m40:
    kind: sim.spectre@1
    inputs: {netlist: ./tb_inv.scs}
    params: {pdk: example28, variant: v18, corner: ff, temp: -40, engine: aps, threads: 2, vars: {vdd: 0.99, wn: 1u}}
    resources: {cpu: 2, memory: 4GiB, max_runtime: 10m}
    labels: {campaign: inv-pvt-1}
```

Example payload submitted via MCP `seancer_run`:

```json
{
  "run_id": "run-mcp-spectre-01",
  "wait_s": 30,
  "task": {
    "kind": "sim.spectre@1",
    "mode": "batch",
    "inputs": {"netlist": "./design_bundle"},
    "params": {"entry": "tb/top.scs", "pdk": "example28", "variant": "v25", "corner": "tt", "temp": 27, "engine": "aps", "errpreset": "moderate", "threads": 4, "vars": {"vdd25": 2.5}},
    "resources": {"cpu": 4, "memory": "8GiB", "max_runtime": "20m"}
  }
}
```

---

## 5. Log Streaming, Structured `summary`, and Waveform Retrieval

- **Live Logs & Result Summary**: stream `sim.spectre.log` during execution with `seancer logs <handle> --follow`. On success, `verdict` is always `"none"`, and `summary` echoes the configuration along with key diagnostics:
  - `spectre_version` (e.g., `"26.1..."` or `null`), `exit_code` (`0`, or original `139`/`-11` when recovered after a zero-error teardown SIGSEGV, accompanied by `raw_exit_code` and `teardown_sigsegv: true`), `wall_time_s` (measured elapsed seconds);
  - `errors`, `warnings` (error and warning counts parsed from the log), `analyses` (list of executed analysis names, e.g., `["dcOp", "tran1"]`), `raw_files` (number of archived waveform files).
- **Download and Extract Waveforms (`raw_archive`)**:
  - `--fetch auto` only downloads outputs up to `client.auto_fetch` (default `1MiB`); for larger waveform archives, pass `--fetch all` or `--fetch raw_archive` explicitly:
  ```bash
  seancer result "$HANDLE" --fetch all -o ./sim_out
  tar -xzf ./sim_out/raw.tar.gz -C ./sim_out
  ```
  - **Archive Directory Layout**: `raw.tar.gz` always packs Spectre PSF/waveform files under `raw/` (extracting to `./sim_out/raw/`, **not** `sim.raw/`). Point downstream analysis scripts at `<extract_dir>/raw`.

---

### Large-Circuit Noise Waveforms

For large hierarchical circuits, `noise` analyses using `nutascii` still emit per-device noise contributions even with `save=selected`, inflating `raw.tar.gz`. When only total output and input-referred noise are needed, verify `save=lvlpub nestlvl=0` on the `noise` statement to keep required totals without per-device bloat. Prefer binary formats—the default `psfxl`, or `psfbin` / `nutbin`.

When only diagnostics are needed, pass `--set save_raw=false` (this drops `raw` after simulation finishes and does not reduce runtime disk I/O). Fetch selectively with `seancer result "$HANDLE" --fetch log` or `--fetch raw_archive`.

## 6. Common Simulation Error Troubleshooting

| Error Keyword / Status | Cause & Resolution |
|---|---|
| `unknown PDK: ...` / `PDK has no variants` / `variant and corner require pdk` | Typo in `pdk` name; `variant` passed for a flat process with no variants; or `corner`/`variant` supplied without `pdk` |
| `classic only supports threads=1` | `threads > 1` passed under default `engine="classic"`; add `--set engine=aps` or `--set engine=spectrex` for multithreading |
| `Spectre X uses preset instead of errpreset` / `preset requires spectrex` | `errpreset` passed under `spectrex` (use `preset=cx\|ax\|mx\|lx\|vx` instead), or `preset` passed without setting `engine=spectrex` |
| `set entry to select one netlist in the bundle` / `entry requires a directory or archive` | Directory/archive root has multiple netlists with no unique `top.scs`/`tb.scs` (add `--set entry=...`), or `entry` was passed for a single-file netlist |
| `422 unsupported` (`max_runtime_s` exceeded) or MCP `exit_code: 2` | `--mode call` left the default `300s` runtime cap unchanged; switch to `--mode batch`, or set `--set resources.max_runtime_s=60` (`<= 30` under MCP) explicitly |
| `run_failed` (`Spectre exited with status ...`) | Netlist syntax, device name, or convergence error; run `seancer logs <handle> --tail 120` to inspect specific `ERROR (SFE-...)` lines (note that logs may include internal site paths—sanitize before sharing externally) |
