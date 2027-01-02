# layout.calibre-drc · Calibre 2025.2 DRC

Adapter version `1`, supporting `batch` and `call` modes. Default resource request is 8192 MiB memory; `batch` mode is recommended. The local backend sets a 32 GiB virtual address-space limit (`RLIMIT_AS`) for this default. If your server enforces a lower `call` limit, explicitly specify compliant `resources.memory_mb` and `resources.max_runtime_s` values or use `batch`.

## Deployment

Install `manifest.json` and `run.py` from this directory under the server's `manifest_dirs`. Python 3.6+ standard library only is required. Merge the snippet below into `server.toml` (all three Calibre adapters share the same tool resource) and verify with `seancer kind layout.calibre-drc` after restarting:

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

Each PDK entry specifies an existing absolute `root` directory (recommended read-only to the service account). This adapter reads only `drc.rules` and falls back to `drc.default_rule` when `rule` is omitted. `file` points to a regular file under `root`. Metal stacks, check subsets, and RC corners remain static rule names; when SVRF overrides are enabled, requests may supply allowlisted `defines` (case-sensitive `#DEFINE`/`#UNDEFINE`), `variables` (`VARIABLE`, with strings quoted), and single-line `svrf_overrides` (blocking file/path/I/O, `INCLUDE`, `DRC CHECK TEXT`, `ERC CHECK TEXT`, and TVF/Tcl escapes). Arbitrary CLI flags remain disallowed.

The working rule copy rewrites top-level I/O directives and applies three-zone SVRF overrides (Zone 1 macros/variables at file top or first `tvf::VERBATIM {`, Zone 2 singleton in-place replacement, Zone 3 additive statements at EOF or before the last `tvf::VERBATIM` closing `}`). `#ENCRYPT ... #ENDCRYPT` blocks are preserved byte-for-byte. Overrides target the SVRF stage and do not inject Stage-1 Tcl `set` code outside `tvf::VERBATIM`. Ensure internal `INCLUDE` references resolve from the private scratch directory and keep overridden I/O directives in the unencrypted top-level file.

Each run creates a `0700` `seancer-calibre-*` scratch directory under `CALIBRE_WORK_ROOT`. Staged inputs, localized decks, and intermediate files stay in that scratch directory while logs stream live; on completion, approved outputs are copied and atomically renamed into the task directory. The scratch directory is cleaned up on normal exit, errors, and `SIGTERM` (`SIGKILL` cannot run cleanup hooks and may leave stale scratch directories behind). Restrict access to native reports according to site policy.

Rolling script updates can be pushed with `seancer-ops deploy adapter` pointing `adapter_dir` to this adapter (updates only `run.py` by default; pass `--with-manifest` and run `seancer-ops service reload` when manifest parameters or env defaults change).

## Submission and Results

```sh
seancer run layout.calibre-drc --mode batch --in layout=cell.gds --set top=TOP --set pdk=example28 --set rule=cell --wait 0
seancer logs "$HANDLE" --follow
seancer result "$HANDLE" --fetch all -o out
```

`hier` defaults to `true`. Logs are written to `layout.calibre-drc.log`. When Calibre exits `0` and both summary totals in `drc.sum` are valid, zero violations yield `verdict="pass"` and positive violations yield `verdict="fail"`, listing up to 200 violated rules sorted descending by count. `summary.svrf_overridden` records whether any override parameter was supplied (and emits a warning if `rulechecks_executed == 0` under active overrides). Non-empty `drc.db` is retained by default and deleted when `save_rdb=false`. Execution failures or invalid reports fail the task with `run_failed`.

When `verdict="fail"`, the task state is still `succeeded`; the CLI exits with code `7` and `seancer result --fetch all` remains available to download reports.

On Linux, run `python3 test_adapter.py -v` or `CGO_ENABLED=0 go test -count=1 ./adapters/layout.calibre-drc` from the repository root. Tests use a mock `calibre` script and require no license.
