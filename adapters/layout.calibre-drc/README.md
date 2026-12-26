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

## Rules and Inputs

Each PDK entry specifies an existing absolute `root` directory (recommended read-only to the service account). This adapter reads only `drc.rules` and falls back to `drc.default_rule` when `rule` is omitted. `file` points to a regular file under `root`. Metal stacks, check subsets, and RC corners are pre-frozen by administrators as distinct static rule names; requests cannot inject macros, variables, network flags, or arbitrary CLI options.

Each PDK may optionally set `"redact_prefixes": ["/home/"]` to scrub historical paths echoed by Calibre. When provided, the array must be non-empty and every entry must start with `/` without control characters. Full paths beginning with these prefixes are replaced with `[site]` in live and saved logs, while relative paths and unconfigured prefixes such as `/opt/` remain untouched. Native report files are kept unmodified.

All inputs are single files staged into `_input/` inside the private scratch directory. Layout filenames or archive entries ending in `.oas` or `.oasis` (case-insensitive) are detected as OASIS; all others default to GDSII. Override explicitly with `--set format=gdsii` or `--set format=oasis`. Required `top` allows 1–256 ASCII characters from `[A-Za-z0-9_.+-]`. `threads` defaults to `1` (`1..64`); request matching `resources.cpu` for multi-threaded runs. Optional `"window": [0, 0, 100, 100]` and `"window_clip": true` can be passed in task parameters; omitting `window` preserves any window defined in the rule deck.

The working rule copy rewrites only standalone top-level I/O directives. Missing directives are prepended to SVRF decks or inserted at the start of the first `tvf::VERBATIM {` block in TVF decks. `#ENCRYPT ... #ENDCRYPT` blocks are preserved byte-for-byte. Ensure internal `INCLUDE` references resolve from the private scratch directory and keep overridden I/O directives in the unencrypted top-level file.

Each run creates a `0700` `seancer-calibre-*` scratch directory under `CALIBRE_WORK_ROOT`. Staged inputs, localized decks, and intermediate files stay in that scratch directory while logs stream live; on completion, approved outputs are copied and atomically renamed into the task directory. The scratch directory is cleaned up on normal exit, errors, and `SIGTERM` (`SIGKILL` cannot run cleanup hooks and may leave stale scratch directories behind). Restrict access to native reports according to site policy.

Rolling script updates can be pushed with `seancer-ops deploy adapter` pointing `adapter_dir` to this adapter (updates only `run.py` by default).

## Submission and Results

```sh
seancer run layout.calibre-drc --mode batch --in layout=cell.gds --set top=TOP --set pdk=example28 --set rule=cell --wait 0
seancer logs "$HANDLE" --follow
seancer result "$HANDLE" --fetch all -o out
```

`hier` defaults to `true`. Logs are written to `layout.calibre-drc.log`. When Calibre exits `0` and both summary totals in `drc.sum` are valid, zero violations yield `verdict="pass"` and positive violations yield `verdict="fail"`, listing up to 200 violated rules sorted descending by count. Non-empty `drc.db` is retained by default and deleted when `save_rdb=false`. Execution failures or invalid reports fail the task with `run_failed`.

When `verdict="fail"`, the task state is still `succeeded`; the CLI exits with code `7` and `seancer result --fetch all` remains available to download reports.

On Linux, run `python3 test_adapter.py -v` or `CGO_ENABLED=0 go test -count=1 ./adapters/layout.calibre-drc` from the repository root. Tests use a mock `calibre` script and require no license.
