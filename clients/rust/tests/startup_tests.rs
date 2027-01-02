//! The retry on a port conflict, against the fake mockly
//! (clients/fake-mockly, see tests/common): with a port-conflicts file holding N
//! beside it, its first N starts fail with mockly's "address already in
//! use", and every start appends its API port to attempts.

mod common;

use common::fake;
use mockly_driver::{MocklyServer, PackOptions, ServerOptions};
use std::fs;
use std::path::Path;

fn attempts(dir: &Path) -> Vec<String> {
    fs::read_to_string(dir.join("attempts"))
        .unwrap()
        .split_whitespace()
        .map(str::to_owned)
        .collect()
}

fn start(bin: &Path) -> Result<MocklyServer, Box<dyn std::error::Error>> {
    MocklyServer::start_binary_with_packs(bin, ServerOptions::default(), PackOptions::default())
}

#[test]
fn retries_on_fresh_ports_until_the_server_starts() {
    let Some((dir, bin)) = fake() else { return };
    fs::write(dir.path().join("port-conflicts"), "3").unwrap();
    let server = start(&bin).expect("the fourth attempt starts");
    let ports = attempts(dir.path());
    assert_eq!(ports.len(), 4, "three conflicts, then success: {ports:?}");
    let distinct: std::collections::HashSet<_> = ports.iter().collect();
    assert_eq!(distinct.len(), 4, "a retry reused a port: {ports:?}");
    assert_eq!(ports[3], server.api_port.to_string());
    let resp = reqwest::blocking::get(format!("{}/api/protocols", server.api_base)).unwrap();
    assert!(resp.status().is_success());
}

#[test]
fn gives_up_after_the_last_retry() {
    let Some((dir, bin)) = fake() else { return };
    fs::write(dir.path().join("port-conflicts"), "100").unwrap();
    let err = start(&bin)
        .err()
        .expect("every attempt conflicts")
        .to_string();
    assert!(err.contains("after 4 attempts (port conflict)"), "{err}");
    assert!(err.contains("address already in use"), "{err}");
    assert_eq!(attempts(dir.path()).len(), 4);
}

#[test]
fn does_not_retry_another_failure() {
    let Some((dir, bin)) = fake() else { return };
    fs::write(dir.path().join("fail"), "Error: loading config: boom").unwrap();
    let err = start(&bin).err().expect("the fake fails").to_string();
    assert!(err.contains("boom"), "{err}");
    assert_eq!(attempts(dir.path()).len(), 1);
}

#[test]
fn a_chatty_stderr_does_not_block_mockly() {
    // mockly logs request-time errors to stderr; more than a pipe holds must
    // not hang it.
    let Some((dir, bin)) = fake() else { return };
    fs::write(dir.path().join("log-requests"), "").unwrap();
    let server = start(&bin).expect("start");
    let client = reqwest::blocking::Client::builder()
        .timeout(std::time::Duration::from_secs(5))
        .build()
        .unwrap();
    for _ in 0..2 {
        let resp = client
            .get(format!("{}/api/protocols", server.api_base))
            .send()
            .unwrap();
        assert!(resp.status().is_success());
    }
}
