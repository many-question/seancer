# Releasing Seancer

Seancer publishes **Server** and **Client** artifacts on independent Git tag tracks so server operators and desktop/CLI users can upgrade on separate schedules.

## Release Tracks and Tag Conventions

| Track | Git Tag Pattern | Workflow | Contents |
|---|---|---|---|
| **Server** | `server/vX.Y.Z` (or `server/vX.Y.Z-<pre>`) | [.github/workflows/release-server.yml](../.github/workflows/release-server.yml) | `seancerd` (Linux `amd64`/`arm64`), `seancer-ops` (Linux/macOS/Windows), deployment & adapter bundle (`deploy/`, Spectre & Calibre adapters, `seancer-deploy` skill), `SHA256SUMS.txt` |
| **Client** | `client/vX.Y.Z` (or `client/vX.Y.Z-<pre>`) | [.github/workflows/release-client.yml](../.github/workflows/release-client.yml) | `seancer` CLI (Windows/Linux/macOS), `seancer-desktop` Tauri shell + matching CLI (Windows/Linux/macOS), VS Code extension (`.vsix`), `seancer-client` skill bundle, `SHA256SUMS.txt` |

- Any tag with a `-` suffix (for example `server/v0.2.0-rc.1` or `client/v0.2.0-beta.1`) is automatically published as a GitHub **Pre-release** and does not replace the repository's Latest release badge.
- Release notes are automatically scoped to changes since the nearest previous tag on the **same track** (`server/v*` or `client/v*`), using categories from [.github/release.yml](../.github/release.yml).

## Artifact Matrix

### Server Release (`server/vX.Y.Z`)

| Artifact | Platforms / Scope |
|---|---|
| `seancerd-vX.Y.Z-linux-amd64.tar.gz` | Static `CGO_ENABLED=0` Linux x86_64 server daemon |
| `seancerd-vX.Y.Z-linux-arm64.tar.gz` | Static `CGO_ENABLED=0` Linux arm64 server daemon |
| `seancer-ops-vX.Y.Z-linux-{amd64,arm64}.tar.gz` | Fleet ops CLI & embedded Web GUI for Linux |
| `seancer-ops-vX.Y.Z-darwin-{arm64,amd64}.tar.gz` | Fleet ops CLI & embedded Web GUI for macOS |
| `seancer-ops-vX.Y.Z-windows-amd64.zip` | Fleet ops CLI & embedded Web GUI for Windows |
| `seancer-server-bundle-vX.Y.Z.tar.gz` | `deploy/` templates, Spectre 26.1 & Calibre 2025.2 adapters, example adapter, and `skills/seancer-deploy/` |
| `SHA256SUMS.txt` | SHA-256 checksums for all release assets |

### Client Release (`client/vX.Y.Z`)

| Artifact | Platforms / Scope |
|---|---|
| `seancer-vX.Y.Z-windows-amd64.zip` | `seancer.exe` CLI / MCP / local UI binary for Windows |
| `seancer-vX.Y.Z-linux-{amd64,arm64}.tar.gz` | `seancer` CLI / MCP / local UI binary for Linux |
| `seancer-vX.Y.Z-darwin-{arm64,amd64}.tar.gz` | `seancer` CLI / MCP / local UI binary for macOS |
| `seancer-desktop-vX.Y.Z-windows-amd64.zip` | MSVC static-WebView2Loader `seancer-desktop.exe` + matching `seancer.exe` |
| `seancer-desktop-vX.Y.Z-linux-amd64.tar.gz` | `seancer-desktop` + matching `seancer` for Linux x86_64 |
| `seancer-desktop-vX.Y.Z-darwin-{arm64,amd64}.tar.gz` | `seancer-desktop` + matching `seancer` for Apple Silicon / Intel macOS |
| `seancer-sidebar-vX.Y.Z.vsix` | Zero-dependency VS Code workspace sidebar extension (Remote-SSH ready) |
| `seancer-client-skill-vX.Y.Z.tar.gz` | `skills/seancer-client/` AI agent skill bundle |
| `SHA256SUMS.txt` | SHA-256 checksums for all release assets |

## Version Injection

All binaries embed the release version and 12-character Git commit SHA automatically during CI builds—no manual version-bump commits are required:

- Go binaries (`seancerd`, `seancer`, `seancer-ops`): compiled with `-trimpath -ldflags "-s -w -X main.version=${VERSION} -X main.commit=${COMMIT}"` and verified via `--version`.
- Tauri desktop app (`apps/desktop`): CI injects `"version": "${VERSION}"` into `apps/desktop/tauri.conf.json` while keeping `Cargo.toml` / `Cargo.lock` locked (`cargo build --release --locked`).
- VS Code extension (`apps/vscode`): CI sets `package.json` `version` to the core `X.Y.Z` semver (and passes `--pre-release` for prerelease tags) before running `@vscode/vsce package --no-dependencies`.

## Dry-Run Before Tagging

Both workflows support manual `workflow_dispatch` dry-runs from the GitHub **Actions** tab (or via `gh workflow run`):

```bash
gh workflow run release-server.yml -f version=0.2.0-dryrun
gh workflow run release-client.yml -f version=0.2.0-dryrun
```

A dry-run executes all validation, cross-platform builds, and packaging steps and uploads downloadable workflow artifacts without creating a GitHub Release.

## Cutting an Official Release

Ensure `main` is green in [CI](../.github/workflows/ci.yml), then push an annotated tag for the track you want to publish:

```bash
# Release Server (seancerd + seancer-ops + deployment/adapter bundle)
git checkout main
git pull --ff-only
git tag -a server/v0.2.0 -m "Seancer Server v0.2.0"
git push origin server/v0.2.0

# Release Client (seancer CLI + desktop app + VS Code .vsix + client skill)
git tag -a client/v0.2.0 -m "Seancer Client v0.2.0"
git push origin client/v0.2.0
```

## Verifying Downloaded Artifacts

Download `SHA256SUMS.txt` alongside your target archive(s) and verify integrity before installation:

```bash
# Linux / macOS
sha256sum -c SHA256SUMS.txt --ignore-missing
```

```powershell
# Windows (PowerShell)
Get-FileHash .\seancer-v0.2.0-windows-amd64.zip -Algorithm SHA256
```
