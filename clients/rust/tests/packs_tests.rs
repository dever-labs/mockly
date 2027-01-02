//! Starting with mock packs, against the fake mockly (clients/fake-mockly,
//! see tests/common) that records how it was started to record.json beside
//! itself, writes the content of write-lock (if any) as the new mockly.lock,
//! and serves /api/protocols.

mod common;

use mockly_driver::{
    pack_id_with_default_host, registry_token_env_var, MocklyServer, PackEntry, PackOptions,
    ServerOptions, ALLOW_LOCAL_NETWORK, ALLOW_WEBHOOKS,
};
use std::collections::HashMap;
use std::fs;
use std::path::PathBuf;

struct Fake {
    dir: tempfile::TempDir,
    bin: PathBuf,
}

fn fake() -> Option<Fake> {
    common::fake().map(|(dir, bin)| Fake { dir, bin })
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
    let Some(f) = fake() else { return };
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
    assert!(rec["config"].as_str().unwrap().contains(
        "packs:\n  - ref: \"localhost:5000/acme/pay:^1.0.0\"\n  - ref: \"team/o'neil\"\n"
    ));
    let a = args(&rec);
    assert!(!a.contains(&"--frozen-lockfile".to_string()) && !a.contains(&"--offline".to_string()));
}

#[test]
fn create_without_packs_has_no_packs_block() {
    let Some(f) = fake() else { return };
    let _s = f.start(PackOptions::default()).unwrap();
    assert!(!f.record()["config"].as_str().unwrap().contains("packs:"));
}

#[test]
fn frozen_lockfile_and_offline_flags() {
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
    let packs = PackOptions {
        packs: vec!["a/b:1.0.0".into()],
        offline: true,
        deny_yanked: true,
        ..Default::default()
    };
    let err = f
        .start(packs.clone())
        .err()
        .expect("start should fail")
        .to_string();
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    assert!(
        t.elapsed() < std::time::Duration::from_secs(4),
        "took {:?}",
        t.elapsed()
    );
}

#[test]
fn lock_is_copied_in_and_not_written_back_by_default() {
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
    let s = f.start(PackOptions::default()).unwrap();
    let cfg = PathBuf::from(&args(&f.record())[2]);
    assert_eq!(cfg.file_name().unwrap(), "mockly.yaml");
    assert!(cfg.exists());
    drop(s);
    assert!(!cfg.parent().unwrap().exists());
}

#[test]
fn registry_tokens_reach_the_process_only() {
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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
    let Some(f) = fake() else { return };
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

#[test]
fn pack_entries_are_written_after_the_packs() {
    let Some(f) = fake() else { return };
    let _s = f
        .start(PackOptions {
            packs: vec!["a/plain:1.0.0".into()],
            pack_entries: vec![PackEntry::new("localhost:5000/acme/hooks:1.0.0")
                .port_offset(100)
                .path_prefix("/hooks")
                .allow([ALLOW_WEBHOOKS, ALLOW_LOCAL_NETWORK])],
            ..Default::default()
        })
        .unwrap();
    let rec = f.record();
    let config = rec["config"].as_str().unwrap();
    assert!(
        config.contains(
            "packs:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"localhost:5000/acme/hooks:1.0.0\"\n    \
             path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\", \"local-network\"]\n"
        ),
        "{config}"
    );
}

#[test]
fn an_invalid_pack_entry_is_rejected_before_starting() {
    let Some(f) = fake() else { return };
    let Err(err) = f.start(PackOptions {
        pack_entries: vec![PackEntry::new("a/b").port_offset(70000)],
        ..Default::default()
    }) else {
        panic!("started with an invalid pack entry");
    };
    assert!(err.to_string().contains("port_offset 70000"), "{err}");
    assert!(!f.dir.path().join("record.json").exists());
}

// The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
#[test]
fn pack_id_mirrors_mockly() {
    for (reference, want) in [
        (
            "payments-team/payments-api",
            "mockly-packs.dever.dk/payments-team/payments-api",
        ),
        (
            "payments-team/payments-api:2.3.0",
            "mockly-packs.dever.dk/payments-team/payments-api",
        ),
        (
            "mockly-registry.acme.internal/payments-team/payments-api:^2.3.0",
            "mockly-registry.acme.internal/payments-team/payments-api",
        ),
        ("localhost:5000/ns/name:1.0.0", "localhost:5000/ns/name"),
        ("localhost/ns/name", "localhost/ns/name"),
        ("acme.example/a/b:~1.4.0", "acme.example/a/b"),
        ("a.io/ns/name:latest", "a.io/ns/name"),
        ("a.io/ns/name:1.2.3-rc.1", "a.io/ns/name"),
        ("a.io/my.ns/my-name_v2", "a.io/my.ns/my-name_v2"),
        ("[::1]:5000/ns/name:1.0.0", "[::1]:5000/ns/name"),
        ("  acme/api:^1.0.0  ", "mockly-packs.dever.dk/acme/api"),
        ("[::1]/ns/n", "[::1]/ns/n"),
        ("a/b#frag", "mockly-packs.dever.dk/a/b"),
        ("A.Example.COM/ns/name:1.0.0", "A.Example.COM/ns/name"),
    ] {
        assert_eq!(
            pack_id_with_default_host(reference, "mockly-packs.dever.dk").as_deref(),
            Ok(want),
            "{reference}"
        );
    }
    for reference in [
        "",
        "   ",
        "just-a-name",
        "a.io/too/many/segments",
        "a.io/ns/name:",
        "a.io/UPPER/name",
        "a.io/ns/Name",
        "a.io/ns/-bad",
        "a.io/ns/bad-",
        "acme/api\n:1.0.0",
    ] {
        assert!(
            pack_id_with_default_host(reference, "x.io").is_err(),
            "{reference:?}"
        );
    }
    assert_eq!(
        pack_id_with_default_host("team/api:1.0.0", "packs.acme.internal").unwrap(),
        "packs.acme.internal/team/api"
    );
}

#[test]
fn pack_entry_validation_mirrors_mockly() {
    for (entry, want) in [
        (PackEntry::new(" "), "ref must not be empty"),
        (
            PackEntry::new("a/b").port_offset(65535),
            "port_offset 65535 is out of range",
        ),
        (PackEntry::new("a/b").path_prefix("orders"), "path_prefix"),
        (PackEntry::new("a/b").path_prefix("/orders/"), "path_prefix"),
        (PackEntry::new("a/b").path_prefix("/a//b"), "path_prefix"),
        (PackEntry::new("a/b").path_prefix("/a/.."), "path_prefix"),
        (PackEntry::new("a/b").path_prefix("/{id}"), "path_prefix"),
        (
            PackEntry::new("a/b").path_prefix("/orders\n"),
            "path_prefix",
        ),
        (
            PackEntry::new("a/b").allow(["webhook"]),
            "unknown capability \"webhook\"",
        ),
        (PackEntry::new("a/b").allow([ALLOW_LOCAL_NETWORK]), "needs"),
    ] {
        let err = entry.validate().unwrap_err();
        assert!(err.contains(want), "{entry:?}: {err}");
    }
    PackEntry::new("a/b")
        .port_offset(65534)
        .path_prefix("/api/v2.1~x_y-z")
        .allow(["snmp-traps", "local-network", "global-faults"])
        .validate()
        .unwrap();
    // Duplicates are fine, as in mockly.
    PackEntry::new("a/b")
        .allow([ALLOW_WEBHOOKS, ALLOW_WEBHOOKS])
        .validate()
        .unwrap();
    assert_eq!(PackEntry::from("a/b"), PackEntry::new("a/b"));
}

#[test]
fn an_empty_plain_ref_is_rejected_before_starting() {
    let Some(f) = fake() else { return };
    let Err(err) = f.start(PackOptions {
        packs: vec![" ".into()],
        ..Default::default()
    }) else {
        panic!("started with an empty ref");
    };
    assert!(err.to_string().contains("ref must not be empty"), "{err}");
}
