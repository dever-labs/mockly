mod container;
mod image;

pub use container::MocklyContainer;
pub use image::{
    MocklyImage, API_PORT, CONTAINER_CACHE_DIR, CONTAINER_LOCK_PATH, DEFAULT_IMAGE, DEFAULT_TAG,
    HTTP_PORT,
};

pub use mockly_driver::{
    pack_id_with_default_host, registry_token_env_var, PackEntry, ALLOW_GLOBAL_FAULTS,
    ALLOW_LOCAL_NETWORK, ALLOW_SNMP_TRAPS, ALLOW_WEBHOOKS, DEFAULT_REGISTRY_HOST,
    ActiveScenariosResponse, CallEntry, CallSummary, FaultConfig, Mock, MockRequest, MockResponse,
    MockResponsePatch, Scenario, ScenarioPatch,
};

/// The `host/namespace/name` id of a pack reference, for the `pack` argument of the call,
/// scenario and state helpers. A reference without a host resolves against
/// [`DEFAULT_REGISTRY_HOST`]: the container does not see this process's
/// `MOCKLY_DEFAULT_REGISTRY_HOST` (use [`pack_id_with_default_host`] if you set it in the
/// container).
pub fn pack_id(reference: &str) -> Result<String, String> {
    pack_id_with_default_host(reference, DEFAULT_REGISTRY_HOST)
}
