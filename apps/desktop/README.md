# Seancer Desktop

The desktop shell loads `../ui` directly—no Node.js or frontend build toolchain is required. Your development machine needs Rust, Go, and the Tauri v2 platform toolchain plus system WebView (WebView2 on Windows).

Run the following commands from the repository root in PowerShell:

```powershell
$env:CGO_ENABLED = "0"
go build -o ./bin/seancer.exe ./cmd/seancer
$env:SEANCER_BIN = (Resolve-Path ./bin/seancer.exe).Path
Set-Location apps/desktop
cargo run
```

Run `cargo test` inside `apps/desktop` to test the UI handshake and child process lifecycle, and run `cargo build --release` to build a release binary. Rebuild the desktop app after editing shared UI assets.

When distributing, place the matching `seancer.exe` alongside `seancer-desktop.exe`. The desktop app resolves the CLI in order from `SEANCER_BIN`, the executable's own directory, and `PATH` (without the `.exe` suffix on non-Windows platforms). Closing the window terminates the local `seancer ui` process it spawned.

For Windows release builds, running `cargo +stable-x86_64-pc-windows-msvc build --release --locked` inside `apps/desktop` is recommended. The MSVC target statically links `WebView2LoaderStatic.lib`, allowing single-file distribution of `seancer-desktop.exe` with no extra loader DLL. When building with `x86_64-pc-windows-gnu`, place the dynamic dependency `WebView2Loader.dll` alongside `seancer-desktop.exe` for both running and distribution.
