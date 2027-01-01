use crate::types::InstallOptions;
use sha2::{Digest, Sha256};
use std::io::{Read, Write};
use std::path::PathBuf;

pub const DEFAULT_VERSION: &str = concat!("v", env!("CARGO_PKG_VERSION"));
const GITHUB_BASE: &str = "https://github.com/dever-labs/mockly/releases/download";

/// Returns the path to an existing Mockly binary, or `None` if not found.
///
/// Search order:
/// 1. `MOCKLY_BINARY_PATH` env var
/// 2. `<bin_dir>/mockly[.exe]`
/// 3. `./bin/mockly[.exe]`
pub fn get_binary_path(bin_dir: Option<&str>) -> Option<PathBuf> {
    let exe = binary_name();

    // 1. Env override
    if let Ok(p) = std::env::var("MOCKLY_BINARY_PATH") {
        let path = PathBuf::from(&p);
        if path.exists() {
            return Some(path);
        }
    }

    // 2. Caller-supplied directory
    if let Some(dir) = bin_dir {
        let path = PathBuf::from(dir).join(&exe);
        if path.exists() {
            return Some(path);
        }
    }

    // 3. ./bin relative to cwd
    let default_path = PathBuf::from("bin").join(&exe);
    if default_path.exists() {
        return Some(default_path);
    }

    None
}

/// Downloads (or locates) the Mockly binary and returns its path.
///
/// Resolution order:
/// 1. `MOCKLY_BINARY_PATH` env var → return immediately
/// 2. Already installed (and `!force`) → return existing path
/// 3. `MOCKLY_NO_INSTALL` is set → return an error
/// 4. Download from GitHub releases (or `MOCKLY_DOWNLOAD_BASE_URL`), over
///    https only unless `MOCKLY_ALLOW_INSECURE_DOWNLOAD=1`
pub fn install(opts: InstallOptions) -> Result<PathBuf, Box<dyn std::error::Error>> {
    // Exactly 1, as install.sh.
    install_inner(opts, std::env::var(ALLOW_INSECURE_ENV).as_deref() == Ok("1"))
}

fn install_inner(opts: InstallOptions, insecure: bool) -> Result<PathBuf, Box<dyn std::error::Error>> {
    // 1. Env-pinned binary
    if let Ok(p) = std::env::var("MOCKLY_BINARY_PATH") {
        let path = PathBuf::from(&p);
        if path.exists() {
            return Ok(path);
        }
        return Err(format!("MOCKLY_BINARY_PATH is set to {:?} but the file does not exist", p).into());
    }

    let bin_dir = opts
        .bin_dir
        .as_deref()
        .unwrap_or("bin");

    let exe = binary_name();
    let dest = PathBuf::from(bin_dir).join(&exe);

    // 2. Already installed
    if dest.exists() && !opts.force {
        return Ok(dest);
    }

    // 3. Download forbidden
    if std::env::var("MOCKLY_NO_INSTALL").is_ok() {
        return Err("MOCKLY_NO_INSTALL is set; refusing to download Mockly binary".into());
    }

    // 4. Download, and verify against the release's checksums file
    let version = opts
        .version
        .clone()
        .or_else(|| std::env::var("MOCKLY_VERSION").ok())
        .unwrap_or_else(|| DEFAULT_VERSION.to_owned());

    let base = opts
        .base_url
        .as_deref()
        .map(|s| s.to_owned())
        .or_else(|| std::env::var("MOCKLY_DOWNLOAD_BASE_URL").ok())
        .unwrap_or_else(|| GITHUB_BASE.to_owned());
    let base = base.trim_end_matches('/');

    // Only https, unless opted out, before any request.
    require_secure(base, insecure)?;
    if !base.starts_with("https://") {
        eprintln!(
            "WARNING: downloading over an insecure connection ({}); the checksum does not protect against tampering.",
            base
        );
    }

    let asset = asset_name(std::env::consts::OS, std::env::consts::ARCH)?;
    let url = format!("{}/{}/{}", base, version, asset);
    let checksums_url = format!("{}/{}/{}", base, version, CHECKSUMS_ASSET);

    let dir = dest.parent().filter(|p| !p.as_os_str().is_empty()).unwrap_or(std::path::Path::new("."));
    std::fs::create_dir_all(dir)?;

    let client = reqwest::blocking::Client::builder()
        .timeout(std::time::Duration::from_secs(300))
        .redirect(redirect_policy(insecure))
        .build()?;

    let response = client.get(&checksums_url).send()?;
    if !response.status().is_success() {
        return Err(format!(
            "Failed to download {} to verify the Mockly binary: HTTP {}",
            checksums_url,
            response.status()
        )
        .into());
    }
    let mut listing = String::new();
    response.take(1 << 20).read_to_string(&mut listing)?; // at most 1 MiB
    let want = parse_checksum(&listing, &asset)
        .ok_or_else(|| format!("{} has no sha256 for {}", checksums_url, asset))?;

    let mut response = client.get(&url).send()?;
    if !response.status().is_success() {
        return Err(format!(
            "Failed to download Mockly binary from {}: HTTP {}",
            url,
            response.status()
        )
        .into());
    }

    // A temporary file beside the binary, moved into place once verified, so
    // a failed or corrupt download never leaves a binary at dest (it is
    // removed when dropped).
    let mut tmp = tempfile::Builder::new()
        .prefix(".mockly-download-")
        .tempfile_in(dir)?;
    let expected_len = response.content_length();
    let mut hasher = Sha256::new();
    let mut size: u64 = 0;
    let mut buf = vec![0u8; 64 * 1024];
    loop {
        let n = response
            .read(&mut buf)
            .map_err(|e| format!("Failed to download Mockly binary from {}: {}", url, e))?;
        if n == 0 {
            break;
        }
        hasher.update(&buf[..n]);
        tmp.write_all(&buf[..n])?;
        size += n as u64;
    }
    if let Some(len) = expected_len.filter(|&len| len != size) {
        return Err(format!(
            "Failed to download Mockly binary from {}: the download was cut off after {} of {} bytes",
            url, size, len
        )
        .into());
    }
    let got: String = hasher.finalize().iter().map(|b| format!("{:02x}", b)).collect();
    if got != want {
        return Err(format!(
            "checksum mismatch for {}: {} lists sha256 {}, the download has {}",
            url, CHECKSUMS_ASSET, want, got
        )
        .into());
    }
    tmp.flush()?;

    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        std::fs::set_permissions(tmp.path(), std::fs::Permissions::from_mode(0o755))?;
    }

    tmp.persist(&dest).map_err(|e| e.error)?;
    Ok(dest)
}

/// Set to exactly `1`, allows an `http://` base URL and redirects to http.
const ALLOW_INSECURE_ENV: &str = "MOCKLY_ALLOW_INSECURE_DOWNLOAD";

/// Refuses a URL that isn't https unless `insecure`: checksums.txt comes from
/// the same origin as the binary, so over http it proves nothing.
fn require_secure(url: &str, insecure: bool) -> Result<(), String> {
    if insecure || url.starts_with("https://") {
        return Ok(());
    }
    Err(format!(
        "Refusing to download Mockly from {}: not https. Use an https mirror, or set {}=1 \
         to allow it (checksums.txt then comes over the same insecure connection).",
        url, ALLOW_INSECURE_ENV
    ))
}

/// Follows at most 10 redirects, each of which must be https unless `insecure`.
fn redirect_policy(insecure: bool) -> reqwest::redirect::Policy {
    reqwest::redirect::Policy::custom(move |attempt| {
        // previous() includes the first URL: as reqwest's Policy::limited(10).
        if attempt.previous().len() > 10 {
            return attempt.error("stopped after 10 redirects");
        }
        match require_secure(attempt.url().as_str(), insecure) {
            Ok(()) => attempt.follow(),
            Err(e) => attempt.error(e),
        }
    })
}

/// The release asset listing every other asset's sha256 (goreleaser's
/// `checksum.name_template` in .goreleaser.yaml). A mirror set with
/// `MOCKLY_DOWNLOAD_BASE_URL` must serve it beside the binaries.
const CHECKSUMS_ASSET: &str = "checksums.txt";

/// Finds `asset`'s sha256 in a sha256sum-style listing (`<hex>  <name>` per
/// line; a `*` before the name marks binary mode).
fn parse_checksum(listing: &str, asset: &str) -> Option<String> {
    listing.lines().find_map(|line| {
        let mut fields = line.split_whitespace();
        let (sum, name) = (fields.next()?, fields.next()?);
        let valid = fields.next().is_none()
            && name.trim_start_matches('*') == asset
            && sum.len() == 64
            && sum.chars().all(|c| c.is_ascii_hexdigit());
        valid.then(|| sum.to_ascii_lowercase())
    })
}

pub(crate) fn binary_name() -> String {
    if cfg!(windows) {
        "mockly.exe".to_owned()
    } else {
        "mockly".to_owned()
    }
}

/// The release asset holding the binary for a Rust `std::env::consts::OS` /
/// `ARCH` pair: goreleaser's archive name_template
/// `mockly-{{ .Os }}-{{ .Arch }}` (.goreleaser.yaml), with `.exe` on Windows.
/// Windows has an amd64 build only, which Windows on Arm runs emulated.
fn asset_name(os: &str, arch: &str) -> Result<String, Box<dyn std::error::Error>> {
    let os = match os {
        "linux" => "linux",
        "macos" => "darwin",
        "windows" => "windows",
        other => return Err(format!("Unsupported OS: {}", other).into()),
    };

    let arch = match arch {
        "x86_64" => "amd64",
        "aarch64" if os == "windows" => "amd64", // no windows/arm64 build: emulated
        "aarch64" => "arm64",
        other => return Err(format!("Unsupported architecture for {}: {}", os, other).into()),
    };

    let name = if os == "windows" {
        format!("mockly-{}-{}.exe", os, arch)
    } else {
        format!("mockly-{}-{}", os, arch)
    };

    Ok(name)
}

/// Test helpers for verifying install logic without touching real env vars.
/// Hidden from public docs but accessible from integration tests.
#[doc(hidden)]
pub mod test_helpers {
    use super::binary_name;

    /// The release asset name for an OS/arch pair (see `install`).
    pub fn asset_name(os: &str, arch: &str) -> Result<String, Box<dyn std::error::Error>> {
        super::asset_name(os, arch)
    }

    /// `asset`'s sha256 in a checksums.txt listing (see `install`).
    pub fn parse_checksum(listing: &str, asset: &str) -> Option<String> {
        super::parse_checksum(listing, asset)
    }

    /// `install`, with `MOCKLY_ALLOW_INSECURE_DOWNLOAD` given instead of read
    /// from the environment.
    pub fn install_allowing_insecure(
        opts: InstallOptions,
        insecure: bool,
    ) -> Result<PathBuf, Box<dyn std::error::Error>> {
        super::install_inner(opts, insecure)
    }

    /// Whether `url` may be downloaded from (see `install`).
    pub fn require_secure(url: &str, insecure: bool) -> Result<(), String> {
        super::require_secure(url, insecure)
    }

    /// Whether a failed start's output is a port conflict (see `MocklyServer::create`).
    pub fn is_port_conflict(msg: &str) -> bool {
        crate::utils::is_port_conflict(msg)
    }
    use crate::types::InstallOptions;
    use std::collections::HashMap;
    use std::path::PathBuf;

    /// Like `get_binary_path` but reads from `env` map instead of real env vars.
    pub fn get_binary_path_with_env(
        bin_dir: Option<&str>,
        env: &HashMap<String, String>,
    ) -> Option<PathBuf> {
        let exe = binary_name();

        if let Some(p) = env.get("MOCKLY_BINARY_PATH") {
            let path = PathBuf::from(p);
            if path.exists() {
                return Some(path);
            }
        }

        if let Some(dir) = bin_dir {
            let path = PathBuf::from(dir).join(&exe);
            if path.exists() {
                return Some(path);
            }
        }

        let default_path = PathBuf::from("bin").join(&exe);
        if default_path.exists() {
            return Some(default_path);
        }

        None
    }

    /// Like `install` but reads from `env` map instead of real env vars.
    pub fn install_with_env(
        opts: InstallOptions,
        env: &HashMap<String, String>,
    ) -> Result<PathBuf, Box<dyn std::error::Error>> {
        if let Some(p) = env.get("MOCKLY_BINARY_PATH") {
            let path = PathBuf::from(p);
            if path.exists() {
                return Ok(path);
            }
        }

        let bin_dir = opts.bin_dir.as_deref().unwrap_or("bin");
        let exe = binary_name();
        let dest = PathBuf::from(bin_dir).join(&exe);

        if dest.exists() && !opts.force {
            return Ok(dest);
        }

        if env.contains_key("MOCKLY_NO_INSTALL") {
            return Err("MOCKLY_NO_INSTALL is set; refusing to download Mockly binary".into());
        }

        Err("Would download binary (skipped in test helper)".into())
    }
}
