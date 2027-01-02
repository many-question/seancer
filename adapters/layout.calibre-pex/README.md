# layout.calibre-pex · Calibre 2025.2 PEX

Adapter version `1`, supporting `batch` and `call` modes. Default resource request is 16384 MiB memory; `batch` mode is recommended. The local backend sets a 64 GiB virtual address-space limit (`RLIMIT_AS`) for this default. If your server enforces a lower `call` limit, explicitly specify compliant `resources.memory_mb` and `resources.max_runtime_s` values or use `batch`.

## Deployment

Install `manifest.json` and `run.py` from this directory under the server's `manifest_dirs`. Python 3.6+ standard library only is required. Merge the snippet below into `server.toml` (all three Calibre adapters share the same tool resource) and verify with `seancer kind layout.calibre-pex` after restarting:

```toml
[backend]
isolation = "basic"

[kinds]
manifest_dirs = ["/etc/seancer/kinds.d"]

[[resources]]
type = "tool"
name = "calibre"
version = "2025.2"
```

Run `seancerd` as an unprivileged service account whose environment can execute `calibre` (including the required EDA license environment variables). Keep the task workspace on local disk. Four environment variables are configured in the deployed copy of `manifest.json`:

- `CALIBRE_BIN`: Defaults to `calibre`. May be set to an absolute path to the installed Calibre executable (for example `/opt/eda/calibre/bin/calibre`).
- `CALIBRE_WORK_ROOT`: Empty by default, falling back to Python's system temporary directory. Strongly recommended to point to an existing local-disk absolute directory writable by the service account that does not overlap with the task directory or any PDK rule directory.
- `CALIBRE_PDKS_FILE`: Defaults to `/etc/seancer/calibre-pdks.json`. Build an admin-writable catalog modeled on [pdks.example.json](./pdks.example.json).
- `CALIBRE_ALLOW_CUSTOM_RULE`: Defaults to `true`, allowing a single custom `--in rule_file=custom.rule` instead of `pdk` and `rule`. Note that custom TVF decks can execute arbitrary Tcl code; set this to `false` on deployments that only permit vetted site rules.
- `CALIBRE_ALLOW_SVRF_OVERRIDES`: Defaults to `true`, independently controlling safe allowlisted `defines`, `variables`, and `svrf_overrides` (can also be opted in/out per rule via `"allow_svrf_overrides"` in `calibre-pdks.json` and advertised in `--catalog`).

## Rules and Inputs

Each PDK entry specifies an existing absolute `root` directory (recommended read-only to the service account). This adapter reads only `pex.rules` and falls back to `pex.default_rule` when `rule` is omitted. `file` points to a regular file under `root`. Metal stacks, check subsets, and RC corners remain static rule names; when SVRF overrides are enabled, requests may supply allowlisted `defines`, `variables`, and single-line `svrf_overrides` (covering common, LVS `-phdb`, and PEX reduction/extract filters while blocking file/path/I/O, `INCLUDE`, `DRC/ERC CHECK TEXT`, `PEX NETLIST`, `PEX GROUND`, and TVF/Tcl escapes). Arbitrary CLI flags remain disallowed.

Each PDK may optionally set `"redact_prefixes": ["/home/"]` to scrub historical paths echoed by Calibre. When provided, the array must be non-empty and every entry must start with `/` without control characters. Full paths beginning with these prefixes are replaced with `[site]` in live and saved logs, while relative paths and unconfigured prefixes such as `/opt/` remain untouched. Native report files are kept unmodified.

All inputs are single files staged into `_input/` inside the private scratch directory. Layout filenames or archive entries ending in `.oas` or `.oasis` (case-insensitive) are detected as OASIS; all others default to GDSII. Override explicitly with `--set format=gdsii` or `--set format=oasis`. Required `top` allows 1–256 ASCII characters from `[A-Za-z0-9_.+-]`. `threads` defaults to `1` (`1..64`); request matching `resources.cpu` for multi-threaded runs. Optional `"window": [0, 0, 100, 100]` and `"window_clip": true` can be passed in task parameters; omitting `window` preserves any window defined in the rule deck.

The working rule copy rewrites top-level I/O directives, optional `ground` / `ground_export` reference-net settings, and three-zone SVRF overrides (Zone 1 macros/variables, Zone 2 singleton in-place replacement, Zone 3 additive statements and `PEX NETLIST GLOBAL NETS`). `#ENCRYPT ... #ENDCRYPT` blocks are preserved byte-for-byte. Ensure internal `INCLUDE` references resolve from the private scratch directory and keep overridden I/O directives in the unencrypted top-level file.

Each run creates a `0700` `seancer-calibre-*` scratch directory under `CALIBRE_WORK_ROOT`. Staged inputs, localized decks, and intermediate files stay in that scratch directory while logs stream live; on completion, approved outputs are copied and atomically renamed into the task directory. The scratch directory is cleaned up on normal exit, errors, and `SIGTERM` (`SIGKILL` cannot run cleanup hooks and may leave stale scratch directories behind). Restrict access to native reports according to site policy.

Rolling script updates can be pushed with `seancer-ops deploy adapter` pointing `adapter_dir` to this adapter (updates only `run.py` by default; pass `--with-manifest` and run `seancer-ops service reload` when manifest parameters or env defaults change).

`schematic` is a SPICE/CDL netlist and `schematic_top` defaults to `top`. Optional input `hcell` specifies hierarchy cell correspondence. Each rule entry may configure `source_added` relative to `root`; missing `.subckt` definitions (deduplicated case-insensitively) are inserted before `.END` in the staged schematic copy. `svdb/` is removed by default; pass `--set save_svdb=true` to archive non-empty SVDB contents into `svdb.tar.gz`.

## Submission and Results

```sh
seancer run layout.calibre-pex --mode batch --in layout=cell.gds --in schematic=cell.cdl --set top=TOP --set pdk=example28 --set extract=rcc --wait 0
seancer logs "$HANDLE" --follow
seancer result "$HANDLE" --fetch all -o out
```

PHDB uses optional `hcell`, PDB uses optional `xcell` configured relative to `root` in the rule entry, and FMT emits the primary extracted netlist. `extract` accepts `c`, `rc`, or `rcc` (default). `netlist_format` defaults to `spice` (both `spice` and `hspice` emit HSPICE-format `pex.netlist`), and also supports `dspf` (`pex.dspf`) or `spef` (`pex.spef`).

Unqualified `PEX NETLIST` statements always target the primary netlist. `extract=c` runs `-xrc -fmt -c` to emit the `LUMPED` primary netlist, while `rc` and `rcc` run `-xrc -fmt -all` to emit the `DISTRIBUTED` primary netlist. Non-primary branches and `SIMPLE` statements are redirected to separate temporary filenames while preserving their original format tokens and trailing options. When `ground` is provided (`0` is normalized to `"0"` and quoted as `GROUND "0"`, as are non-identifier names such as `gnd!`), both `DISTRIBUTED` and `LUMPED` (or the unqualified primary statement) are updated consistently in place without affecting LVS/PHDB power/ground classification. Optional `ground_export="global"` emits `PEX NETLIST GLOBAL NETS <effective>` for SPICE/HSPICE/DSPF after verifying `<effective>` is not `"0"` and does not match any existing `schematic_top` port in the staged schematic (including `source_added`). For `netlist_format="spef"`, incompatible `RCNAMED` is stripped from the rewritten primary `PEX NETLIST` line.

Whether `dspf` or `spef` is accepted still depends on any other format-specific options on the rule deck's primary `PEX NETLIST` line (such as `MASK DIRECT`).

Combined three-stage logs are written to `layout.calibre-pex.log`. Failure in any stage or an empty primary netlist fails the task with `run_failed`. On success `verdict="none"`, delivering the primary netlist, `pex.tar.gz` (containing the primary netlist plus sidecar `.pex`/`.pxi` files), and `lvs.rep` when produced. `summary` includes `archive_files`, `svrf_overridden`, and `reference_net` (`requested`, `deck_default`, `effective`, `export`, `binding`, `self_cap_count`, `warnings`) measured directly from the generated output netlist and companion files under a bounded scan budget (`port`, `global`, `node_0`, `implicit_ground`, `floating_internal`, `unused`, or `unknown`).

On Linux, run `python3 test_adapter.py -v` or `CGO_ENABLED=0 go test -count=1 ./adapters/layout.calibre-pex` from the repository root. Tests use a mock `calibre` script and require no license.
