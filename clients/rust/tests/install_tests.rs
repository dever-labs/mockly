//! `install()` against a fake release served from a local HTTP server.
//! Run with `MOCKLY_BINARY_PATH`, `MOCKLY_VERSION` and
//! `MOCKLY_DOWNLOAD_BASE_URL` unset (the options passed here win over the
//! last two, the first short-circuits the download).

use mockly_driver::install::test_helpers::{
    asset_name, install_allowing_insecure, parse_checksum, require_secure,
};
use mockly_driver::InstallOptions;
use sha2::{Digest, Sha256};
use std::collections::HashMap;
use std::io::{BufRead, BufReader, Write};
use std::net::TcpListener;
use std::sync::{Arc, Mutex};

/// The names goreleaser gives the raw binaries (.goreleaser.yaml: archives
/// name_template "mockly-{{ .Os }}-{{ .Arch }}", formats: [binary]).
#[test]
fn asset_names_match_the_release() {
    for (os, arch, want) in [
        ("linux", "x86_64", "mockly-linux-amd64"),
        ("linux", "aarch64", "mockly-linux-arm64"),
        ("macos", "x86_64", "mockly-darwin-amd64"),
        ("macos", "aarch64", "mockly-darwin-arm64"),
        ("windows", "x86_64", "mockly-windows-amd64.exe"),
        // No windows/arm64 build: Windows on Arm emulates x64.
        ("windows", "aarch64", "mockly-windows-amd64.exe"),
    ] {
        assert_eq!(asset_name(os, arch).unwrap(), want, "{os}/{arch}");
    }
    for (os, arch) in [("windows", "x86"), ("freebsd", "x86_64"), ("linux", "x86")] {
        assert!(
            asset_name(os, arch).is_err(),
            "{os}/{arch} should be unsupported"
        );
    }
}

fn sha(data: &[u8]) -> String {
    Sha256::digest(data)
        .iter()
        .map(|b| format!("{:02x}", b))
        .collect()
}

#[test]
fn parse_checksum_finds_the_exact_asset() {
    let listing = format!(
        "{}  mockly-linux-amd64.deb\n{} *mockly-linux-amd64\r\n",
        sha(b"deb"),
        sha(b"x").to_uppercase()
    );
    assert_eq!(
        parse_checksum(&listing, "mockly-linux-amd64"),
        Some(sha(b"x"))
    );
    assert_eq!(parse_checksum(&listing, "mockly-linux"), None);
    assert_eq!(
        parse_checksum("abc  mockly-linux-amd64\n", "mockly-linux-amd64"),
        None
    );
}

const BINARY: &[u8] = b"#!/bin/sh\necho fake mockly\n";

/// A route's response: a full body, or a truncated one (the whole length
/// promised in Content-Length, half sent, then the connection closed).
#[derive(Clone)]
enum Body {
    Full(Vec<u8>),
    Truncated(Vec<u8>),
    /// A 302 to this Location.
    Redirect(String),
}

struct Release {
    base: String,
    requested: Arc<Mutex<Vec<String>>>,
}

/// Serves routes (path -> body) over HTTP/1.1 on 127.0.0.1; anything else is
/// a 404. One connection at a time, closed after each response.
fn serve(routes: HashMap<String, Body>) -> Release {
    let listener = TcpListener::bind("127.0.0.1:0").unwrap();
    let base = format!("http://{}", listener.local_addr().unwrap());
    let requested = Arc::new(Mutex::new(Vec::new()));
    let log = requested.clone();
    std::thread::spawn(move || {
        for stream in listener.incoming() {
            let Ok(mut stream) = stream else { continue };
            let mut reader = BufReader::new(stream.try_clone().unwrap());
            let mut request_line = String::new();
            if reader.read_line(&mut request_line).is_err() {
                continue;
            }
            loop {
                let mut header = String::new();
                if reader.read_line(&mut header).is_err() || header.trim().is_empty() {
                    break;
                }
            }
            let path = request_line
                .split_whitespace()
                .nth(1)
                .unwrap_or("")
                .to_owned();
            log.lock().unwrap().push(path.clone());
            let mut location = String::new();
            let (status, body, sent) = match routes.get(&path) {
                Some(Body::Full(b)) => ("200 OK", b.clone(), b.len()),
                Some(Body::Truncated(b)) => ("200 OK", b.clone(), b.len() / 2),
                Some(Body::Redirect(to)) => {
                    location = format!("Location: {to}\r\n");
                    ("302 Found", Vec::new(), 0)
                }
                None => ("404 Not Found", b"not found".to_vec(), 9),
            };
            let _ = write!(
                stream,
                "HTTP/1.1 {}\r\n{}Content-Length: {}\r\nConnection: close\r\n\r\n",
                status,
                location,
                body.len()
            );
            let _ = stream.write_all(&body[..sent]);
            let _ = stream.flush();
        }
    });
    Release { base, requested }
}

/// The fake release is served over plain HTTP.
fn install_http(o: InstallOptions) -> Result<std::path::PathBuf, Box<dyn std::error::Error>> {
    install_allowing_insecure(o, true)
}

fn current_asset() -> String {
    asset_name(std::env::consts::OS, std::env::consts::ARCH)
        .expect("a platform mockly is released for")
}

/// A checksums.txt in goreleaser's format, with the .deb/.rpm entries that
/// share the binary's name prefix.
fn checksums(asset: &str, binary: &[u8]) -> Body {
    Body::Full(
        format!(
            "{}  {asset}.deb\n{}  {asset}\n{}  {asset}.rpm\n",
            sha(b"deb"),
            sha(binary),
            sha(b"rpm")
        )
        .into_bytes(),
    )
}

fn bin_name() -> &'static str {
    if cfg!(windows) {
        "mockly.exe"
    } else {
        "mockly"
    }
}

fn opts(base: &str, bin_dir: &std::path::Path) -> InstallOptions {
    InstallOptions {
        version: Some("v1.2.3".into()),
        base_url: Some(format!("{base}/mirror/")), // a trailing slash is fine
        bin_dir: Some(bin_dir.to_str().unwrap().to_owned()),
        force: false,
    }
}

#[test]
fn install_downloads_and_verifies_the_binary() {
    let asset = current_asset();
    let release = serve(HashMap::from([
        (
            format!("/mirror/v1.2.3/{asset}"),
            Body::Full(BINARY.to_vec()),
        ),
        (
            "/mirror/v1.2.3/checksums.txt".to_owned(),
            checksums(&asset, BINARY),
        ),
    ]));
    let dir = tempfile::tempdir().unwrap();
    let bin_dir = dir.path().join("bin");

    let got = install_http(opts(&release.base, &bin_dir)).unwrap();

    assert_eq!(got, bin_dir.join(bin_name()));
    assert_eq!(std::fs::read(&got).unwrap(), BINARY);
    #[cfg(unix)]
    {
        use std::os::unix::fs::PermissionsExt;
        let mode = std::fs::metadata(&got).unwrap().permissions().mode();
        assert_ne!(
            mode & 0o111,
            0,
            "installed binary mode {mode:o} is not executable"
        );
    }
    let entries: Vec<_> = std::fs::read_dir(&bin_dir).unwrap().collect();
    assert_eq!(entries.len(), 1, "no leftover temporary file");
    assert_eq!(
        *release.requested.lock().unwrap(),
        vec![
            "/mirror/v1.2.3/checksums.txt".to_owned(),
            format!("/mirror/v1.2.3/{asset}")
        ]
    );

    // Installed: a second install downloads nothing.
    install_http(opts(&release.base, &bin_dir)).unwrap();
    assert_eq!(release.requested.lock().unwrap().len(), 2);
}

#[test]
fn install_failures_leave_no_binary() {
    let asset = current_asset();
    let bin = format!("/mirror/v1.2.3/{asset}");
    let sums = "/mirror/v1.2.3/checksums.txt".to_owned();
    let cases: Vec<(&str, HashMap<String, Body>, &str)> = vec![
        (
            "binary missing",
            HashMap::from([(sums.clone(), checksums(&asset, BINARY))]),
            "HTTP 404",
        ),
        (
            "checksums missing",
            HashMap::from([(bin.clone(), Body::Full(BINARY.to_vec()))]),
            "checksums.txt to verify the Mockly binary: HTTP 404",
        ),
        (
            "asset not listed",
            HashMap::from([
                (bin.clone(), Body::Full(BINARY.to_vec())),
                (
                    sums.clone(),
                    Body::Full(format!("{}  mockly-plan9-amd64\n", sha(BINARY)).into_bytes()),
                ),
            ]),
            "has no sha256 for",
        ),
        (
            "checksum mismatch",
            HashMap::from([
                (bin.clone(), Body::Full(b"a tampered binary".to_vec())),
                (sums.clone(), checksums(&asset, BINARY)),
            ]),
            "checksum mismatch",
        ),
        (
            "truncated",
            HashMap::from([
                (bin.clone(), Body::Truncated(BINARY.to_vec())),
                (sums.clone(), checksums(&asset, BINARY)),
            ]),
            "Failed to download Mockly binary from",
        ),
    ];
    for (name, routes, want) in cases {
        let release = serve(routes);
        let dir = tempfile::tempdir().unwrap();
        let bin_dir = dir.path().join("bin");
        let mut o = opts(&release.base, &bin_dir);
        o.force = true;
        let err = install_http(o).expect_err(name).to_string();
        assert!(
            err.contains(want),
            "{name}: error {err:?} should contain {want:?}"
        );
        let left: Vec<_> = std::fs::read_dir(&bin_dir)
            .map(|d| d.collect())
            .unwrap_or_default();
        assert!(left.is_empty(), "{name}: a failed install left {left:?}");
    }
}

#[test]
fn install_refuses_an_http_base_url_without_the_opt_in() {
    let release = serve(HashMap::new());
    let dir = tempfile::tempdir().unwrap();
    let err = install_allowing_insecure(opts(&release.base, dir.path()), false)
        .expect_err("an http:// base URL")
        .to_string();
    assert!(
        err.contains("not https") && err.contains("MOCKLY_ALLOW_INSECURE_DOWNLOAD=1"),
        "{err}"
    );
    assert!(release.requested.lock().unwrap().is_empty());
}

#[test]
fn require_secure_checks_every_url() {
    assert!(require_secure("https://github.com/a", false).is_ok());
    assert!(require_secure("http://mirror/a", false).is_err());
    assert!(require_secure("http://mirror/a", true).is_ok());
}

#[test]
fn install_follows_redirects_up_to_ten() {
    let asset = current_asset();
    // checksums.txt is one hop away; the binary's redirects loop forever.
    let release = serve(HashMap::from([
        (
            "/mirror/v1.2.3/checksums.txt".to_owned(),
            Body::Redirect("/moved/checksums.txt".into()),
        ),
        ("/moved/checksums.txt".to_owned(), checksums(&asset, BINARY)),
        (
            format!("/mirror/v1.2.3/{asset}"),
            Body::Redirect(format!("/mirror/v1.2.3/{asset}")),
        ),
    ]));
    let dir = tempfile::tempdir().unwrap();
    let mut o = opts(&release.base, dir.path());
    o.force = true;
    let err = install_http(o).expect_err("a redirect loop").to_string();
    assert!(err.contains("redirect"), "{err}");
    let requested = release.requested.lock().unwrap();
    assert_eq!(
        requested[..2],
        ["/mirror/v1.2.3/checksums.txt", "/moved/checksums.txt"]
    );
    assert_eq!(
        requested.len(),
        2 + 11,
        "the first request and 10 redirects: {requested:?}"
    );
}
