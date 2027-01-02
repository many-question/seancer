# sim.spectre · Spectre 26.1

Adapter version `1`, supporting both `batch` and `call` modes. Default resource request is 2 CPU cores, 4096 MiB memory, and 300 seconds runtime. Netlists execute inside the task directory. When `pdk` is omitted, no model catalog is read and self-contained netlists can run directly.

## Deployment

Install `manifest.json` and `run.py` from this directory together on the server, for example under `/etc/seancer/kinds.d/sim.spectre/`. Python 3.6+ standard library only is required. Do not load the identically named SDK example at the same time. Merge the following sections into `server.toml` and restart `seancerd`:

```toml
[server]
data_root = "/var/lib/seancer"

[backend]
type = "local"
isolation = "basic"

[kinds]
enable_builtin_py_run = false
manifest_dirs = ["/etc/seancer/kinds.d/sim.spectre"]

[[resources]]
type = "tool"
name = "spectre"
version = "26.1"
```

Run `seancerd` under a dedicated unprivileged service account whose environment can invoke `spectre` (including the required EDA license environment variables). Keep the task workspace on local disk and make PDK model directories read-only to the service account.

Configure the following environment variables in the deployed copy of `manifest.json` under `env`. Never commit site-private configurations to the repository.

- `SPECTRE_BIN`: Defaults to `spectre`. May be set to an absolute path to the installed Spectre binary (for example `/opt/eda/bin/spectre`).
- `SPECTRE_PDKS_FILE`: Defaults to `/etc/seancer/spectre-pdks.json`. Must be readable by the service account and writable only by administrators.

## Server-Side Model Mapping

See [pdks.example.json](./pdks.example.json). The top-level JSON object maps logical PDK names to PDK definitions. Requests select models strictly by logical key. Each PDK entry supports:

| Field | Description |
| --- | --- |
| `root` | Required existing absolute directory, recommended to be read-only to the service account. |
| `include_dirs` | Optional array of relative subdirectories appended as `-I<dir>` after `-I_input`. Each directory must be joined directly to `-I`; splitting `-I` and `<dir>` into two arguments triggers `SPECTRE-132`. |
| `default_corner`, `corners` | Flat PDK layout where `corners` maps logical corner names to corner definitions. |
| `default_variant`, `variants` | Multi-variant PDK layout. Each variant defines its own `default_corner` and `corners`, inheriting the PDK-level `default_corner` if omitted. |

Requested `variant` and `corner` values take precedence; when omitted, the corresponding default must be configured. Each corner's `includes` is an ordered array of objects with a `file` path relative to `root` and an optional `section`. Resolved files and search directories must stay inside `root` (absolute paths and `..` are rejected). Optional `extra_lines` is an administrator-controlled array of single-line strings written after model includes (for example parameter redefinition options). Logical names allow only ASCII letters, digits, `_`, `.`, and `-`.

## Submission and Results

```sh
seancer run sim.spectre --mode batch --in netlist=tb.scs --wait 0
seancer run sim.spectre --mode batch --in netlist=./bundle --set entry=tb/top.scs \
  --set pdk=example28 --set corner=tt --set temp=27 --set vars.width=1u \
  --set engine=aps --set threads=2 --set errpreset=moderate --wait 0
seancer run sim.spectre --mode call --in netlist=tb.scs --set resources.max_runtime_s=60
seancer logs "$HANDLE" --follow
seancer result "$HANDLE" --fetch auto -o out
seancer result "$HANDLE" --fetch all -o full
```

Set `HANDLE` to the `server/id` returned at submission. The default server `call` runtime limit is 60 seconds, so override `resources.max_runtime_s` as shown above or raise the server limit; use `batch` for longer simulations.

- Single files, directories, and unpacked archives are copied into `_input/` inside the task directory rather than mounting user directories directly. Only regular files and directories are accepted; symlinks are rejected. When the client auto-packs a netlist bundle, the server passes `SEANCER_INPUT_REFS` with original filenames and archive entries so the adapter copies the full bundle and preserves relative includes. For directory inputs, pass `entry` explicitly; when omitted, the adapter picks a unique top-level `top.scs` or `tb.scs`, or requires a single supported netlist at the bundle root. `.sp`, `.spi`, and `.cir` switch to SPICE language; `.scs` uses Spectre syntax.
- The wrapper netlist emits `vars` and Celsius `temp` after model includes and before the user entry netlist. Variable names must be ASCII identifiers; values may be finite numbers, numeric literals with unit suffixes, or simple identifiers (arbitrary expressions are rejected). If the user netlist redefines the same parameter names, ensure the model and netlist redefinition policy is explicit.
- `classic` adds no engine flag by default and accepts only omitted `threads` or `threads=1`. Its `errpreset` sets the default transient accuracy via `+paramdefault` (explicit netlist settings take precedence). `aps` passes `+aps` or `+aps=<errpreset>`, `aps++` passes `++aps` or `++aps=<errpreset>`, and both accept optional `postlayout=default|hpa|upa|legacy|legacy_rf` and `rcnet_fmax` (GHz, requiring `postlayout`). Spectre X uses `engine=spectrex` with `preset=cx|ax|mx|lx|vx` (default `cx`), optional `postlpreset=cx|ax|mx|lx|vx`, and rejects `errpreset`. For `aps`, `aps++`, and `spectrex`, explicit `threads=1..64` passes `+mt=N`; request matching `resources.cpu`.
- `format` defaults to `psfxl` and also supports `psfascii`, `psfbin`, `nutbin`, `nutascii`, and `sst2`. By default non-empty waveform files or directories are archived into `raw_archive` (`raw.tar.gz`) and the raw copy is removed afterwards. Setting `save_raw=false` discards waveforms at the end of simulation. Reserve sufficient disk space for staged inputs, waveforms, and compression.
- Combined stdout and stderr stream to `sim.spectre.log`, masking the selected PDK `root`, `extra_readonly_dirs`, and optional absolute `redact_prefixes` as `[site]`. See [deploy/spectre-pdks.example.json](../../deploy/spectre-pdks.example.json). Inspect logical choices with `seancer kind sim.spectre`. Both outputs are regular files (or `raw_dir` when `raw_mode=dir`); `--fetch auto` obeys the client size threshold and skips directory outputs, so use `--fetch all` or `--fetch raw_archive` for large archives and unpack with `tar -xzf full/raw.tar.gz`.
- On success `verdict=none`, and `summary` records logical model selections, run options, simulator version (`null` if unrecognized), error/warning counts, analysis names, wall-clock duration, and archived file count.
- A teardown SIGSEGV (exit `139` or `-11`) is recoverable only after a clean zero-error completion with no subsequent errors. Before applying any `raw_mode`, the adapter verifies the PSF `logFile` (up to 4 MiB) and requires at least one referenced data file. Every referenced file must be local, nonempty, and regular, with no symlinks. For `psfascii`, each file must also start with `HEADER` and end with `END`. For `psfxl` and `psfbin`, this is a structural check only without decoding binary samples. Other formats cannot recover.
- A recovered task preserves `exit_code` and `raw_exit_code`, sets `teardown_sigsegv=true` and `waveform_verified=true`, and logs the recovery notice. Normal exits omit recovery fields. Failed checks fail the task with `run_failed` and record the reason in the log. Keep `LimitCORE=0` in the [systemd unit](../../deploy/seancerd.service) to avoid accumulating core files. Raw logs and wrapper netlists may contain site paths—sanitize before sharing externally.

## Testing

From the repository root on Linux, run `CGO_ENABLED=0 go test -count=1 ./adapters/sim.spectre`. The test suite uses placeholder models and a mock `spectre` script to verify parameter validation, live streaming output, waveform archiving, and end-to-end CLI upload/download against a loopback server without requiring Spectre or a license.

For simulator flag references, see [Cadence APS Performance Tuning](https://community.cadence.com/cadence_blogs_8/b/cic/posts/spectre-optimizing-spectre-aps-performance) and [Dynamically Changing Spectre X Solver Settings](https://community.cadence.com/cadence_blogs_8/b/cic/posts/dynamically-changing-spectre-x-solver-settings).

### Large-Circuit Noise Waveforms

For large hierarchical circuits, `noise` analyses using `nutascii` still emit per-device noise contributions even when `save=selected` is set, inflating `raw.tar.gz`. When only total output and input-referred noise are needed, verify `save=lvlpub nestlvl=0` on the `noise` statement to keep required totals while avoiding per-device output bloat. Prefer binary waveform formats—the default `psfxl`, or `psfbin` / `nutbin`.

When only diagnostics are needed, set `--set save_raw=false` (note this removes `raw` after simulation finishes and does not reduce runtime disk I/O). Fetch selectively with `seancer result "$HANDLE" --fetch log` or `--fetch raw_archive`.

### Retention, Live Reads, and Checkpoint Recovery

`raw_mode` defaults to `archive`. Choose `dir` to retain an unpacked waveform directory (`outputs.raw_dir`) for same-server [post.waveform](../post.waveform/README.md), or `none` to discard waveforms. Single-file formats require `archive` or `none`. Legacy `save_raw=true|false` maps to `archive`/`none` when `raw_mode` is omitted; conflicting combinations are rejected.

Positive `flushtime` (seconds) and integer `flushpoints` write transient flush defaults via `+paramdefault` (explicit netlist settings take precedence). `checkpoint=true` supplies `+checkpoint -savestate`, optionally with `ckptclock_s` in seconds, and forwards `SIGTERM` for a best-effort flush. Pass an earlier `.ckpt` file via `--in checkpoint=...` to resume with explicit `+recover=./_input/recover.ckpt`; a resumed `raw0/` replaces an empty or checkpoint-only `raw/`, and the latest non-empty restart file is preserved as `outputs.checkpoint` (`checkpoint.ckpt`) independently of waveform retention.
