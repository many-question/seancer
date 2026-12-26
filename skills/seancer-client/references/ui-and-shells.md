# Seancer Visualization UI Modes and Runtime Shells Reference

All Seancer graphical interfaces share the same zero-build static assets (`apps/ui`, embedded inside the `seancer` Go binary) and the same local authenticated loopback backend (`seancer ui`), sharing `config.toml`, the local state database, and auto-discovered relay nodes with the CLI and MCP server.

## 1. Comparison of the Four UI Forms

| Form | Entry Point / Location | Best Suited For | State & Preference Storage |
|---|---|---|---|
| **Full Browser Console** | `seancer ui` | Wide-screen local browser view of node overview, active tasks, placement explanations, logs, and connection settings | Local `client.state_dir/ui-prefs.json` |
| **Compact Web Sidebar** | `seancer ui --panel` | Embedding in AI coding tool web preview panels, browser sidebars, or viewing a remote host over SSH `-L` | `state_dir` on the host running `seancer` CLI |
| **Tauri Native Desktop App** | `apps/desktop` (`seancer-desktop`) | Standalone Windows / Linux desktop window that launches automatically and terminates its local backend on close | Local `client.state_dir/ui-prefs.json` (shared with web UI) |
| **VS Code Workspace Sidebar** | `apps/vscode` (`seancer-sidebar`) | Local VS Code or **Remote-SSH / WSL** remote development workspaces without manual port forwarding | Machine hosting the extension host (remote workstation under Remote-SSH) |

---

## 2. Browser Console and Embedded Sidebar (`seancer ui`)

### 2.1 Launch Methods and Secure Session Mechanism

```bash
# Full web console (defaults to a random free port on 127.0.0.1:0)
seancer ui

# Compact panel layout (automatically appends ?shell=panel to the URL)
seancer ui --panel

# Fixed loopback port (convenient for port forwarding or bookmarks; still rotates the session key on every restart)
seancer ui --panel --listen 127.0.0.1:8765
```

- **Loopback-Only Binding**: `--listen` only permits `127.0.0.1`, `::1`, or `localhost` (`localhost` is normalized to bind `127.0.0.1`); non-loopback addresses are rejected outright.
- **Per-Process Session Key**: every `seancer ui` launch generates a random 32-byte (64-hex-character) session key valid for the lifetime of that process, printing a full URL of the form `http://127.0.0.1:<port>/?shell=panel#key=<hex>`. On initial load, the frontend immediately reads and strips `#key=` from the address bar, authenticating subsequent `/api/*` requests via constant-time verification of the `X-Seancer-Key` header. **Never share the initial URL containing `#key=` with others**; restarting the server generates a new key, requiring you to open the newly printed URL.
- **Same-Port HTTP Loopback Origin Compatibility Rule**: when bound to loopback port `<port>`, `/api/*` accepts all three same-port loopback origins—`http://127.0.0.1:<port>`, `http://localhost:<port>`, and `http://[::1]:<port>`—to accommodate browser preview panels or local forwarders that rewrite `127.0.0.1` to `localhost`. Except for local Tauri origins explicitly permitted via `--allow-origin` (`http://tauri.localhost`, `https://tauri.localhost`, `tauri://localhost`), requests with any other port or external domain `Origin` return `403`.

### 2.2 Accessing a Remote Workstation via SSH Port Forwarding

When the CLI and configuration live on a remote Linux workstation, run a single SSH port-forwarding command locally to open the UI in your local sidebar:

```bash
ssh -t -L 127.0.0.1:8765:127.0.0.1:8765 alice@devbox.example.org \
  'seancer ui --panel --listen 127.0.0.1:8765'
```

Paste the full URL printed in the terminal into your local browser or tool sidebar; if port `8765` is occupied, change all three port numbers in the command consistently to another free port.

---

## 3. Tauri v2 Desktop App (`apps/desktop`)

The desktop app is a thin Rust / Tauri v2 native window shell that directly serves the static files from `../ui` (no Node.js or frontend bundler required), spawning and managing `seancer ui --listen 127.0.0.1:0 --exit-on-stdin-eof --json --allow-origin ...` over a pipe in the background.

- **CLI Lookup Order**:
  1. Environment variable `SEANCER_BIN`;
  2. `seancer` (`seancer.exe`) in the **same directory** as `seancer-desktop` (`seancer-desktop.exe`);
  3. System `PATH`.
  Closing the desktop window closes the child process's stdin pipe, causing the background `seancer ui` process to exit cleanly immediately.
- **Local Development and Build** (Windows PowerShell example):
  ```powershell
  $env:CGO_ENABLED = "0"
  go build -o ./bin/seancer.exe ./cmd/seancer
  $env:SEANCER_BIN = (Resolve-Path ./bin/seancer.exe).Path
  Set-Location apps/desktop
  cargo test
  cargo +stable-x86_64-pc-windows-msvc build --release --locked
  ```
- **Windows Toolchain and `WebView2Loader` Linking Differences**:
  - **MSVC Toolchain Recommended (`x86_64-pc-windows-msvc`)**: statically links `WebView2LoaderStatic.lib`, producing a `seancer-desktop.exe` with no external loader DLL dependency—just place it alongside the matching `seancer.exe` for distribution.
  - **GNU Toolchain (`x86_64-pc-windows-gnu`)**: introduces a dynamic library dependency; you **must** distribute `WebView2Loader.dll` in the same directory as `seancer-desktop.exe`, or startup will fail with a missing DLL error.

---

## 4. VS Code Workspace Sidebar Extension (`apps/vscode`)

The `seancer-sidebar` extension adds a Seancer view container to the VS Code Activity Bar, exposing two Command Palette actions:
- **Seancer: Open Sidebar** (`seancer.focus`): opens and focuses the sidebar (lazily spawning the background `seancer ui` process on first open);
- **Seancer: Restart Backend** (`seancer.restart`): restarts the managed backend after editing config or changing the binary path.

### 4.1 CLI Lookup Order and Native Remote-SSH Support

- **Executable Lookup Order**:
  1. VS Code setting `seancer.binPath` (`machine` scope);
  2. Environment variable `SEANCER_BIN`;
  3. `seancer` (`seancer.exe` on Windows) in the extension's installation root directory;
  4. System `PATH` on the extension host.
- **`extensionKind: ["workspace"]` and Remote-SSH**: the extension always runs on the **workspace extension host**. When connected to a remote server via Remote-SSH, install the extension on the remote host and install the `seancer` CLI there (or set remote `seancer.binPath`): the backend process, `config.toml`, state database, preferences, and downloaded artifacts all remain on the remote host, while the frontend Webview communicates over the VS Code extension host message bridge with **no manual port forwarding required**.

### 4.2 Debugging and VSIX Packaging

```bash
# Package VSIX (prepublish runs scripts/stage-ui.mjs to copy apps/ui to media/ui; no frontend build needed)
cd apps/vscode
npx @vscode/vsce package --no-dependencies
```

The resulting `.vsix` does not bundle the `seancer` Go binary; install it on the target machine via VS Code's "Install from VSIX..." action and pair it with `seancer` on `PATH` or configured via `seancer.binPath`.
