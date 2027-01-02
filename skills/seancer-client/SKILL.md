---
name: seancer-client
description: "Configure and use the Seancer client (seancer CLI, MCP, and visualization UI), submit Spectre 26.1 circuit simulations (sim.spectre@1), and run Calibre 2025.2 layout verification (layout.calibre-drc@1 / layout.calibre-lvs@1 / layout.calibre-pex@1). Use to manage client config.toml and project .seancer.toml (seancer config), discover single-entry relay nodes, run Spectre/SPICE simulations via server-side logical PDK model assembly (pdk / variant / corner / temp / engine / preset / vars) and retrieve raw_archive (raw.tar.gz) waveforms, run Calibre DRC/LVS/PEX xRC parasitic extraction with static site pdk+rule catalogs and retrieve drc.sum / lvs.rep / pex.tar.gz, preview and orchestrate tasks (plan / run single tasks or workflow files), wait for results and logs (wait / status / logs / result / explain), subscribe to or emit events (events / emit), manage files and cleanup (files / usage / gc / purge), integrate with AI agents (seancer mcp), and launch web, panel, Tauri desktop, or VS Code sidebar UIs (seancer ui). Use seancer-deploy to deploy or operate the seancerd server."
---

# Seancer Client Scheduling, MCP, and UI Guide (`seancer-client`)

Day-to-day operational guide to the `seancer` client for engineers and AI agents. Standard commands automatically emit structured JSON containing `ok` and `exit_code` (`0–7`) whenever stdout is not a TTY (or when `--json` is passed), with exceptions for streaming and protocol commands (`events` outputs newline-delimited JSON, `logs --follow` streams raw logs, `ui` outputs handshake JSON only when `--json` is passed, and `mcp` uses JSON-RPC). **Scope boundary**: to deploy, network, or administer the `seancerd` server, switch to `seancer-deploy`.

## 1. Core Usage Workflow

### Step 1: Build or Obtain the Standalone Client Binary

```bash
# Linux
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o seancer ./cmd/seancer
# Windows (PowerShell)
$env:CGO_ENABLED="0"; $env:GOOS="windows"; $env:GOARCH="amd64"; go build -trimpath -o seancer.exe ./cmd/seancer
```

### Step 2: Configure the Entry Node (Single-Entry Automatic Relay Discovery)

Write credentials to user configuration using an environment variable (`--key-env`), a secret manager command (`--key-cmd`), or standard input (`--key-stdin`). **Under the single-entry architecture, you only need to configure the external entry node**—when the client connects, it automatically discovers and caches all 1-hop relay nodes advertised by the entry (`discover_relays` defaults to `true`):

```bash
# Option A: Reference an environment variable (recommended)
seancer config add entry --url https://entry.example.org --key-env SEANCER_ENTRY_KEY

# Option B: Enter the key safely via stdin (keeps it out of shell history)
printf '%s\n' "$MY_API_KEY" | seancer config add entry --url https://entry.example.org --key-stdin

# Inspect effective configuration (keys are automatically redacted)
seancer config show --effective
```

### Step 3: Check Connectivity, Quota Usage, and Available Task Kinds

```bash
seancer servers                        # View entry and auto-discovered relay nodes, limits, and storage prices
seancer usage                          # View per-node storage usage/quotas and current-cycle compute & storage costs
seancer kinds                          # Summarize task kinds and versions offered across all nodes
seancer kind sim.spectre@1             # Inspect parameter schema and ready-to-submit examples for a kind version
```

A `draining` candidate is temporarily closed to new local work. Check `drain_reason` in `seancer servers --json`. Automatic routing still considers healthy relays. Wait for existing jobs normally and keep their handles.

### Step 4: Preview Placement, Submit Tasks, Wait on Events, and Fetch Results

```bash
# 1. Preview placement quotes and files to upload (no upload, no submission)
seancer plan sim.spectre@1 --in netlist=./tb/ota.scs --set resources.cpu=4

# 2. Submit a single task or workflow file (-f workflow.yaml); pass --run-id explicitly for safe timeout/disconnect recovery
seancer run sim.spectre@1 --in netlist=./tb/ota.scs --label campaign=ota-1 --run-id run-ota-001 --wait 30s

# 3. If exit code 4 is returned (task still queued/running), block until terminal state (automatically triggers failover retries for retryable failures)
seancer wait worker-a/tsk_01J... --timeout 30m

# 4. Read log tail in chunks and fetch structured summary / download outputs
seancer logs worker-a/tsk_01J... --tail 100
seancer result worker-a/tsk_01J... --fetch auto -o ./out

# 5. Cancel tasks or clean up historical uploads and task outputs as needed
seancer cancel worker-a/tsk_01J...
seancer gc --uploads 14d --task-files 30d --dry-run
```

For multi-step dependent tasks, define a workflow file (`workflow.yaml`) and submit it atomically with `seancer run -f workflow.yaml --run-id run-flow-01`:

```yaml
tasks:
  extract:
    kind: echo@1
    params: {write_bytes: 1024, summary: {stage: "extract"}}
    labels: {campaign: signoff-1}
  verify:
    kind: echo@1
    after: [extract]
    inputs: {upstream_bin: "@extract/payload.bin"}
    params: {verdict: "pass"}
    labels: {campaign: signoff-1}
```

### Step 5: Circuit Simulation (`sim.spectre@1`) Quick Examples

**Never hardcode server-side PDK `include` paths** inside your netlist. Check `seancer kind sim.spectre` for each server's optional `catalog.pdks` (logical process names, variants, and corners) before submitting, letting the server assemble models, `temp`, and `vars` automatically:

```bash
# 1. Flat-process single-netlist simulation (do NOT pass variant when the process has no variants)
seancer run sim.spectre@1 --in netlist=./tb_amp.scs --set pdk=example180 --set corner=tt --set temp=27

# 2. Multi-variant process + APS or Spectre X multi-threaded simulation (match threads with resources.cpu)
seancer run sim.spectre@1 --in netlist=./tb_inv.scs \
  --set pdk=example28 --set variant=v25 --set corner=ss --set temp=125 \
  --set engine=spectrex --set preset=cx --set threads=4 --set resources.cpu=4

# 3. Auto-packed multi-file directory + entry for top netlist + vars dynamic overrides
seancer run sim.spectre@1 --in netlist=./ota_bundle --set entry=tb/top.scs \
  --set pdk=example28 --set engine=aps --set errpreset=moderate --set vars.vdd=0.9 --set vars.ibias=20u

# 4. Download full logs and waveform archive (use --fetch all or --fetch raw_archive when waveforms exceed auto_fetch)
seancer result "$HANDLE" --fetch all -o ./sim_out && tar -xzf ./sim_out/raw.tar.gz -C ./sim_out
```

### Step 6: Calibre 2025.2 Layout Verification (DRC / LVS / PEX) Quick Examples

Select check suites, metal stacks, or RC corners via the site's static `pdk` + `rule` catalog (LVS/PEX request `16 GiB` of memory and `600s`/`1800s` by default—**always use `batch` mode** to avoid exceeding `call` limits; when DRC/LVS fails design checks, the task still finishes as `succeeded` and the CLI returns exit code `7`, so reports can be fetched directly):

```bash
# 1. DRC check (.oas/.oasis format auto-detected; exit code 7 means violations exist, and drc.sum / drc.db can still be fetched)
seancer run layout.calibre-drc@1 --mode batch \
  --in layout=./gds/ota_top.gds --set pdk=example28 --set rule=cell --set top=ota_top

# 2. LVS comparison (supports --set schematic_top=... and optional --in hcell=...; correct/incorrect/not_compared all produce lvs.rep)
seancer run layout.calibre-lvs@1 --mode batch \
  --in layout=./gds/ota_top.gds --in schematic=./netlist/ota_top.cdl \
  --set pdk=example28 --set rule=1p9m --set top=ota_top --set threads=4 --set resources.cpu=4

# 3. Three-stage PEX parasitic extraction (HSPICE/SPICE main netlist depends on companion .pex / .<TOP>.pxi inside pex.tar.gz; always download and unpack the full archive)
seancer run layout.calibre-pex@1 --mode batch \
  --in layout=./gds/ota_top.gds --in schematic=./netlist/ota_top.cdl \
  --set pdk=example28 --set rule=typical --set top=ota_top --set extract=rcc --set netlist_format=spice
seancer result "$PEX_HANDLE" --fetch all -o ./pex_out && tar -xzf ./pex_out/pex.tar.gz -C ./pex_out
```

### Step 7: Integrate MCP or Launch the Visualization UI

- **AI Agent MCP (stdio transport)**: register `seancer mcp` in your host MCP configuration (optionally set `max_wait = "30s"` or `expose_kinds` under `[mcp]` in client `config.toml`):
  ```json
  {
    "mcpServers": {
      "seancer": {
        "command": "seancer",
        "args": ["mcp"]
      }
    }
  }
  ```
- **Local Visualization UI**: run `seancer ui` (full browser console) or `seancer ui --panel` (compact sidebar view), or use the Tauri desktop app or VS Code sidebar extension (all require zero frontend build and share the same client config and state database).

## 2. Hard Rules for Agents and Everyday Operations

1. **Credential Security and Config Layering**: prefer `--key-env`, `--key-cmd`, or `--key-stdin`, and never expose plaintext API keys in logs, chat context, or repository files. Project-level `.seancer.toml` (discovered by walking up from the current directory) may only contain `[mcp]`, `[pack]`, `[routing]`, `[retry]`, and `[[rules]]`—**`[client]` and `[[servers]]` are rejected by syntax validation**.
2. **Never Tight-Poll `status`—Use `wait`, `events`, and `--run-id`**:
   - To wait for task completion, always call `seancer wait` (with an appropriate `--timeout` or `--any`) or `seancer events --sub <name> --wait <duration>` / `--follow`. Do not poll `seancer status` in a tight loop (`status` and `events` are strictly read-only queries and will not trigger automatic retries for `retryable=true` failed tasks; only `run` and `wait` drive automatic retries).
   - For multi-step coordination or persistent monitoring, drive workflows with custom events using `seancer emit <server> x.<type> [--task <handle>] [--data <JSON>]` and `seancer events --sub <name>`.
   - Before invoking `run` (`seancer_run`) from automation or MCP, always generate and pass a unique `run_id`. If a network drop or timeout returns exit code `5` with `error_code == "submit_unknown"`, **re-invoke with the exact same `run_id`** within the 23-hour safety window from initial submission to confirm and recover on the original node without creating duplicate tasks.
3. **Naming and Bulk Cleanup Boundaries for Auto-Discovered Relay Nodes**:
   - 1-hop relay nodes expanded from an entry are cached only in the local SQLite state database and **are never written back to user `config.toml`**. If a relay shares a name with an explicitly configured `[[servers]]` entry, the explicit config wins; if multiple entries expose identically named relays, later ones are disambiguated as `<gateway>.<relay>`.
   - **Safety guard**: `seancer gc` without `--server` and `seancer purge --all-servers` **operate only on nodes explicitly configured in `config.toml` by default**. To clean a single relay node pass `--server <relay_alias>`, or opt in explicitly to all live-discovered 1-hop relays with `--all-servers --include-relays`.
   - **Cross-node workflow spreading**: workflow files stay atomic on one server by default; for independent multi-task `batch` sweeps pass `--spread` (or top-level `route.spread: true`) to scatter independent components across nodes while keeping `run_id` recovery safe. Campaign affinity is off by default (`routing.affinity.key = ""`); opt in explicitly via `[routing.affinity]` or `[[rules]]` when co-location is needed.
   - **Pricing, shared wallets, and large waveforms**: inspect candidate `price_multiplier` values in `seancer plan`, count each account in `seancer usage` → `shared_wallets` once, and for large transient/MC simulations use `sim.spectre@1` `raw_mode=dir` paired with same-server `post.waveform@1` (`list` / `summary` / `slice`, plus `live_task` for running transient inspection).
4. **Verify TOFU Instance Identity Changes (`instance_changed`) Carefully**: when a node returns `instance_changed`, that node and its associated relay caches are automatically disabled. Always verify with the server operators that the server was genuinely wiped and rebuilt (rather than misrouted or man-in-the-middle intercepted) before running `seancer servers --accept <name>`. **Never auto-accept silently.**

## 3. Reference Manuals (Read On Demand)

- Full parameter constraints for Spectre 26.1 (`sim.spectre@1`, including `aps++`, `postlayout`, `rcnet_fmax`, `postlpreset`, `raw_mode=dir`, `flushtime`/`flushpoints`, `checkpoint`/`recover`), `post.waveform@1` extraction & live transient probes, and error troubleshooting: see [references/spectre-sim.md](references/spectre-sim.md)
- Calibre 2025.2 (`layout.calibre-{drc,lvs,pex}@1`) static `pdk`+`rule` boundaries, full parameter reference, DRC/LVS (`exit_code=7` and `not_compared`) verdicts, and three-stage PEX extraction with `pex.tar.gz` companion file unpacking rules: see [references/calibre-verify.md](references/calibre-verify.md)
- Configuration hierarchy and field defaults, all 21 CLI subcommands and actual flags, exit codes `0–7`, and complete `seancer mcp` tool parameter table: see [references/cli-and-mcp.md](references/cli-and-mcp.md)
- Launch methods for all four UI forms (`seancer ui`, `--panel`, Tauri desktop, VS Code Remote-SSH sidebar), same-port loopback Origin rules, and Windows WebView2 linking notes: see [references/ui-and-shells.md](references/ui-and-shells.md)
