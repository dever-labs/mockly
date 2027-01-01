//! Smoke test of the driver against a real mockly binary (the unit tests
//! use tests/fixtures/fake_mockly.py): start, add a mock, hit it, read its
//! calls, activate a scenario, set and clear a fault, reset and stop. Needs
//! MOCKLY_E2E_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo
//! root); skipped without it:
//!
//!     MOCKLY_E2E_BINARY=/tmp/mockly cargo test --test real_binary_tests

use mockly_driver::{
    FaultConfig, Mock, MockRequest, MockResponse, MocklyServer, PackOptions, Scenario,
    ScenarioPatch, ServerOptions,
};
use std::collections::HashMap;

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
    let Ok(bin) = std::env::var("MOCKLY_E2E_BINARY") else {
        eprintln!("MOCKLY_E2E_BINARY not set; skipping");
        return;
    };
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
