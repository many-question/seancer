# seancer

<a href="https://plain-analog.github.io/" rel="noopener">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="https://plain-analog.github.io/badges/v1/included-dark.svg">
    <source media="(prefers-color-scheme: light)" srcset="https://plain-analog.github.io/badges/v1/included-light.svg">
    <img alt="PlainAnalog Included" src="https://plain-analog.github.io/badges/v1/included.svg" height="24">
  </picture>
</a>

A decentralized, agent-friendly EDA compute task dispatch and observation system for IC design, built to coordinate compute resources and EDA tools across an organization.

> Project website: **[many-question.github.io/seancer](https://many-question.github.io/seancer/)**

- **Server (`seancerd`)**: A single static pure-Go binary (Linux only, embedded pure-Go SQLite WAL) handling task queuing and scheduling, resource/quota/cost accounting, file pinning and garbage collection, `cgroup_bwrap` sandbox isolation, external EDA task adapter loading, and single-hop unified entry relaying (`[[relays]]` + `[gateway]`). PDKs, rule decks, EDA tools, and licenses stay entirely on the server.
- **Client (`seancer`)**: A cross-platform single binary (Windows / Linux / macOS) providing a non-interactive CLI, `seancer mcp` (stdio JSON-RPC) for AI agents, an authenticated loopback web console `seancer ui` (full web view and compact `--panel` sidebar), plus a thin Tauri desktop shell and a VS Code workspace sidebar extension. Configuring a single entry node automatically discovers all 1-hop relay workers.
- **Fleet Operations Tool (`seancer-ops`)**: A cross-platform, agentless SSH fleet management binary (CLI and embedded loopback Web GUI) that reuses system OpenSSH to inspect multi-node status, verify read-only PDK directories, manage users/API keys/quotas, and roll out `seancerd` and adapter updates.

## Quick Start

Prebuilt binaries, desktop bundles, VS Code `.vsix` packages, and deployment bundles are published on [GitHub Releases](https://github.com/many-question/seancer/releases) under separate `server/v*` and `client/v*` tags (see [docs/releasing.md](docs/releasing.md)). You can also build from source:

### 1. Build the Server, Client, and Ops Binaries

```bash
# Linux static server binary
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o seancerd ./cmd/seancerd

# Client CLI (set GOOS/GOARCH for your target platform)
CGO_ENABLED=0 go build -trimpath -o seancer ./cmd/seancer

# Fleet ops CLI / Web GUI (set GOOS/GOARCH for your target platform)
CGO_ENABLED=0 go build -trimpath -o seancer-ops ./cmd/seancer-ops
```

### 2. Start the Server and Create a User

```bash
# Prepare /etc/seancer/server.toml based on deploy/server.example.toml (data_root must be on local disk)
seancerd serve --config /etc/seancer/server.toml

# In another terminal, running as the same service account, create a user and issue an API key (plaintext is printed once)
seancerd admin --config /etc/seancer/server.toml user create alice --quota 500GiB
seancerd admin --config /etc/seancer/server.toml key create alice --desc "workstation"
```

### 3. Configure the Client and Run Tasks

```bash
# Add the entry node (--key-env or --key-stdin is recommended)
seancer config add entry --url https://entry.example.org --key-env SEANCER_ENTRY_KEY

# Inspect the entry node, auto-discovered relay workers, quotas, and task kinds
seancer servers
seancer usage
seancer kinds

# Preview placement, run a task, and inspect the result
seancer plan echo@1 --set verdict=pass
seancer run echo@1 --set verdict=pass --wait 10s

# Launch the local web console or MCP server
seancer ui
seancer mcp
```

## Repository Structure and Documentation

| Path | Description |
|---|---|
| [docs/protocol.md](docs/protocol.md) | Server HTTP/1.1 protocol: info, quotes, files, tasks, events, and single-hop relaying (`relays`) |
| [docs/client.md](docs/client.md) | Client specification: multi-node discovery, routing, netlist packing, retries, CLI, and MCP |
| [docs/server.md](docs/server.md) | Server architecture: modules, SQLite WAL transactions, storage pinning, scheduling, and isolation |
| [docs/ops.md](docs/ops.md) | Fleet operations specification: `seancer-ops` inventory (`fleet.toml`), agentless SSH inspection, rolling deploys, and embedded GUI |
| [docs/releasing.md](docs/releasing.md) | Dual-track GitHub Release workflow (`server/v*` and `client/v*`), artifact matrix, dry-runs, and checksum verification |
| [deploy/](deploy/) | Production deployment templates: `server.example.toml`, `seancerd.service`, `nginx.example.conf`, `fleet.example.toml` |
| [adapters/sim.spectre/](adapters/sim.spectre/README.md) | Spectre 26.1 circuit simulation adapter (data-driven server-side PDK model assembly, live logs, and waveform archive downloads) |
| [adapters/layout.calibre-drc/](adapters/layout.calibre-drc/README.md) | Calibre 2025.2 DRC adapter (static site rule catalog, window clipping, violation summary, and RDB download) |
| [adapters/layout.calibre-lvs/](adapters/layout.calibre-lvs/README.md) | Calibre 2025.2 LVS adapter (metal-stack rule selection, automatic `source_added` merging, report, and SVDB archive) |
| [adapters/layout.calibre-pex/](adapters/layout.calibre-pex/README.md) | Calibre 2025.2 three-stage PEX adapter (`c`/`rc`/`rcc`, HSPICE/DSPF/SPEF, and `pex.tar.gz` sidecar archiving) |
| [adapters/examples/sim.spectre/](adapters/examples/sim.spectre/) | Minimal 15-line custom adapter example |
| [apps/ui/](apps/ui/README.md) | Zero-build shared Web UI and compact sidebar (`seancer ui` / `--panel`) |
| [apps/ops-ui/](apps/ops-ui/) | Zero-build embedded fleet ops console frontend (`seancer-ops ui`) |
| [apps/desktop/](apps/desktop/README.md) | Thin Tauri v2 native desktop shell (reuses `apps/ui`, no Node.js required) |
| [apps/vscode/](apps/vscode/README.md) | Zero-dependency VS Code workspace sidebar extension (native Remote-SSH support) |
| [skills/seancer-deploy/](skills/seancer-deploy/SKILL.md) | AI Agent Skill: server deployment, entry-gateway networking, Calibre onboarding, and `seancer-ops` fleet management |
| [skills/seancer-client/](skills/seancer-client/SKILL.md) | AI Agent Skill: client setup, CLI/MCP orchestration, Spectre simulation, Calibre verification, and UI panels |
| [site/](site/) | Static project landing page published to GitHub Pages (zero-build HTML/CSS/JS, EN/中文) |

## Core Design Principles

1. **Restrained protocol, explicit extensions**: The core centers on `info`, `kinds`, `quotes`, `files`, `tasks`, and `events`, with optional capabilities explicitly declared via `features` (such as `relays` for single-hop entry proxying).
2. **Pluggable task kinds**: The server ships with built-in `echo@1` and optional sandboxed `py.run@1`; EDA simulation and verification tools are plugged in via external `manifest.json` adapters whose parameter schemas are discovered dynamically by clients and agents.
3. **Three execution modes**: `call` (short synchronous queries), `batch` (queued compute jobs), and `service` (resource-bounded long-running monitors).
4. **Full quote, quota, and storage accounting**: Clients can quote candidate servers in parallel and route by lowest available cost or priority; file usage and compute cost are tracked with reference-safe `gc` and explicit `purge`.
5. **Agent-first reliability**: Atomic multi-step workflow submission (YAML/JSON), idempotent `run_id` recovery, long-polling `wait` and `events`/`emit` streams, plus local SQLite state tracking and TOFU instance identity verification.

## License

This project is open-sourced under the [MIT License](LICENSE).
