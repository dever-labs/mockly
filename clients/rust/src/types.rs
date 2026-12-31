use serde::{Deserialize, Serialize};
use std::collections::HashMap;

/// A single recorded HTTP request captured by the Mockly server.
///
/// Response types are `#[non_exhaustive]`: the server may add fields, so
/// they are read, not built outside this crate.
#[derive(Debug, Clone, Deserialize)]
#[non_exhaustive]
pub struct CallEntry {
    pub id: String,
    pub timestamp: String,
    pub protocol: String,
    #[serde(default)]
    pub method: Option<String>,
    pub path: String,
    #[serde(default)]
    pub status: Option<u16>,
    pub duration_ms: i64,
    #[serde(default)]
    pub headers: HashMap<String, String>,
    #[serde(default)]
    pub body: Option<String>,
    #[serde(default)]
    pub matched_id: Option<String>,
    #[serde(default)]
    pub path_params: HashMap<String, String>,
    /// The mock pack (`host/namespace/name`) the matched mock came from;
    /// `None` for a local mock or an unmatched request.
    #[serde(default)]
    pub matched_source: Option<String>,
}

/// Summary of recorded calls for a specific HTTP mock.
#[derive(Debug, Clone, Deserialize)]
#[non_exhaustive]
pub struct CallSummary {
    pub mock_id: String,
    pub count: i64,
    pub calls: Vec<CallEntry>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MockRequest {
    pub method: String,
    pub path: String,
    #[serde(skip_serializing_if = "HashMap::is_empty", default)]
    pub headers: HashMap<String, String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MockResponse {
    pub status: u16,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body: Option<String>,
    #[serde(skip_serializing_if = "HashMap::is_empty", default)]
    pub headers: HashMap<String, String>,
    /// Duration string, e.g. "50ms"
    #[serde(skip_serializing_if = "Option::is_none")]
    pub delay: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MockResponsePatch {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub headers: Option<HashMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub delay: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Mock {
    pub id: String,
    pub request: MockRequest,
    pub response: MockResponse,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ScenarioPatch {
    pub mock_id: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub body: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub headers: Option<HashMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub delay: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub disabled: Option<bool>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Scenario {
    pub id: String,
    pub name: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub description: Option<String>,
    pub patches: Vec<ScenarioPatch>,
}

#[derive(Debug, Clone, Deserialize)]
#[non_exhaustive]
pub struct ActiveScenariosResponse {
    pub active: Vec<String>,
    pub scenarios: Vec<Scenario>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct FaultConfig {
    pub enabled: bool,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub delay: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub status: Option<u16>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub error_rate: Option<f64>,
}

#[derive(Debug, Default)]
pub struct ServerOptions {
    pub scenarios: Vec<Scenario>,
}

/// Mock pack options for [`MocklyServer::create_with_packs`](crate::MocklyServer::create_with_packs)
/// and [`MocklyServer::ensure_with_packs`](crate::MocklyServer::ensure_with_packs).
#[derive(Clone, Default)]
pub struct PackOptions {
    /// Pack references as in a `packs:` entry's `ref` (`[host/]namespace/name[:tag]`),
    /// written to the generated config. A pack's mocks are served on the ports the pack declares.
    pub packs: Vec<String>,
    /// Packs with remaps or capabilities ([`PackEntry`](crate::PackEntry): port offset, path
    /// prefix, allow), written after `packs` and checked with mockly's own rules before
    /// anything starts. A pack's mocks are served on the ports it declares plus its offset.
    pub pack_entries: Vec<crate::PackEntry>,
    /// The project's `mockly.lock`: copied next to the generated config before start, so
    /// the versions it pins are used. Starting fails when it does not exist, unless
    /// `update_lock` is set (the write-back then creates it).
    pub lock_file: Option<std::path::PathBuf>,
    /// Write the lock Mockly ended up with back to `lock_file` (only when it changed), which
    /// it needs. Off by default, so tests never rewrite a committed lock on their own.
    pub update_lock: bool,
    /// Pass `--frozen-lockfile`: fail unless the lock pins exactly the declared packs.
    pub frozen_lockfile: bool,
    /// Pass `--offline`: packs come from the lock and the local cache only.
    pub offline: bool,
    /// Pass `--deny-yanked`: fail instead of warning when a pack version in use was yanked.
    /// It needs the network, so starting fails when it is combined with `offline`.
    pub deny_yanked: bool,
    /// Registry host (`host[:port]`) to bearer token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>`
    /// on the mockly process only.
    pub registry_tokens: std::collections::HashMap<String, String>,
    /// How long each start attempt waits for the management API to answer; `None` keeps the
    /// default of 5 seconds, and zero makes starting fail. (Here rather than on
    /// [`ServerOptions`] so adding it does not break struct literals of that type.)
    pub startup_timeout: Option<std::time::Duration>,
}

impl std::fmt::Debug for PackOptions {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // Never print the tokens.
        let hosts: Vec<&String> = self.registry_tokens.keys().collect();
        f.debug_struct("PackOptions")
            .field("packs", &self.packs)
            .field("pack_entries", &self.pack_entries)
            .field("lock_file", &self.lock_file)
            .field("update_lock", &self.update_lock)
            .field("frozen_lockfile", &self.frozen_lockfile)
            .field("offline", &self.offline)
            .field("deny_yanked", &self.deny_yanked)
            .field("registry_tokens", &format_args!("<tokens for {:?}>", hosts))
            .field("startup_timeout", &self.startup_timeout)
            .finish()
    }
}

#[derive(Debug, Default)]
pub struct InstallOptions {
    pub version: Option<String>,
    pub base_url: Option<String>,
    pub bin_dir: Option<String>,
    pub force: bool,
}
