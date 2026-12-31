//! Starting with mock packs, against a fake mockly (tests/fixtures/fake_mockly.py)
//! that records how it was started to record.json beside itself, writes the
//! content of write-lock (if any) as the new mockly.lock, and serves
//! /api/protocols.
#![cfg(unix)]

use mockly_driver::{registry_token_env_var, MocklyServer, PackOptions, ServerOptions};
use std::collections::HashMap;
use std::fs;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};

struct Fake {
    dir: tempfile::TempDir,
    bin: PathBuf,
}

fn fake() -> Fake {
    let dir = tempfile::tempdir().unwrap();
    let bin = dir.path().join("mockly");
    fs::copy(
        Path::new(env!("CARGO_MANIFEST_DIR")).join("tests/fixtures/fake_mockly.py"),
        &bin,
    )
    .unwrap();
    fs::set_permissions(&bin, fs::Permissions::from_mode(0o755)).unwrap();
    Fake { dir, bin }
}

impl Fake {
    fn start(&self, packs: PackOptions) -> Result<MocklyServer, Box<dyn std::error::Error>> {
        MocklyServer::start_binary_with_packs(&self.bin, ServerOptions::default(), packs)
    }

    fn record(&self) -> serde_json::Value {
        serde_json::from_str(&fs::read_to_string(self.dir.path().join("record.json")).unwrap())
            .unwrap()
    }
}

fn args(rec: &serde_json::Value) -> Vec<String> {
    rec["args"]
        .as_array()
        .unwrap()
        .iter()
        .map(|a| a.as_str().unwrap().to_string())
        .collect()
}

#[test]
fn packs_are_written_to_the_config() {
    let f = fake();
    let _s = f
        .start(PackOptions {
            packs: vec![
                "localhost:5000/acme/pay:^1.0.0".into(),
                "team/o'neil".into(),
            ],
            ..Default::default()
        })
        .unwrap();
    let rec = f.record();
    assert!(rec["config"]
        .as_str()
        .unwrap()
        .contains("packs:\n  - ref: 'localhost:5000/acme/pay:^1.0.0'\n  - ref: 'team/o''neil'\n"));
    let a = args(&rec);
    assert!(!a.contains(&"--frozen-lockfile".to_string()) && !a.contains(&"--offline".to_string()));
}

#[test]
fn create_without_packs_has_no_packs_block() {
    let f = fake();
    let _s = f.start(PackOptions::default()).unwrap();
    assert!(!f.record()["config"].as_str().unwrap().contains("packs:"));
}

#[test]
fn frozen_lockfile_and_offline_flags() {
    let f = fake();
    let _s = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            frozen_lockfile: true,
            offline: true,
            ..Default::default()
        })
        .unwrap();
    let a = args(&f.record());
    for flag in ["--frozen-lockfile", "--offline"] {
        assert!(a.contains(&flag.to_string()), "{flag} missing from {a:?}");
    }
    assert!(!a.contains(&"--deny-yanked".to_string()), "{a:?}");
}

#[test]
fn deny_yanked_flag() {
    let f = fake();
    let _s = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            deny_yanked: true,
            ..Default::default()
        })
        .unwrap();
    assert!(args(&f.record()).contains(&"--deny-yanked".to_string()));
}

#[test]
fn deny_yanked_with_offline_is_rejected_before_starting() {
    let f = fake();
    let packs = PackOptions {
        packs: vec!["a/b:1.0.0".into()],
        offline: true,
        deny_yanked: true,
        ..Default::default()
    };
    let err = f.start(packs.clone()).err().expect("start should fail").to_string();
    assert!(err.contains("can't be combined with offline"), "{err}");
    assert!(!f.dir.path().join("record.json").exists());
    let err = MocklyServer::create_with_packs(ServerOptions::default(), packs)
        .err()
        .expect("create should fail")
        .to_string();
    assert!(err.contains("can't be combined with offline"), "{err}");
}

#[test]
fn zero_startup_timeout_is_rejected() {
    let f = fake();
    let err = f
        .start(PackOptions {
            startup_timeout: Some(std::time::Duration::ZERO),
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert!(err.contains("startup_timeout must be positive"), "{err}");
    assert!(!f.dir.path().join("record.json").exists());
}

#[test]
fn huge_startup_timeout_does_not_overflow() {
    let f = fake();
    let server = f
        .start(PackOptions {
            startup_timeout: Some(std::time::Duration::MAX),
            ..Default::default()
        })
        .expect("start");
    drop(server);
}

#[test]
fn missing_lock_file_fails_fast_without_update_lock() {
    let f = fake();
    let lock = f.dir.path().join("missing.lock");
    let err = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            lock_file: Some(lock.clone()),
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert_eq!(err, format!("lockFile {} does not exist", lock.display()));
    assert!(!f.dir.path().join("record.json").exists());
}

#[test]
fn update_lock_without_lock_file_is_rejected() {
    let f = fake();
    let err = f
        .start(PackOptions {
            update_lock: true,
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert!(err.contains("update_lock needs a lock_file"), "{err}");
}

#[test]
fn startup_timeout_is_honoured() {
    let f = fake();
    fs::write(f.dir.path().join("hang"), "").unwrap();
    let t = std::time::Instant::now();
    let err = f
        .start(PackOptions {
            startup_timeout: Some(std::time::Duration::from_millis(300)),
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert!(err.contains("did not become ready"), "{err}");
    assert!(t.elapsed() < std::time::Duration::from_secs(4), "took {:?}", t.elapsed());
}

#[test]
fn lock_is_copied_in_and_not_written_back_by_default() {
    let f = fake();
    let lock = f.dir.path().join("project.lock");
    fs::write(&lock, "version: 1\nend: true\n").unwrap();
    fs::write(
        f.dir.path().join("write-lock"),
        "version: 1\nchanged\nend: true\n",
    )
    .unwrap();
    let _s = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            lock_file: Some(lock.clone()),
            ..Default::default()
        })
        .unwrap();
    assert_eq!(f.record()["lock_before"], "version: 1\nend: true\n");
    assert_eq!(
        fs::read_to_string(&lock).unwrap(),
        "version: 1\nend: true\n"
    );
}

#[test]
fn update_lock_writes_the_new_lock_back() {
    let f = fake();
    let lock = f.dir.path().join("project.lock"); // does not exist yet
    fs::write(
        f.dir.path().join("write-lock"),
        "version: 1\nnew\nend: true\n",
    )
    .unwrap();
    let _s = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            lock_file: Some(lock.clone()),
            update_lock: true,
            ..Default::default()
        })
        .unwrap();
    assert!(f.record()["lock_before"].is_null());
    assert_eq!(
        fs::read_to_string(&lock).unwrap(),
        "version: 1\nnew\nend: true\n"
    );
}

#[test]
fn config_dir_is_removed_on_drop() {
    let f = fake();
    let s = f.start(PackOptions::default()).unwrap();
    let cfg = PathBuf::from(&args(&f.record())[2]);
    assert_eq!(cfg.file_name().unwrap(), "mockly.yaml");
    assert!(cfg.exists());
    drop(s);
    assert!(!cfg.parent().unwrap().exists());
}

#[test]
fn registry_tokens_reach_the_process_only() {
    let f = fake();
    let mut tokens = HashMap::new();
    tokens.insert("localhost:5055".to_string(), "tok-a".to_string());
    tokens.insert("mockly-packs.dever.dk".to_string(), "tok-b".to_string());
    let packs = PackOptions {
        registry_tokens: tokens,
        ..Default::default()
    };
    assert!(
        !format!("{:?}", packs).contains("tok-"),
        "Debug prints a token"
    );
    let _s = f.start(packs).unwrap();
    let rec = f.record();
    assert_eq!(
        rec["token_env"]["MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"],
        "tok-a"
    );
    assert_eq!(
        rec["token_env"]["MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK"],
        "tok-b"
    );
    assert!(std::env::var("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055").is_err());
    assert!(!(args(&rec).join(" ") + rec["config"].as_str().unwrap()).contains("tok-"));
}

#[test]
fn exit_during_startup_fails_without_the_token() {
    let f = fake();
    fs::write(
        f.dir.path().join("fail"),
        "Error: pack: mockly.lock is missing",
    )
    .unwrap();
    let mut tokens = HashMap::new();
    tokens.insert("localhost:5055".to_string(), "s3cr3t".to_string());
    let err = f
        .start(PackOptions {
            packs: vec!["a/b:1.0.0".into()],
            frozen_lockfile: true,
            registry_tokens: tokens,
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert!(err.contains("mockly.lock is missing"), "{err}");
    assert!(!err.contains("s3cr3t"));
}

#[test]
fn invalid_registry_host_names_host_not_token() {
    let f = fake();
    let mut tokens = HashMap::new();
    tokens.insert("bad host".to_string(), "s3cr3t".to_string());
    let err = f
        .start(PackOptions {
            registry_tokens: tokens,
            ..Default::default()
        })
        .err()
        .expect("start should fail")
        .to_string();
    assert!(err.contains("bad host") && !err.contains("s3cr3t"), "{err}");
}

#[test]
fn registry_token_env_var_matches_mockly() {
    for (host, want) in [
        (
            "mockly-packs.dever.dk",
            "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK",
        ),
        (
            "mockly-registry.acme.internal:5000",
            "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000",
        ),
        ("localhost:5055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"),
        ("LocalHost.:05055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"),
        ("packs-acme.com", "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM"),
        ("127.0.0.1:5000", "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000"),
        (
            "[::1]:5000",
            "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000",
        ),
        (
            "[::ffff:1.2.3.4]",
            "MOCKLY_REGISTRY_TOKEN__00000000000000000000FFFF01020304",
        ),
    ] {
        assert_eq!(registry_token_env_var(host).unwrap(), want, "{host}");
    }
    for bad in [
        "",
        "bad host",
        "-x.com",
        "x.com:",
        "x.com:0",
        "x.com:70000",
        "[::1",
        "[1.2.3.4]",
        "a_b.com",
    ] {
        assert!(registry_token_env_var(bad).is_err(), "{bad:?} accepted");
    }
}
