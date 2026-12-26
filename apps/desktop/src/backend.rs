use serde::{Deserialize, Serialize};
use std::{
    env,
    ffi::OsString,
    io::{BufRead, BufReader},
    path::{Path, PathBuf},
    process::{Child, Command, Stdio},
    sync::mpsc,
    thread,
    time::{Duration, Instant},
};

#[derive(Clone, Deserialize, Serialize)]
pub struct Info {
    origin: String,
    key: String,
}

fn executable(bin: Option<OsString>, dir: &Path) -> PathBuf {
    if let Some(path) = bin.filter(|v| !v.is_empty()) {
        return path.into();
    }
    let name = format!("seancer{}", env::consts::EXE_SUFFIX);
    let sibling = dir.join(&name);
    if sibling.is_file() {
        sibling
    } else {
        name.into()
    }
}

fn parse(line: &str) -> Result<Info, String> {
    let info: Info = serde_json::from_str(line)
        .map_err(|_| "Invalid seancer ui handshake. Check your CLI version and config.toml.")?;
    let port = info
        .origin
        .strip_prefix("http://127.0.0.1:")
        .and_then(|p| p.parse::<u16>().ok());
    if port.unwrap_or(0) == 0
        || info.key.len() != 64
        || !info.key.bytes().all(|b| b.is_ascii_hexdigit())
    {
        return Err("Invalid seancer ui origin or session key".into());
    }
    Ok(info)
}

pub struct Backend(Child);

impl Backend {
    pub fn start() -> Result<(Self, Info), String> {
        let exe = env::current_exe().map_err(|e| e.to_string())?;
        let bin = executable(env::var_os("SEANCER_BIN"), exe.parent().unwrap());
        Self::launch(Command::new(bin))
    }

    fn launch(mut cmd: Command) -> Result<(Self, Info), String> {
        cmd.args([
            "ui",
            "--listen",
            "127.0.0.1:0",
            "--exit-on-stdin-eof",
            "--json",
            "--allow-origin",
            "http://tauri.localhost",
            "--allow-origin",
            "https://tauri.localhost",
            "--allow-origin",
            "tauri://localhost",
        ])
        .stdin(Stdio::piped())
        .stdout(Stdio::piped());
        #[cfg(windows)]
        {
            use std::os::windows::process::CommandExt;
            cmd.creation_flags(0x08000000);
        }
        let mut backend = Self(
            cmd.spawn()
                .map_err(|e| format!("Cannot start seancer ui. Check SEANCER_BIN or PATH: {e}"))?,
        );
        let stdout = backend.0.stdout.take().unwrap();
        let (tx, rx) = mpsc::channel();
        thread::spawn(move || {
            let mut line = String::new();
            let result = BufReader::new(stdout)
                .read_line(&mut line)
                .map_err(|e| format!("Cannot read seancer ui handshake: {e}"))
                .and_then(|_| parse(&line));
            let _ = tx.send(result);
        });
        let info = rx
            .recv_timeout(Duration::from_secs(10))
            .map_err(|_| "Timed out waiting for seancer ui handshake")??;
        Ok((backend, info))
    }

    fn shutdown(&mut self) {
        if self.0.stdin.take().is_none() {
            return;
        }
        let deadline = Instant::now() + Duration::from_secs(3);
        while Instant::now() < deadline {
            match self.0.try_wait() {
                Ok(Some(_)) => return,
                Ok(None) => thread::sleep(Duration::from_millis(25)),
                Err(_) => break,
            }
        }
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

impl Drop for Backend {
    fn drop(&mut self) {
        self.shutdown();
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn handshake() {
        let line=serde_json::json!({"origin":"http://127.0.0.1:54321","key":"a".repeat(64),"panel":false}).to_string();
        assert!(parse(&line).is_ok());
        assert!(parse(&line.replace("127.0.0.1", "example.org")).is_err());
        assert!(parse(&line.replace(&"a".repeat(64), "bad")).is_err());
        assert!(parse("not json").is_err());
    }

    #[test]
    fn cli_lifecycle() {
        let dir = env::temp_dir().join(format!("seancer-desktop-{}", std::process::id()));
        std::fs::create_dir(&dir).unwrap();
        let name = PathBuf::from(format!("seancer{}", env::consts::EXE_SUFFIX));
        assert_eq!(executable(None, &dir), name);
        let bin = dir.join(&name);
        assert!(Command::new("go")
            .current_dir("../..")
            .env("CGO_ENABLED", "0")
            .args(["build", "-o"])
            .arg(&bin)
            .arg("./cmd/seancer")
            .status()
            .unwrap()
            .success());
        assert_eq!(executable(None, &dir), bin);
        assert_eq!(
            executable(Some("custom".into()), &dir),
            PathBuf::from("custom")
        );
        let mut cmd = Command::new(&bin);
        cmd.current_dir(&dir)
            .env("SEANCER_CONFIG", dir.join("config.toml"))
            .env("LOCALAPPDATA", dir.join("state"))
            .env("XDG_STATE_HOME", dir.join("state"));
        let (mut backend, info) = Backend::launch(cmd).unwrap();
        let addr = info.origin.strip_prefix("http://").unwrap();
        assert!(std::net::TcpStream::connect(addr).is_ok());
        backend.shutdown();
        assert!(backend.0.try_wait().unwrap().unwrap().success());
        drop(backend);
        std::fs::remove_dir_all(dir).unwrap();
    }
}
