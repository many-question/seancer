# Calibre 2025.2 Layout Verification Reference (`layout.calibre-{drc,lvs,pex}@1`)

This document strictly matches the server-side `layout.calibre-drc@1`, `layout.calibre-lvs@1`, and `layout.calibre-pex@1` manifests and adapter implementations (all requiring node resource `tool: calibre@2025.2`).

## 1. Core Positioning, Rule Boundaries, and Default Resources

- **Static Site Rule Catalog (`pdk` + `rule`) & Allowlisted Overrides**: multi-metal stacks (e.g., `1p9m`), check categories (e.g., `cell` / `chip`), and RC parasitic corners (e.g., `typical` / `cworst` / `rcworst`) remain pre-frozen as static `rule` entries under each `pdk`. When `CALIBRE_ALLOW_SVRF_OVERRIDES` is enabled (check `seancer kind <kind> --json` for `svrf_overrides_allowed`), clients may pass structured `defines`, `variables`, and single-line allowlisted `svrf_overrides` (applying three-zone rewriting while blocking file/path/I/O, `INCLUDE`, `DRC/ERC CHECK TEXT`, `PEX NETLIST`, `#ENCRYPT`, and TVF/Tcl escapes). Arbitrary SVRF/TVF injection and undocumented CLI flags remain prohibited.
- **Custom Rule File (`inputs.rule_file`) Governance**: `params.pdk` and `--in rule_file=<deck>` are **strictly mutually exclusive** (`params.rule` requires `pdk`). Uploading a single custom SVRF/TVF rule file is only permitted when `pdk` is omitted AND the server explicitly sets `CALIBRE_ALLOW_CUSTOM_RULE="true"`; on locked-down production nodes where this is `"false"`, submissions omitting `pdk` are rejected outright.
- **Modes and Default Resources (`batch` Mode Strongly Recommended)**: the three adapters consume `calibre-drc`, `calibre-lvs`, and `calibre-pex` licenses respectively and support only `batch` and `call` modes (`service` is unsupported):

| Task Kind | Default `cpu` | Default `memory_mb` | Default `max_runtime_s` | Mode Recommendation |
|---|---:|---:|---:|---|
| `layout.calibre-drc@1` | `2` | `8192` (8 GiB) | `600` (10 min) | Prefer default `batch` (`call` default runtime cap is only `60s`) |
| `layout.calibre-lvs@1` | `2` | `16384` (16 GiB) | `600` (10 min) | **Must use `batch`** (default memory and runtime exceed `call` default caps of `8192 MiB` / `60s`) |
| `layout.calibre-pex@1` | `2` | `16384` (16 GiB) | `1800` (30 min) | **Must use `batch`** (three-stage extraction runtime and memory exceed `call` default caps) |

---

## 2. Complete Inputs (`inputs`) and Parameters (`params`) Reference

### 2.1 Input Slots (`inputs`)

Every input must resolve to a **single regular file** (referencing a single entry inside an archive extracts that file; passing a directory or symlink directly returns an error):

| Input Name | Applicable Kinds | Required | Description |
|---|---|---|---|
| `layout` | DRC / LVS / PEX | Yes | GDSII (`.gds` / `.gds2`) or OASIS (`.oas` / `.oasis`) layout file |
| `schematic` | LVS / PEX | Yes | SPICE / CDL netlist file. If the selected static `rule` configures a site `source_added` file, the adapter automatically inserts missing `.subckt ... .ends` definitions by subcircuit name (case-insensitive) before `.END` |
| `hcell` | LVS / PEX | No | Hierarchical cell correspondence file (passed via `-hcell`) |
| `rule_file` | DRC / LVS / PEX | No | Single custom SVRF/TVF rule file; **usable only when `pdk` is omitted and the server permits custom rules** |

### 2.2 Parameter Quick Reference (`params`, with `additionalProperties: false`)

| Parameter | Applicable Kinds | Type / Allowed Values | Default | Validation Rules & Behavior |
|---|---|---|---|---|
| `top` | DRC / LVS / PEX | string (`^[A-Za-z0-9_.+-]{1,256}$`) | None (**required**) | Top-level layout cell name (`LAYOUT PRIMARY`) |
| `pdk` | DRC / LVS / PEX | string (`^[A-Za-z0-9_.-]{1,128}$`) | None (optional) | Site logical process name (e.g., `example28`, `example180`); mutually exclusive with `inputs.rule_file` |
| `rule` | DRC / LVS / PEX | string (`^[A-Za-z0-9_.-]{1,128}$`) | Section `default_rule` for the PDK | **Requires `pdk`**. Selects a pre-configured static rule under the PDK (e.g., metal stack, check suite, or RC corner) |
| `format` | DRC / LVS / PEX | `"gdsii"` \| `"oasis"` | Auto-detected by suffix | When omitted, selects `"oasis"` if the input filename or archive entry ends with `.oas` / `.oasis` (case-insensitive); otherwise `"gdsii"` |
| `threads` | DRC / LVS / PEX | integer (`1..64`) | `1` | Appends `-turbo <threads>` when `> 1`; set `--set resources.cpu=<threads>` to match |
| `window` | DRC / LVS / PEX | number[4] (`[x1, y1, x2, y2]`) | None (full layout) | 4 finite numbers satisfying `x1 < x2` and `y1 < y2`; overrides `LAYOUT WINDOW` in the rule |
| `window_clip` | DRC / LVS / PEX | boolean | `false` | **Requires `window`**. When `true`, also emits `LAYOUT WINDOW CLIP YES` |
| `hier` | **DRC / LVS only** | boolean | `true` | Passes `-hier` when `true` (**note: `layout.calibre-pex@1` has no `hier` parameter**; passing it fails with an unknown-parameter error) |
| `save_rdb` | **DRC only** | boolean | `true` | Publishes `outputs.rdb` when `true` and generated `drc.db` is non-empty; deletes it when `false` |
| `schematic_top` | **LVS / PEX only** | string (`^[A-Za-z0-9_.+-]{1,256}$`) | Same as `top` | Top-level schematic subcircuit name (`SOURCE PRIMARY`) |
| `save_svdb` | **LVS / PEX only** | boolean | `false` | Packs and publishes `outputs.svdb_archive` (`svdb.tar.gz`) when `true` and `svdb/` is non-empty |
| `extract` | **PEX only** | `"rcc"` \| `"rc"` \| `"c"` | `"rcc"` | Extraction mode: `c` (lumped/coupling capacitance `-c`), `rc` (distributed R + ground C `-rc`), `rcc` (distributed R + ground & coupling C `-rcc`) |
| `netlist_format` | **PEX only** | `"spice"` \| `"hspice"` \| `"dspf"` \| `"spef"` | `"spice"` | Both `"spice"` and `"hspice"` emit Calibre `HSPICE`-format `pex.netlist`; `"dspf"` emits `pex.dspf`; `"spef"` emits `pex.spef`. When targeting `"spef"`, incompatible `RCNAMED` is automatically stripped from the primary `PEX NETLIST` line; other format-specific deck suffixes (such as `MASK DIRECT`) may still cause Calibre to reject `"spef"` / `"dspf"` |
| `ground` | **PEX only** | string (`^[A-Za-z0-9_.+!-]{1,256}$`) or integer `0` | Rule deck default | Overrides the formatter reference net on `DISTRIBUTED` + `LUMPED` (or mode-less primary) `PEX NETLIST` declarations without altering LVS/PHDB power/ground classification. Integer `0` normalizes to `"0"` and emits `GROUND "0"`; non-identifier names (e.g., `gnd!`) are quoted automatically |
| `ground_export` | **PEX only** | `"none"` \| `"global"` | `"none"` | `"global"` emits `PEX NETLIST GLOBAL NETS <effective>` (SPICE/HSPICE/DSPF only; rejects `"spef"`, `"0"`, ambiguous conditional deck defaults without explicit `ground`, and any net matching an existing `schematic_top` port in the staged schematic) |
| `defines` | DRC / LVS / PEX | object (≤ 64 entries) | None | Case-sensitive SVRF preprocessor overrides: `true` → `#DEFINE K`, `false` → `#UNDEFINE K` (stripping unconditional top-level defaults of the same name), number/token → `#DEFINE K V` |
| `variables` | DRC / LVS / PEX | object (≤ 64 entries) | None | SVRF `VARIABLE` overrides (replaced in place if declared at top level; strings are always double-quoted to prevent internal variable dereferencing) |
| `svrf_overrides` | DRC / LVS / PEX | string or string[] (≤ 64 lines) | None | Single-line allowlisted SVRF directives (e.g., `DRC MAXIMUM RESULTS 500`, `LVS RECOGNIZE GATES NONE`, `PEX REDUCE ANALOG YES`). Single strings normalize to a 1-element list for shell-friendly `--set`. Rejects paths, `INCLUDE`, `DRC/ERC CHECK TEXT`, `PEX NETLIST`, `#DEFINE`/`VARIABLE`, and TVF/Tcl escapes |

---

## 3. Outputs, Verdict Semantics (`verdict`), and Exit Codes

Both streamed and persisted server logs automatically redact site rule directories, private temporary directories, and `redact_prefixes` to `[site]` (native report files retain the raw tool text):

### 3.1 DRC (`layout.calibre-drc@1`)

- **Output Slots**: `summary` (`drc.sum`), `rdb` (`drc.db`, when `save_rdb=true` and non-empty), `log` (`layout.calibre-drc.log`).
- **Verdict & Structured `summary`**: parses `drc.sum` to extract `rulechecks_executed`, `violations_total`, `by_rule` (up to the top 200 entries sorted descending by violation count: `[{"rule", "violations"}]`), `svrf_overridden`, `calibre_version`, `exit_code`, and `duration_s` (plus `warnings` if `rulechecks_executed == 0` under active overrides):
  - `violations_total == 0` -> `verdict = "pass"` (CLI exit code `0`);
  - `violations_total > 0` -> task `state` is still `"succeeded"`, while `verdict = "fail"` (**CLI exit code `7`**); both `drc.sum` and `drc.db` are produced normally and can be downloaded via `seancer result <handle> --fetch all` for debugging.

### 3.2 LVS (`layout.calibre-lvs@1`)

- **Output Slots**: `report` (`lvs.rep`), `log` (`layout.calibre-lvs.log`), plus when present `erc_summary` (`erc.sum`), `erc_rdb` (`erc.db`), and `svdb_archive` (`svdb.tar.gz`) when `save_svdb=true`.
- **Three Comparison States & Exit Codes**: parses the overall result following the `OVERALL COMPARISON RESULTS` header in `lvs.rep`:
  - `CORRECT` (Calibre exits `0`) -> `summary.status = "correct"`, `verdict = "pass"` (CLI exit code `0`);
  - `INCORRECT` (Calibre exits `0`) -> `summary.status = "incorrect"`, `verdict = "fail"` (CLI exit code `7`);
  - `NOT COMPARED` (Calibre exits `0` **or exit code `4`**) -> `summary.status = "not_compared"`, `verdict = "fail"` (CLI exit code `7`). Even if an unmatched top cell or severely missing ports trigger Calibre exit code `4`, the task still converges cleanly to `succeeded` + `verdict="fail"`, ensuring engineers can retrieve `lvs.rep` via `seancer result --fetch` to diagnose the root cause (other non-zero exit codes or a missing overall verdict are marked `failed` / `run_failed`).

### 3.3 PEX (`layout.calibre-pex@1`)

- **Three-Stage Sequential xRC Execution**: runs sequentially in a single job, logging `=== PHDB ===`, `=== PDB ===`, and `=== FMT ===` section dividers (a non-zero exit code in any stage or an empty primary netlist marks the task `run_failed`):
  1. `phdb`: `calibre -xrc -phdb [-turbo N] [-hcell ...] seancer_pex.rule`
  2. `pdb`: `calibre -xrc -pdb -<extract> [-turbo N] [-xcell ...] seancer_pex.rule`
  3. `fmt`: when `extract="c"`, runs `calibre -xrc -fmt -c` (rewriting the primary `LUMPED` netlist line); when `extract="rc"` or `"rcc"`, runs `calibre -xrc -fmt -all` (rewriting the primary `DISTRIBUTED` netlist line; any secondary `DISTRIBUTED`/`LUMPED`/`SIMPLE` lines in the deck are automatically rewritten to `pex.<mode>.out` to avoid collisions).
- **Output Slots & `summary`**: `verdict` is always `"none"` on success; `summary` includes `stages` (`[{stage, exit_code, duration_s}]`), `archive_files`, `netlist_bytes`, `svrf_overridden`, `reference_net`, `calibre_version`, and `duration_s`. `reference_net` (`requested`, `deck_default`, `effective`, `export`, `binding`, `self_cap_count`, `warnings`) is measured directly from the generated output netlist and local companion files under bounded scan limits (`port`, `global`, `node_0`, `implicit_ground`, `floating_internal`, `unused`, or `unknown`). Produces `netlist` (`pex.netlist` / `pex.dspf` / `pex.spef`), `pex_archive` (`pex.tar.gz`), `log` (`layout.calibre-pex.log`), and optional `lvs_report` (`lvs.rep`) and `svdb_archive` (`svdb.tar.gz`).
- **HSPICE / SPICE Companion File Rule**: under the default `netlist_format="spice"` (or `"hspice"`), the main netlist `pex.netlist` references sibling companion files generated in the same directory via `.include` (such as `pex.netlist.pex` and `pex.netlist.<TOP>.pxi`). All companion files are packaged inside `outputs.pex_archive` (`pex.tar.gz`). **Always retrieve results using `--fetch all` or `--fetch pex_archive` and unpack `pex.tar.gz` completely—never download only `netlist` by itself**, or subsequent post-layout simulation will fail with missing `.pex` / `.pxi` files.

---

## 4. Common CLI and Batch Workflow Examples

### 4.1 DRC: Full-Cell Check and Local Window Clipping Acceleration

```bash
# 1. Full-cell default rule check (.oas suffix auto-detected as oasis; returns exit code 7 if violations exist)
seancer run layout.calibre-drc@1 --mode batch \
  --in layout=./gds/ota_top.oas \
  --set pdk=example28 --set rule=cell --set top=ota_top

# 2. Local window + window_clip + 2-thread acceleration, omitting large drc.db
seancer run layout.calibre-drc@1 --mode batch \
  --in layout=./gds/chip_top.gds \
  --set pdk=example28 --set rule=chip --set top=chip_top \
  --set 'window=[0, 0, 120.5, 120.5]' --set window_clip=true \
  --set threads=2 --set resources.cpu=2 --set save_rdb=false

# 3. Inspect violation summary and fetch drc.sum / drc.db (works even when exit code is 7)
seancer result "$DRC_HANDLE" --fetch all -o ./drc_out
```

### 4.2 LVS: Metal-Stack Rule Selection and Debugging Comparison Failures (`incorrect` / `not_compared`)

```bash
# Specify static metal-stack rule (e.g., 1p9m), layout/schematic top names, and hcell; enable save_svdb=true while debugging
seancer run layout.calibre-lvs@1 --mode batch \
  --in layout=./gds/ota_top.gds --in schematic=./netlist/ota_top.cdl --in hcell=./netlist/hcell \
  --set pdk=example28 --set rule=1p9m --set top=ota_top --set schematic_top=ota_top \
  --set threads=4 --set resources.cpu=4 --set save_svdb=true

# If exit code 7 is returned (summary.status is "incorrect" or "not_compared"), download the report and SVDB to investigate
seancer result "$LVS_HANDLE" --fetch all -o ./lvs_out
tar -xzf ./lvs_out/svdb.tar.gz -C ./lvs_out
```

### 4.3 PEX: `rcc` SPICE / `c`-Only / `dspf` Extraction, Multi-Corner Parallel Runs, and Full Unpacking

```bash
# 1. Default rcc + spice (HSPICE format) extraction; unpack pex.tar.gz afterwards to get companion .pex / .pxi files
seancer run layout.calibre-pex@1 --mode batch \
  --in layout=./gds/vco_core.gds --in schematic=./netlist/vco_core.cdl \
  --set pdk=example28 --set rule=typical --set top=vco_core \
  --set extract=rcc --set netlist_format=spice --set threads=4 --set resources.cpu=4
seancer result "$PEX_HANDLE" --fetch all -o ./pex_typical
tar -xzf ./pex_typical/pex.tar.gz -C ./pex_typical

# 2. Capacitance-only extraction (extract=c; FMT stage automatically invokes -xrc -fmt -c)
seancer run layout.calibre-pex@1 --mode batch \
  --in layout=./gds/vco_core.gds --in schematic=./netlist/vco_core.cdl \
  --set pdk=example28 --set rule=typical --set top=vco_core --set extract=c

# 3. Single-file DSPF standard parasitic output (requires the site rule's PEX NETLIST line to be compatible with DSPF options)
seancer run layout.calibre-pex@1 --mode batch \
  --in layout=./gds/vco_core.gds --in schematic=./netlist/vco_core.cdl \
  --set pdk=example28 --set rule=typical --set top=vco_core --set netlist_format=dspf
```

Multi-RC-corner batch parasitic extraction workflow file (`pex_corners.yaml`, distinguishing site RC corners via static `rule` names while deduplicating layout and netlist uploads):

```yaml
tasks:
  pex_typ:
    kind: layout.calibre-pex@1
    mode: batch
    inputs: {layout: ./gds/vco_core.gds, schematic: ./netlist/vco_core.cdl}
    params: {pdk: example28, rule: typical, top: vco_core, extract: rcc, netlist_format: spice, threads: 4}
    resources: {cpu: 4, memory: 16GiB, max_runtime: 30m}
    labels: {campaign: vco-postsim-1}
  pex_cworst:
    kind: layout.calibre-pex@1
    mode: batch
    inputs: {layout: ./gds/vco_core.gds, schematic: ./netlist/vco_core.cdl}
    params: {pdk: example28, rule: cworst, top: vco_core, extract: rcc, netlist_format: spice, threads: 4}
    resources: {cpu: 4, memory: 16GiB, max_runtime: 30m}
    labels: {campaign: vco-postsim-1}
```

---

## 5. PEX Parasitic Reference Net (`ground` / `ground_export`) and Allowlisted SVRF Overrides

### 5.1 Reference Net Semantics vs. Physical Substrate and LVS Ground

- **Formatter ground ≠ automatic physical substrate or LVS ground**: the `PEX NETLIST ... GROUND <name>` net is the formatter's ground-reference terminal for extracted ground capacitances. Changing `ground` does **not** alter LVS/PHDB `LVS GROUND NAME` classification and does not by itself prove that every ground-referenced capacitance physically terminates on a single substrate pin.
- **Blocks with a separate substrate rail**: if a block has an independent substrate pin (e.g., negative-biased `VSUB_CHIP`) and no `VSS` port, a deck defaulting to `GROUND VSS` leaves `VSS` as a local `floating_internal` node in the extracted subcircuit (`summary.reference_net.binding = "floating_internal"` with a warning). When process modeling confirms that substrate is the intended reference domain, bind explicitly with `--set ground=VSUB_CHIP` and drive the true bias from the top-level testbench—**never** short a separate substrate pin to analog ground just to eliminate a floating node. If the bound pin itself carries conductors with intrinsic capacitance to the reference plane, `summary.reference_net.self_cap_count` and `warnings` report same-terminal capacitances transparently.
- **Numeric `0` and `.GLOBAL` export**: pass `--set ground=0` to emit quoted `GROUND "0"` (`binding="node_0"` in SPICE/DSPF, `"implicit_ground"` in SPEF). For a non-port reference net on a passive cell, `--set ground=PEX_REF --set ground_export=global` emits `PEX NETLIST GLOBAL NETS PEX_REF` (`binding="global"`); `.GLOBAL` still requires an external source in the simulation testbench to set its potential and is rejected whenever the net already exists in `schematic_top`'s port list.

### 5.2 Allowlisted SVRF Overrides (`defines`, `variables`, `svrf_overrides`)

- **Three-zone injection (SVRF and `#!tvf`)**: `defines` and unmatched `variables` are injected at the SVRF top / start of the first `tvf::VERBATIM {` (stripping unconditional top-level `#DEFINE`/`#UNDEFINE` defaults of the same exact case); singleton `svrf_overrides` replace matching top-level statements in place (consuming multi-line `[ ... ]` tolerance blocks); additive `svrf_overrides` append in user order at EOF / before the final `tvf::VERBATIM` closing `}`. Overrides operate on the SVRF stage only (never injecting Stage-1 Tcl `set` code).
- **Allowlisted directive scope**: common (`LAYOUT CASE`, `TEXT/PORT DEPTH`, `EXCLUDE/EXPAND CELL`, `VIRTUAL CONNECT *`), DRC (`DRC SELECT/UNSELECT CHECK`, `DRC MAXIMUM RESULTS/VERTICES`), LVS & PEX `-phdb` (`LVS POWER/GROUND NAME`, `LVS GLOBALS ARE PORTS`, `LVS BOX`, `LVS FILTER*`, `LVS RECOGNIZE GATES`, `LVS REDUCE *`, `LVS ALL CAPACITOR PINS SWAPPABLE`, `LVS ABORT ON *`, `LVS IGNORE PORTS`, `LVS CHECK PORT NAMES`, `LVS COMPARE CASE`, `SOURCE CASE`, `LVS SPICE *`, `LVS REPORT OPTION/MAXIMUM`, `ERC SELECT/UNSELECT CHECK`, `ERC MAXIMUM RESULTS`), and PEX (`PEX REDUCE ANALOG/MINRES/MINCAP/TICER/VIA/STEP/COUPLED/LUMP`, `PEX EXTRACT INCLUDE/EXCLUDE/FLOATING NETS`, `PEX IGNORE CAPACITANCE/RESISTANCE`).
- **Auditability**: any non-empty override sets `summary.svrf_overridden = true` so signoff checks can distinguish unmodified runs from tuned runs.
