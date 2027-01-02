//! Smoke test of the driver against a real mockly binary (the unit tests
//! use the fake in clients/fake-mockly): start, add a mock, hit it, read its
//! calls, activate a scenario, set and clear a fault, reset and stop; and a
//! pack from a local registry, addressed through the `*_in_pack` helpers.
//! Needs MOCKLY_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo
//! root); skipped without it, except on CI (CI=true), where that fails:
//!
//!     MOCKLY_BINARY=/tmp/mockly cargo test --test real_binary_tests

use mockly_driver::{
    get_free_port, pack_id, registry_token_env_var, FaultConfig, Mock, MockRequest, MockResponse,
    MocklyServer, PackEntry, PackOptions, Scenario, ScenarioPatch, ServerOptions, ALLOW_WEBHOOKS,
};
use std::collections::HashMap;
use std::fs;
use std::process::{Child, Command, Stdio};
use std::time::{Duration, Instant};

/// MOCKLY_BINARY, or None locally without it; on CI a missing MOCKLY_BINARY
/// is a failure, not a silent pass.
fn binary() -> Option<String> {
    match std::env::var("MOCKLY_BINARY") {
        Ok(bin) if !bin.is_empty() => Some(bin),
        _ => {
            let ci = std::env::var("CI").is_ok_and(|v| v.eq_ignore_ascii_case("true"));
            assert!(
                !ci,
                "MOCKLY_BINARY is not set on CI: build mockly and point MOCKLY_BINARY at it"
            );
            eprintln!("MOCKLY_BINARY not set; skipping");
            None
        }
    }
}

fn hit(server: &MocklyServer, path: &str) -> (u16, String) {
    let resp = reqwest::blocking::get(format!("{}{}", server.http_base, path)).unwrap();
    (resp.status().as_u16(), resp.text().unwrap())
}

fn patch(status: u16, body: &str) -> ScenarioPatch {
    ScenarioPatch {
        mock_id: "hello".into(),
        status: Some(status),
        body: Some(body.into()),
        headers: None,
        delay: None,
        disabled: None,
    }
}

#[test]
fn drives_a_real_mockly() {
    let Some(bin) = binary() else { return };
    let mut server = MocklyServer::start_binary_with_packs(
        std::path::Path::new(&bin),
        ServerOptions {
            scenarios: vec![Scenario {
                id: "from-config".into(),
                name: "From config".into(),
                description: None,
                patches: vec![patch(201, "configured")],
            }],
        },
        PackOptions::default(),
    )
    .expect("start mockly");

    server
        .add_mock(&Mock {
            id: "hello".into(),
            request: MockRequest {
                method: "GET".into(),
                path: "/hello".into(),
                headers: HashMap::new(),
            },
            response: MockResponse {
                status: 200,
                body: Some("hi".into()),
                headers: HashMap::new(),
                delay: None,
            },
        })
        .unwrap();
    assert_eq!(hit(&server, "/hello"), (200, "hi".into()));

    let calls = server.get_calls("hello").unwrap();
    assert_eq!(calls.count, 1);
    assert_eq!(calls.calls[0].path, "/hello");
    let base = server.http_base.clone();
    let caller =
        std::thread::spawn(move || reqwest::blocking::get(format!("{base}/hello")).map(|_| ()));
    assert!(server.wait_for_calls("hello", 2, 5).unwrap().count >= 2);
    caller.join().unwrap().unwrap();

    // A scenario from the generated config, and one created through the API.
    server.activate_scenario("from-config").unwrap();
    assert_eq!(hit(&server, "/hello"), (201, "configured".into()));
    server.deactivate_scenario("from-config").unwrap();
    server
        .create_scenario(&Scenario {
            id: "down".into(),
            name: "Down".into(),
            description: None,
            patches: vec![patch(503, "down")],
        })
        .unwrap();
    server.activate_scenario("down").unwrap();
    assert_eq!(hit(&server, "/hello"), (503, "down".into()));
    assert_eq!(
        server.list_active_scenarios().unwrap().active,
        vec!["down".to_owned()]
    );
    server.deactivate_scenario("down").unwrap();

    server
        .set_fault(&FaultConfig {
            enabled: true,
            delay: None,
            status: Some(502),
            error_rate: None,
        })
        .unwrap();
    assert_eq!(hit(&server, "/hello").0, 502);
    server.clear_fault().unwrap();
    assert_eq!(hit(&server, "/hello"), (200, "hi".into()));

    server.reset().unwrap();
    assert!(server.list_mocks().unwrap().iter().all(|m| m.id != "hello"));

    let api = server.api_base.clone();
    server.stop().unwrap();
    assert!(reqwest::blocking::get(format!("{api}/api/protocols")).is_err());
}

/// `mockly registry serve`, killed when dropped.
struct Registry {
    child: Child,
    log: std::path::PathBuf,
}

impl Drop for Registry {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

fn http_get(url: &str) -> (u16, String) {
    let resp = reqwest::blocking::get(url).unwrap();
    (resp.status().as_u16(), resp.text().unwrap())
}

#[test]
fn serves_a_pack_and_drives_its_scenarios_and_state() {
    let Some(bin) = binary() else { return };
    let dir = tempfile::tempdir().unwrap();
    let reg_port = get_free_port().unwrap();
    let served_port = get_free_port().unwrap();
    let port_offset: u16 = 7;
    let host = format!("localhost:{reg_port}");
    let token = "e2e-registry-token";

    // A local registry to publish the pack to.
    let registry_yaml = dir.path().join("registry.yaml");
    fs::write(
        &registry_yaml,
        format!(
            "listen: \"127.0.0.1:{reg_port}\"\nstorage: {:?}\ntokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: [\"*\"]\n",
            dir.path().join("storage").to_string_lossy()
        ),
    )
    .unwrap();
    let log = dir.path().join("registry.log");
    let out = fs::File::create(&log).unwrap();
    let registry = Registry {
        child: Command::new(&bin)
            .args(["registry", "serve", "--config"])
            .arg(&registry_yaml)
            .env("E2E_REGISTRY_TOKEN", token)
            .stdout(out.try_clone().unwrap())
            .stderr(out)
            .spawn()
            .expect("start the registry"),
        log,
    };
    let deadline = Instant::now() + Duration::from_secs(15);
    while !reqwest::blocking::get(format!("http://127.0.0.1:{reg_port}/readyz"))
        .is_ok_and(|r| r.status().is_success())
    {
        assert!(
            Instant::now() < deadline,
            "registry not ready: {}",
            fs::read_to_string(&registry.log).unwrap_or_default()
        );
        std::thread::sleep(Duration::from_millis(100));
    }

    // The pack declares served_port - port_offset; the entry moves it to served_port.
    let src = dir.path().join("src");
    fs::create_dir(&src).unwrap();
    fs::write(src.join("pack.yaml"), "description: rust driver e2e pack\n").unwrap();
    fs::write(
        src.join("mockly.yaml"),
        format!(
            "protocols:\n  http:\n    enabled: true\n    port: {}\n    mocks:\n      - id: hello\n        request: {{method: GET, path: /hello}}\n        response: {{status: 200, body: 'from-pack{{{{state \"mode\"}}}}'}}\nscenarios:\n  - id: down\n    name: Down\n    patches:\n      - mock_id: hello\n        status: 503\n        body: pack-down\n",
            served_port - port_offset
        ),
    )
    .unwrap();
    let publish = Command::new(&bin)
        .arg("publish")
        .arg(&src)
        .args(["-t", &format!("{host}/acme/hello:1.0.0")])
        .env(registry_token_env_var(&host).unwrap(), token)
        .stdin(Stdio::null())
        .output()
        .unwrap();
    assert!(
        publish.status.success(),
        "mockly publish: {}{}",
        String::from_utf8_lossy(&publish.stdout),
        String::from_utf8_lossy(&publish.stderr)
    );

    let reference = format!("{host}/acme/hello:^1.0.0");
    let server = MocklyServer::start_binary_with_packs(
        std::path::Path::new(&bin),
        ServerOptions::default(),
        PackOptions {
            pack_entries: vec![PackEntry::new(reference.as_str())
                .port_offset(port_offset.into())
                .path_prefix("/p")
                .allow([ALLOW_WEBHOOKS])],
            ..Default::default()
        },
    )
    .expect("start mockly with the pack");
    let hello = format!("http://127.0.0.1:{served_port}/p/hello");
    assert_eq!(http_get(&hello), (200, "from-pack".into()));

    let pack = pack_id(&reference).unwrap();
    assert_eq!(pack, format!("{host}/acme/hello"));
    let pack = Some(pack.as_str());

    // The pack's own state namespace, not the local one.
    let mut state = HashMap::new();
    state.insert("mode".to_string(), "-on".to_string());
    server.set_state_in_pack(pack, &state).unwrap();
    assert_eq!(http_get(&hello), (200, "from-pack-on".into()));
    assert_eq!(
        server
            .get_state_in_pack(pack)
            .unwrap()
            .get("mode")
            .map(String::as_str),
        Some("-on")
    );
    assert!(!server.get_state().unwrap().contains_key("mode"));

    // The pack's scenario: not found without the pack.
    assert!(server.activate_scenario("down").is_err());
    server.activate_scenario_in_pack(pack, "down").unwrap();
    assert_eq!(http_get(&hello), (503, "pack-down".into()));
    assert_eq!(
        server.get_scenario_in_pack(pack, "down").unwrap().name,
        "Down"
    );
    server.deactivate_scenario_in_pack(pack, "down").unwrap();
    assert_eq!(http_get(&hello).0, 200);

    server.delete_state_in_pack(pack, "mode").unwrap();
    assert_eq!(http_get(&hello), (200, "from-pack".into()));
    drop(server);
    drop(registry);
}
