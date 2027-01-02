use crate::install::install;
use crate::types::{
    ActiveScenariosResponse, CallEntry, CallSummary, FaultConfig, InstallOptions, Mock,
    MockResponsePatch, PackOptions, Scenario, ServerOptions,
};
use crate::utils::{get_free_port, is_port_conflict};
use std::collections::HashMap;
use std::io::Write;
use std::process::{Child, Command, Stdio};
use tempfile::NamedTempFile;

pub struct MocklyServer {
    pub http_port: u16,
    pub api_port: u16,
    pub http_base: String,
    pub api_base: String,
    proc: Child,
    client: reqwest::blocking::Client,
    /// The temp directory holding the generated config, removed on drop.
    _config_dir: Option<tempfile::TempDir>,
}

impl MocklyServer {
    /// Start server using an already-installed binary. Retries up to 3 times on port conflict.
    pub fn create(opts: ServerOptions) -> Result<Self, Box<dyn std::error::Error>> {
        let bin = crate::install::get_binary_path(None)
            .ok_or("Mockly binary not found; use MocklyServer::ensure() to install it first")?;
        start_with_retries(&bin, opts, &PackOptions::default(), 3)
    }

    /// Install the binary if needed, then start the server.
    pub fn ensure(
        opts: ServerOptions,
        install_opts: InstallOptions,
    ) -> Result<Self, Box<dyn std::error::Error>> {
        let bin = install(install_opts)?;
        start_with_retries(&bin, opts, &PackOptions::default(), 3)
    }

    /// [`create`](Self::create), with mock packs merged in at startup (see [`PackOptions`]).
    pub fn create_with_packs(
        opts: ServerOptions,
        packs: PackOptions,
    ) -> Result<Self, Box<dyn std::error::Error>> {
        check_pack_options(&packs)?;
        let bin = crate::install::get_binary_path(None)
            .ok_or("Mockly binary not found; use MocklyServer::ensure() to install it first")?;
        start_with_retries(&bin, opts, &packs, 3)
    }

    /// [`ensure`](Self::ensure), with mock packs merged in at startup (see [`PackOptions`]).
    pub fn ensure_with_packs(
        opts: ServerOptions,
        packs: PackOptions,
        install_opts: InstallOptions,
    ) -> Result<Self, Box<dyn std::error::Error>> {
        check_pack_options(&packs)?;
        let bin = install(install_opts)?;
        start_with_retries(&bin, opts, &packs, 3)
    }

    /// Starts `bin` (tests use a fake mockly).
    #[doc(hidden)]
    pub fn start_binary_with_packs(
        bin: &std::path::Path,
        opts: ServerOptions,
        packs: PackOptions,
    ) -> Result<Self, Box<dyn std::error::Error>> {
        check_pack_options(&packs)?;
        start_with_retries(bin, opts, &packs, 3)
    }

    pub fn stop(&mut self) -> Result<(), Box<dyn std::error::Error>> {
        self.proc.kill()?;
        self.proc.wait()?;
        Ok(())
    }

    pub fn add_mock(&self, mock: &Mock) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .post(format!("{}/api/mocks/http", self.api_base))
            .json(mock)
            .send()?;
        check_status(resp, 201, "add_mock")
    }

    pub fn list_mocks(&self) -> Result<Vec<Mock>, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .get(format!("{}/api/mocks/http", self.api_base))
            .send()?;
        // mockly answers null, not [], when it has no HTTP mocks.
        let mocks: Option<Vec<Mock>> = expect_json(resp, 200, "list_mocks")?;
        Ok(mocks.unwrap_or_default())
    }

    pub fn update_mock(
        &self,
        id: &str,
        mock: &Mock,
    ) -> Result<Mock, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .put(format!("{}/api/mocks/http/{}", self.api_base, segment(id)))
            .json(mock)
            .send()?;
        expect_json(resp, 200, "update_mock")
    }

    pub fn patch_mock(
        &self,
        id: &str,
        patch: &MockResponsePatch,
    ) -> Result<Mock, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .patch(format!("{}/api/mocks/http/{}", self.api_base, segment(id)))
            .json(patch)
            .send()?;
        expect_json(resp, 200, "patch_mock")
    }

    pub fn delete_mock(&self, id: &str) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .delete(format!("{}/api/mocks/http/{}", self.api_base, segment(id)))
            .send()?;
        check_status(resp, 200, "delete_mock")
    }

    pub fn get_state(&self) -> Result<HashMap<String, String>, Box<dyn std::error::Error>> {
        self.get_state_in_pack(None)
    }

    /// As [`get_state`](Self::get_state), for the own state namespace of mock
    /// pack `pack` (`host/namespace/name`, sent as `?pack=`); `None` means
    /// the local state.
    pub fn get_state_in_pack(
        &self,
        pack: Option<&str>,
    ) -> Result<HashMap<String, String>, Box<dyn std::error::Error>> {
        let url = with_query(format!("{}/api/state", self.api_base), &[("pack", pack)])?;
        let resp = self.client.get(url).send()?;
        expect_json(resp, 200, "get_state")
    }

    pub fn set_state(
        &self,
        state: &HashMap<String, String>,
    ) -> Result<HashMap<String, String>, Box<dyn std::error::Error>> {
        self.set_state_in_pack(None, state)
    }

    /// As [`set_state`](Self::set_state), in the state namespace of mock pack
    /// `pack`; `None` means the local state.
    pub fn set_state_in_pack(
        &self,
        pack: Option<&str>,
        state: &HashMap<String, String>,
    ) -> Result<HashMap<String, String>, Box<dyn std::error::Error>> {
        let url = with_query(format!("{}/api/state", self.api_base), &[("pack", pack)])?;
        let resp = self.client.post(url).json(state).send()?;
        expect_json(resp, 200, "set_state")
    }

    pub fn delete_state(&self, key: &str) -> Result<(), Box<dyn std::error::Error>> {
        self.delete_state_in_pack(None, key)
    }

    /// As [`delete_state`](Self::delete_state), in the state namespace of
    /// mock pack `pack`; `None` means the local state.
    pub fn delete_state_in_pack(
        &self,
        pack: Option<&str>,
        key: &str,
    ) -> Result<(), Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/state/{}", self.api_base, segment(key)),
            &[("pack", pack)],
        )?;
        let resp = self.client.delete(url).send()?;
        check_status(resp, 200, "delete_state")
    }

    pub fn get_logs(
        &self,
        matched_id: Option<&str>,
    ) -> Result<Vec<CallEntry>, Box<dyn std::error::Error>> {
        self.get_logs_in_pack(None, matched_id)
    }

    /// As [`get_logs`](Self::get_logs), but `matched_id` names the mock of
    /// mock pack `pack` (`host/namespace/name`, sent as `?pack=`); `None`
    /// means the local mock.
    pub fn get_logs_in_pack(
        &self,
        pack: Option<&str>,
        matched_id: Option<&str>,
    ) -> Result<Vec<CallEntry>, Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/logs", self.api_base),
            &[("matched_id", matched_id), ("pack", pack)],
        )?;
        let resp = self.client.get(url).send()?;
        expect_json(resp, 200, "get_logs")
    }

    pub fn clear_logs(&self) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .delete(format!("{}/api/logs", self.api_base))
            .send()?;
        check_status(resp, 200, "clear_logs")
    }

    pub fn get_logs_count(&self, matched_id: Option<&str>) -> Result<i64, Box<dyn std::error::Error>> {
        self.get_logs_count_in_pack(None, matched_id)
    }

    /// As [`get_logs_count`](Self::get_logs_count), for the mock of mock
    /// pack `pack`; `None` means the local mock.
    pub fn get_logs_count_in_pack(
        &self,
        pack: Option<&str>,
        matched_id: Option<&str>,
    ) -> Result<i64, Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/logs/count", self.api_base),
            &[("matched_id", matched_id), ("pack", pack)],
        )?;
        let resp = self.client.get(url).send()?;
        let count: CountResponse = expect_json(resp, 200, "get_logs_count")?;
        Ok(count.count)
    }

    pub fn list_scenarios(&self) -> Result<Vec<Scenario>, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .get(format!("{}/api/scenarios", self.api_base))
            .send()?;
        expect_json(resp, 200, "list_scenarios")
    }

    pub fn create_scenario(&self, scenario: &Scenario) -> Result<Scenario, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .post(format!("{}/api/scenarios", self.api_base))
            .json(scenario)
            .send()?;
        expect_json(resp, 201, "create_scenario")
    }

    pub fn get_scenario(&self, id: &str) -> Result<Scenario, Box<dyn std::error::Error>> {
        self.get_scenario_in_pack(None, id)
    }

    /// Returns the scenario with that ID in mock pack `pack`
    /// (`host/namespace/name`, sent as `?pack=`); `None` means the local one.
    pub fn get_scenario_in_pack(
        &self,
        pack: Option<&str>,
        id: &str,
    ) -> Result<Scenario, Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/scenarios/{}", self.api_base, segment(id)),
            &[("pack", pack)],
        )?;
        let resp = self.client.get(url).send()?;
        expect_json(resp, 200, "get_scenario")
    }

    pub fn update_scenario(
        &self,
        id: &str,
        scenario: &Scenario,
    ) -> Result<Scenario, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .put(format!("{}/api/scenarios/{}", self.api_base, segment(id)))
            .json(scenario)
            .send()?;
        expect_json(resp, 200, "update_scenario")
    }

    pub fn delete_scenario(&self, id: &str) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .delete(format!("{}/api/scenarios/{}", self.api_base, segment(id)))
            .send()?;
        check_status(resp, 200, "delete_scenario")
    }

    pub fn list_active_scenarios(
        &self,
    ) -> Result<ActiveScenariosResponse, Box<dyn std::error::Error>> {
        let resp = self
            .client
            .get(format!("{}/api/scenarios/active", self.api_base))
            .send()?;
        expect_json(resp, 200, "list_active_scenarios")
    }

    pub fn reset(&self) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .post(format!("{}/api/reset", self.api_base))
            .send()?;
        check_status(resp, 200, "reset")
    }

    pub fn activate_scenario(&self, id: &str) -> Result<(), Box<dyn std::error::Error>> {
        self.activate_scenario_in_pack(None, id)
    }

    /// Activates the scenario with that ID in mock pack `pack`
    /// (`host/namespace/name`, sent as `?pack=`); `None` means the local one.
    pub fn activate_scenario_in_pack(
        &self,
        pack: Option<&str>,
        id: &str,
    ) -> Result<(), Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/scenarios/{}/activate", self.api_base, segment(id)),
            &[("pack", pack)],
        )?;
        let resp = self.client.post(url).send()?;
        check_status(resp, 200, "activate_scenario")
    }

    pub fn deactivate_scenario(&self, id: &str) -> Result<(), Box<dyn std::error::Error>> {
        self.deactivate_scenario_in_pack(None, id)
    }

    /// Deactivates the scenario with that ID in mock pack `pack`; `None`
    /// means the local one.
    pub fn deactivate_scenario_in_pack(
        &self,
        pack: Option<&str>,
        id: &str,
    ) -> Result<(), Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/scenarios/{}/deactivate", self.api_base, segment(id)),
            &[("pack", pack)],
        )?;
        let resp = self.client.post(url).send()?;
        check_status(resp, 200, "deactivate_scenario")
    }

    pub fn set_fault(&self, config: &FaultConfig) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .post(format!("{}/api/fault/http", self.api_base))
            .json(config)
            .send()?;
        check_status(resp, 200, "set_fault")
    }

    pub fn clear_fault(&self) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .delete(format!("{}/api/fault", self.api_base))
            .send()?;
        let status = resp.status().as_u16();
        if status == 200 || status == 204 {
            Ok(())
        } else {
            Err(format!("clear_fault failed: expected HTTP 200/204, got {}", status).into())
        }
    }

    /// Returns recorded calls for the given mock ID.
    pub fn get_calls(&self, mock_id: &str) -> Result<CallSummary, Box<dyn std::error::Error>> {
        self.get_calls_in_pack(None, mock_id)
    }

    /// Returns recorded calls for the mock with that ID in mock pack `pack`
    /// (`host/namespace/name`, sent as `?pack=`); `None` means the local mock.
    pub fn get_calls_in_pack(
        &self,
        pack: Option<&str>,
        mock_id: &str,
    ) -> Result<CallSummary, Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/calls/http/{}", self.api_base, segment(mock_id)),
            &[("pack", pack)],
        )?;
        let resp = self.client.get(url).send()?;
        expect_json(resp, 200, "get_calls")
    }

    /// Clears recorded calls for the given mock ID.
    pub fn clear_calls(&self, mock_id: &str) -> Result<(), Box<dyn std::error::Error>> {
        self.clear_calls_in_pack(None, mock_id)
    }

    /// Clears recorded calls for the mock with that ID in mock pack `pack`;
    /// `None` means the local mock.
    pub fn clear_calls_in_pack(
        &self,
        pack: Option<&str>,
        mock_id: &str,
    ) -> Result<(), Box<dyn std::error::Error>> {
        let url = with_query(
            format!("{}/api/calls/http/{}", self.api_base, segment(mock_id)),
            &[("pack", pack)],
        )?;
        let resp = self.client.delete(url).send()?;
        check_status(resp, 200, "clear_calls")
    }

    /// Clears all recorded HTTP calls across every mock.
    pub fn clear_all_calls(&self) -> Result<(), Box<dyn std::error::Error>> {
        let resp = self
            .client
            .delete(format!("{}/api/calls/http", self.api_base))
            .send()?;
        check_status(resp, 200, "clear_all_calls")
    }

    /// Blocks until mock_id has been called at least `count` times, or until
    /// `timeout_secs` seconds elapse. Returns the recorded calls on success.
    pub fn wait_for_calls(
        &self,
        mock_id: &str,
        count: u32,
        timeout_secs: u64,
    ) -> Result<CallSummary, Box<dyn std::error::Error>> {
        self.wait_for_calls_in_pack(None, mock_id, count, timeout_secs)
    }

    /// As [`wait_for_calls`](Self::wait_for_calls), for the mock with that ID
    /// in mock pack `pack`; `None` means the local mock.
    pub fn wait_for_calls_in_pack(
        &self,
        pack: Option<&str>,
        mock_id: &str,
        count: u32,
        timeout_secs: u64,
    ) -> Result<CallSummary, Box<dyn std::error::Error>> {
        let body = serde_json::json!({
            "count": count,
            "timeout": format!("{}s", timeout_secs),
        });
        let url = with_query(
            format!("{}/api/calls/http/{}/wait", self.api_base, segment(mock_id)),
            &[("pack", pack)],
        )?;
        let resp = self
            .client
            .post(url)
            .json(&body)
            .send()?;
        let status = resp.status().as_u16();
        if status == 408 {
            return Err(format!(
                "wait_for_calls: timeout waiting for {} call(s) on '{}'",
                count, mock_id
            )
            .into());
        }
        if status != 200 {
            return Err(format!("wait_for_calls failed: expected HTTP 200, got {}", status).into());
        }
        Ok(resp.json()?)
    }
}

impl Drop for MocklyServer {
    fn drop(&mut self) {
        let _ = self.stop();
    }
}

#[derive(serde::Deserialize)]
struct CountResponse {
    count: i64,
}

// ── internals ────────────────────────────────────────────────────────────────

/// The readiness wait when [`PackOptions::startup_timeout`] is `None`.
const DEFAULT_STARTUP_TIMEOUT: std::time::Duration = std::time::Duration::from_secs(5);

/// Rejects pack options mockly would refuse, before anything is installed or started.
fn check_pack_options(packs: &PackOptions) -> Result<(), Box<dyn std::error::Error>> {
    if packs.offline && packs.deny_yanked {
        return Err("deny_yanked can't be combined with offline: --deny-yanked reads each pack's \
                    yank state from the registry"
            .into());
    }
    if packs.startup_timeout.is_some_and(|d| d.is_zero()) {
        return Err("startup_timeout must be positive".into());
    }
    match (&packs.lock_file, packs.update_lock) {
        (None, true) => {
            return Err("update_lock needs a lock_file to write the lock back to".into())
        }
        (Some(lock), false) if !lock.exists() => {
            return Err(format!("lockFile {} does not exist", lock.display()).into());
        }
        _ => {}
    }
    for entry in all_pack_entries(packs) {
        entry.validate()?;
    }
    crate::registry_token::registry_token_env(&packs.registry_tokens)?;
    Ok(())
}

/// `packs` followed by `pack_entries`, in the order they are written.
fn all_pack_entries(packs: &PackOptions) -> Vec<crate::PackEntry> {
    packs
        .packs
        .iter()
        .map(|r| crate::PackEntry::new(r.as_str()))
        .chain(packs.pack_entries.iter().cloned())
        .collect()
}

fn start_with_retries(
    bin: &std::path::Path,
    opts: ServerOptions,
    packs: &PackOptions,
    max_retries: u32,
) -> Result<MocklyServer, Box<dyn std::error::Error>> {
    let mut last_err: Box<dyn std::error::Error> = "no attempts made".into();

    for _ in 0..=max_retries {
        let http_port = get_free_port()?;
        let api_port = get_free_port()?;

        match start(bin, http_port, api_port, &opts.scenarios, packs) {
            Ok(server) => return Ok(server),
            Err(e) if is_port_conflict(&e.to_string()) => last_err = e,
            Err(e) => return Err(e),
        }
    }

    Err(format!(
        "Failed to start Mockly after {} attempts (port conflict): {}",
        max_retries + 1,
        last_err
    )
    .into())
}

fn start(
    bin: &std::path::Path,
    http_port: u16,
    api_port: u16,
    scenarios: &[Scenario],
    packs: &PackOptions,
) -> Result<MocklyServer, Box<dyn std::error::Error>> {
    let env = crate::registry_token::registry_token_env(&packs.registry_tokens)?;
    // A directory of its own: `mockly start` reads and writes mockly.lock next to the config.
    let config_dir = tempfile::Builder::new().prefix("mockly-").tempdir()?;
    let config_path = write_config_in(
        config_dir.path(),
        http_port,
        api_port,
        scenarios,
        &all_pack_entries(packs),
    )?;
    let lock_path = config_dir.path().join("mockly.lock");
    if let Some(lock_file) = &packs.lock_file {
        if lock_file.exists() {
            std::fs::copy(lock_file, &lock_path)?;
        }
    }

    let mut cmd = Command::new(bin);
    cmd.arg("start").arg("--config").arg(&config_path);
    if packs.frozen_lockfile {
        cmd.arg("--frozen-lockfile");
    }
    if packs.offline {
        cmd.arg("--offline");
    }
    if packs.deny_yanked {
        cmd.arg("--deny-yanked");
    }
    cmd.envs(env);
    // stderr goes to a file, not a pipe: mockly logs request-time errors
    // there, and a pipe nobody reads blocks it once full. It is read back if
    // the start fails.
    let stderr_path = config_dir.path().join("mockly.stderr");
    let child = cmd
        .stdout(Stdio::null())
        .stderr(std::fs::File::create(&stderr_path)?)
        .spawn()
        .map_err(|e| format!("Failed to spawn Mockly binary: {}", e))?;

    let api_base = format!("http://127.0.0.1:{}", api_port);
    let http_base = format!("http://127.0.0.1:{}", http_port);
    let client = reqwest::blocking::Client::new();

    let mut server = MocklyServer {
        http_port,
        api_port,
        http_base,
        api_base,
        proc: child,
        client,
        _config_dir: Some(config_dir),
    };

    let timeout = packs.startup_timeout.unwrap_or(DEFAULT_STARTUP_TIMEOUT);
    match wait_ready(&server.client, &server.api_base, timeout, &mut server.proc) {
        Ok(()) => {
            if let (true, Some(lock_file)) = (packs.update_lock, &packs.lock_file) {
                copy_back_lock(&lock_path, lock_file)?;
            }
            Ok(server)
        }
        Err(e) => {
            let _ = server.proc.kill();
            let _ = server.proc.wait();
            let stderr = std::fs::read_to_string(&stderr_path).unwrap_or_default();
            Err(format!(
                "Mockly did not become ready within timeout: {}
stderr: {}",
                e, stderr
            )
            .into())
        }
    }
}

/// Writes the lock mockly used (`src`) back to the project's lock file (`dst`) when it differs.
fn copy_back_lock(src: &std::path::Path, dst: &std::path::Path) -> Result<(), Box<dyn std::error::Error>> {
    if !src.exists() {
        return Ok(()); // no packs: mockly never wrote one
    }
    let data = std::fs::read(src)?;
    if std::fs::read(dst).map(|old| old == data).unwrap_or(false) {
        return Ok(());
    }
    let parent = match dst.parent() {
        Some(p) if !p.as_os_str().is_empty() => p.to_path_buf(),
        _ => std::path::PathBuf::from("."),
    };
    let mut tmp = tempfile::Builder::new().prefix(".mockly.lock-").tempfile_in(parent)?;
    tmp.write_all(&data)?;
    tmp.persist(dst)?;
    Ok(())
}

fn write_config_in(
    dir: &std::path::Path,
    http_port: u16,
    api_port: u16,
    scenarios: &[Scenario],
    packs: &[crate::PackEntry],
) -> Result<std::path::PathBuf, Box<dyn std::error::Error>> {
    let mut yaml = render_config(http_port, api_port, scenarios);
    if !packs.is_empty() {
        yaml.push_str("packs:\n");
        for entry in packs {
            yaml.push_str(&entry.to_yaml());
        }
    }
    let path = dir.join("mockly.yaml");
    std::fs::write(&path, yaml)?;
    Ok(path)
}

fn write_config(
    http_port: u16,
    api_port: u16,
    scenarios: &[Scenario],
) -> Result<NamedTempFile, Box<dyn std::error::Error>> {
    let yaml = render_config(http_port, api_port, scenarios);
    let mut file = NamedTempFile::new()?;
    file.write_all(yaml.as_bytes())?;
    Ok(file)
}

fn render_config(http_port: u16, api_port: u16, scenarios: &[Scenario]) -> String {
    let mut yaml = format!(
        "mockly:
  api:
    port: {}
protocols:
  http:
    enabled: true
    port: {}
",
        api_port, http_port
    );

    if !scenarios.is_empty() {
        yaml.push_str("scenarios:
");
        for s in scenarios {
            yaml.push_str(&format!("  - id: {}
    name: {}
", yaml_str(&s.id), yaml_str(&s.name)));
            if let Some(description) = &s.description {
                yaml.push_str(&format!("    description: {}
", yaml_str(description)));
            }
            if !s.patches.is_empty() {
                yaml.push_str("    patches:
");
                for p in &s.patches {
                    yaml.push_str(&format!("      - mock_id: {}
", yaml_str(&p.mock_id)));
                    if let Some(status) = p.status {
                        yaml.push_str(&format!("        status: {}
", status));
                    }
                    if let Some(ref body) = p.body {
                        yaml.push_str(&format!("        body: {}
", yaml_str(body)));
                    }
                    if let Some(ref headers) = p.headers {
                        if !headers.is_empty() {
                            yaml.push_str("        headers:
");
                            for (key, value) in headers {
                                yaml.push_str(&format!(
                                    "          {}: {}
",
                                    yaml_str(key),
                                    yaml_str(value)
                                ));
                            }
                        }
                    }
                    if let Some(ref delay) = p.delay {
                        yaml.push_str(&format!("        delay: {}
", yaml_str(delay)));
                    }
                    if let Some(disabled) = p.disabled {
                        yaml.push_str(&format!("        disabled: {}
", disabled));
                    }
                }
            }
        }
    }

    yaml
}

/// Minimal YAML single-quote escaper.
fn yaml_str(s: &str) -> String {
    format!("'{}'", s.replace('\'', "''"))
}

fn wait_ready(
    client: &reqwest::blocking::Client,
    api_base: &str,
    timeout: std::time::Duration,
    child: &mut Child,
) -> Result<(), Box<dyn std::error::Error>> {
    // A timeout too large for an Instant never runs out (instead of overflowing).
    let deadline = std::time::Instant::now().checked_add(timeout);
    let poll = std::time::Duration::from_millis(50);

    while deadline.map_or(true, |d| std::time::Instant::now() < d) {
        if let Ok(Some(status)) = child.try_wait() {
            return Err(format!("mockly exited ({}) before it was ready", status).into());
        }
        if let Ok(resp) = client.get(format!("{}/api/protocols", api_base)).send() {
            if resp.status().is_success() {
                return Ok(());
            }
        }
        std::thread::sleep(poll);
    }

    Err(format!(
        "server did not respond on {} within {}ms",
        api_base,
        timeout.as_millis()
    )
    .into())
}

fn expect_json<T: serde::de::DeserializeOwned>(
    resp: reqwest::blocking::Response,
    expected: u16,
    op: &str,
) -> Result<T, Box<dyn std::error::Error>> {
    let status = resp.status().as_u16();
    if status != expected {
        return Err(format!("{} failed: expected HTTP {}, got {}", op, expected, status).into());
    }
    Ok(resp.json()?)
}

fn check_status(
    resp: reqwest::blocking::Response,
    expected: u16,
    op: &str,
) -> Result<(), Box<dyn std::error::Error>> {
    let status = resp.status().as_u16();
    if status == expected {
        Ok(())
    } else {
        Err(format!("{} failed: expected HTTP {}, got {}", op, expected, status).into())
    }
}

/// Percent-encodes `value` as one path segment, as JavaScript's
/// `encodeURIComponent` does, so that an id holding `/`, `?` or `%` stays a
/// single segment.
fn segment(value: &str) -> String {
    let mut out = String::with_capacity(value.len());
    for b in value.bytes() {
        match b {
            b'A'..=b'Z' | b'a'..=b'z' | b'0'..=b'9' | b'-' | b'_' | b'.' | b'~' => out.push(b as char),
            _ => out.push_str(&format!("%{b:02X}")),
        }
    }
    out
}

/// Parses `base` and appends the given (non-empty) query parameters, URL-encoded.
fn with_query(
    base: String,
    params: &[(&str, Option<&str>)],
) -> Result<reqwest::Url, Box<dyn std::error::Error>> {
    let mut url = reqwest::Url::parse(&base)?;
    for (name, value) in params {
        if let Some(value) = value.filter(|v| !v.is_empty()) {
            url.query_pairs_mut().append_pair(name, value);
        }
    }
    Ok(url)
}

#[cfg(test)]
mod tests {
    use super::segment;

    #[test]
    fn segment_encodes_like_encode_uri_component() {
        assert_eq!(segment("get-user_1.v2~x"), "get-user_1.v2~x");
        assert_eq!(segment("a/b?c%d e#f"), "a%2Fb%3Fc%25d%20e%23f");
        assert_eq!(segment("é"), "%C3%A9");
    }
}

/// Test helpers – accessible from integration tests via `mockly_driver::server::test_helpers`.
#[doc(hidden)]
pub mod test_helpers {
    use super::{write_config, yaml_str, MocklyServer};
    use crate::types::Scenario;
    use tempfile::NamedTempFile;

    pub fn yaml_str_for_test(s: &str) -> String {
        yaml_str(s)
    }

    pub fn write_config_for_test(
        http_port: u16,
        api_port: u16,
        scenarios: &[Scenario],
    ) -> Result<NamedTempFile, Box<dyn std::error::Error>> {
        write_config(http_port, api_port, scenarios)
    }

    /// Construct a `MocklyServer` with a no-op child process for unit testing.
    /// The `http_port` is unused by API methods; only `api_port` matters.
    pub fn new_server_for_test(http_port: u16, api_port: u16) -> MocklyServer {
        use std::process::Command;
        let proc = if cfg!(windows) {
            Command::new("cmd").args(["/c", "exit 0"]).spawn().unwrap()
        } else {
            Command::new("sh").args(["-c", "exit 0"]).spawn().unwrap()
        };
        MocklyServer {
            http_port,
            api_port,
            http_base: format!("http://127.0.0.1:{}", http_port),
            api_base: format!("http://127.0.0.1:{}", api_port),
            proc,
            client: reqwest::blocking::Client::new(),
            _config_dir: None,
        }
    }
}
