# Seancer Sidebar for VS Code

Select **Seancer** in the VS Code Activity Bar or run **Seancer: Open Sidebar**. When the sidebar loads for the first time, the extension starts `seancer ui`, resolving the CLI in order from `seancer.binPath`, the `SEANCER_BIN` environment variable, `seancer` (`seancer.exe` on Windows) inside the extension root directory, and `PATH`. After changing the path, run **Seancer: Restart Backend**.

## Local Development

Install Go and VS Code, then run the following PowerShell commands from the repository root:

```powershell
$env:CGO_ENABLED = "0"
go build -o ./bin/seancer.exe ./cmd/seancer
$env:SEANCER_BIN = (Resolve-Path ./bin/seancer.exe).Path
code --extensionDevelopmentPath="$PWD/apps/vscode" .
```

In development mode the extension loads the adjacent `apps/ui` files directly. Run `node --test apps/vscode/test/*.test.mjs` from the repository root; the integration test compiles a temporary CLI binary automatically.

## Remote-SSH

Install this extension and the `seancer` CLI on the remote extension host, and configure `seancer.binPath` in remote settings. The local service, client config, preferences, and downloaded files all live on the remote host, using the first workspace folder as the default working directory. The sidebar exchanges messages through the extension host with no port forwarding required.

## Packaging

Run `npx @vscode/vsce package --no-dependencies` inside `apps/vscode`. The prepublish script copies the shared static assets into `media/ui` with no frontend bundler needed. Install the resulting package via VS Code's **Install from VSIX...** command. The VSIX does not bundle the `seancer` CLI binary.
