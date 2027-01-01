#![cfg_attr(windows, windows_subsystem = "windows")]

mod backend;
use backend::{Backend, Info};
use std::{
    fs,
    path::{Component, Path},
};
use tauri_plugin_opener::OpenerExt;

#[tauri::command]
fn backend_info(state: tauri::State<'_, Result<Info, String>>) -> Result<Info, String> {
    state.inner().clone()
}

fn config_path(path: &Path) -> Result<(), String> {
    if !path.is_absolute() || path.components().any(|c| c == Component::ParentDir) {
        return Err("Expected an absolute configuration path".into());
    }
    match path.file_name().and_then(|v| v.to_str()) {
        Some("config.toml") if !path.exists() => {
            fs::create_dir_all(path.parent().unwrap()).map_err(|e| e.to_string())?;
            fs::File::create_new(path).map_err(|e| e.to_string())?;
        }
        Some("config.toml" | ".seancer.toml") if path.is_file() => (),
        _ => return Err("Expected config.toml or an existing .seancer.toml".into()),
    }
    Ok(())
}

#[tauri::command]
fn open_config(app: tauri::AppHandle, path: String) -> Result<(), String> {
    config_path(Path::new(&path))?;
    app.opener()
        .open_path(path, None::<&str>)
        .map_err(|e| e.to_string())
}

fn release_url(raw: &str) -> Result<(), String> {
    if raw == "https://github.com/many-question/seancer/releases"
        || raw.starts_with("https://github.com/many-question/seancer/releases/")
        || raw == "https://plain-analog.github.io/"
        || raw == "https://plain-analog.github.io/zh/"
    {
        Ok(())
    } else {
        Err("URL is not on the Seancer external link allowlist".into())
    }
}

#[tauri::command]
fn open_url(app: tauri::AppHandle, url: String) -> Result<(), String> {
    release_url(&url)?;
    app.opener()
        .open_url(url, None::<&str>)
        .map_err(|e| e.to_string())
}

fn main() {
    let (mut backend, info) = match Backend::start() {
        Ok((child, info)) => (Some(child), Ok(info)),
        Err(e) => (None, Err(e)),
    };
    tauri::Builder::default()
        .plugin(tauri_plugin_opener::init())
        .manage(info)
        .invoke_handler(tauri::generate_handler![backend_info, open_config, open_url])
        .build(tauri::generate_context!())
        .expect("Cannot start Seancer")
        .run(move |_, event| {
            if matches!(event, tauri::RunEvent::Exit) {
                drop(backend.take());
            }
        });
}

#[test]
fn config_paths() {
    let dir = std::env::temp_dir().join(format!("seancer-config-{}", std::process::id()));
    assert!(config_path(Path::new("config.toml")).is_err());
    assert!(config_path(&dir.join("../config.toml")).is_err());
    assert!(config_path(&dir.join("other.toml")).is_err());
    assert!(config_path(&dir.join(".seancer.toml")).is_err());
    let file = dir.join("config.toml");
    config_path(&file).unwrap();
    assert_eq!(fs::read(&file).unwrap(), b"");
    fs::write(&file, "[client]").unwrap();
    config_path(&file).unwrap();
    assert_eq!(fs::read(&file).unwrap(), b"[client]");
    fs::rename(file, dir.join(".seancer.toml")).unwrap();
    config_path(&dir.join(".seancer.toml")).unwrap();
    fs::remove_dir_all(dir).unwrap();
}

#[test]
fn release_urls() {
    assert!(release_url("https://github.com/many-question/seancer/releases").is_ok());
    assert!(release_url("https://github.com/many-question/seancer/releases/tag/client/v0.3.1").is_ok());
    assert!(release_url("https://plain-analog.github.io/").is_ok());
    assert!(release_url("https://plain-analog.github.io/zh/").is_ok());
    assert!(release_url("https://plain-analog.github.io/en/").is_err());
    assert!(release_url("http://plain-analog.github.io/").is_err());
    assert!(release_url("https://plain-analog.github.io.example.org/").is_err());
    assert!(release_url("https://example.org/releases").is_err());
    assert!(release_url("file:///etc/passwd").is_err());
}
