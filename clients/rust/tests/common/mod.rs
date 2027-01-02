//! The fake mockly the unit tests start instead of the real binary: the
//! shared Go program in clients/fake-mockly (see its main.go for the files
//! that drive it), built once per test binary, or MOCKLY_FAKE_BINARY.
#![allow(dead_code)]

use std::fs;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::sync::OnceLock;

/// The binary's file name on this platform.
pub const EXE_NAME: &str = if cfg!(windows) {
    "mockly.exe"
} else {
    "mockly"
};

/// Whether this runs on CI (GitHub Actions sets CI=true).
pub fn on_ci() -> bool {
    std::env::var("CI").is_ok_and(|v| v.eq_ignore_ascii_case("true"))
}

/// The built fake, or None (with the reason printed) when Go isn't installed
/// outside CI; on CI that is a failure.
fn built() -> Option<&'static Path> {
    static BUILT: OnceLock<Option<PathBuf>> = OnceLock::new();
    BUILT
        .get_or_init(|| {
            if let Some(p) = std::env::var_os("MOCKLY_FAKE_BINARY") {
                return Some(PathBuf::from(p));
            }
            let src = Path::new(env!("CARGO_MANIFEST_DIR")).join("../fake-mockly");
            // Kept for the test binary's lifetime; the OS temp dir cleans it up.
            let out = tempfile::Builder::new()
                .prefix("fake-mockly-")
                .tempdir()
                .unwrap()
                .keep()
                .join(EXE_NAME);
            match Command::new("go")
                .arg("build")
                .arg("-o")
                .arg(&out)
                .arg(".")
                .current_dir(&src)
                .output()
            {
                Ok(o) if o.status.success() => Some(out),
                Ok(o) => panic!(
                    "go build of {}: {}",
                    src.display(),
                    String::from_utf8_lossy(&o.stderr)
                ),
                Err(e) => {
                    assert!(
                        !on_ci(),
                        "the fake mockly needs Go on CI (or MOCKLY_FAKE_BINARY): {e}"
                    );
                    eprintln!("go not found ({e}); skipping the fake-mockly tests");
                    None
                }
            }
        })
        .as_deref()
}

/// A copy of the fake in a directory of its own (the files that drive it go
/// beside it), or None when the test should be skipped.
pub fn fake() -> Option<(tempfile::TempDir, PathBuf)> {
    let src = built()?;
    let dir = tempfile::tempdir().unwrap();
    let bin = dir.path().join(EXE_NAME);
    // A hard link, not a copy: a copy holds the new file open for writing,
    // and a mockly another test thread forks meanwhile inherits that handle,
    // so executing the copy fails with ETXTBSY ("Text file busy").
    if fs::hard_link(src, &bin).is_err() {
        fs::copy(src, &bin).unwrap();
    }
    Some((dir, bin))
}
