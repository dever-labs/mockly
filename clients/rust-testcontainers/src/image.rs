use std::borrow::Cow;

use testcontainers::core::ports::ContainerPort;
use testcontainers::core::wait::HttpWaitStrategy;
use testcontainers::core::{Image, ImageSelection, Mount, WaitFor};
use testcontainers::CopyToContainer;

pub const DEFAULT_IMAGE: &str = "ghcr.io/dever-labs/mockly";
pub const DEFAULT_TAG: &str = "latest";
pub const HTTP_PORT: u16 = 8090;
pub const API_PORT: u16 = 9091;

const CONTAINER_CONFIG_PATH: &str = "/config/mockly.yaml";
/// Where [`MocklyImage::with_lock_file`] puts the project's `mockly.lock`, next to the config.
pub const CONTAINER_LOCK_PATH: &str = "/config/mockly.lock";
/// Where [`MocklyImage::with_cache_dir`] mounts the pack cache.
pub const CONTAINER_CACHE_DIR: &str = "/cache";
const DEFAULT_CONFIG: &str =
    "mockly:\n  api:\n    port: 9091\nprotocols:\n  http:\n    enabled: true\n    port: 8090\n";
#[derive(Clone)]
pub struct MocklyImage {
    tag: String,
    config_yaml: String,
    packs: Vec<mockly_driver::PackEntry>,
    lock: Option<Vec<u8>>,
    flags: Vec<&'static str>,
    env: Vec<(String, String)>,
    mounts: Vec<Mount>,
    ports: Vec<ContainerPort>,
    copy_to_sources: Vec<CopyToContainer>,
}

impl std::fmt::Debug for MocklyImage {
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        // The environment holds registry tokens: print only the names.
        let env: Vec<&String> = self.env.iter().map(|(k, _)| k).collect();
        f.debug_struct("MocklyImage")
            .field("tag", &self.tag)
            .field("config_yaml", &self.config_yaml)
            .field("packs", &self.packs)
            .field("flags", &self.flags)
            .field("env", &env)
            .field("mounts", &self.mounts)
            .field("ports", &self.ports)
            .finish()
    }
}

impl Default for MocklyImage {
    fn default() -> Self {
        Self {
            tag: DEFAULT_TAG.to_string(),
            config_yaml: DEFAULT_CONFIG.to_string(),
            packs: Vec::new(),
            lock: None,
            flags: Vec::new(),
            env: Vec::new(),
            mounts: Vec::new(),
            ports: vec![ContainerPort::Tcp(HTTP_PORT), ContainerPort::Tcp(API_PORT)],
            copy_to_sources: Vec::new(),
        }
        .rebuild()
    }
}

impl MocklyImage {
    /// Recomputes the files copied into the container.
    fn rebuild(mut self) -> Self {
        let mut sources = vec![CopyToContainer::new(
            self.rendered_config().into_bytes(),
            CONTAINER_CONFIG_PATH,
        )];
        if let Some(lock) = &self.lock {
            sources.push(CopyToContainer::new(lock.clone(), CONTAINER_LOCK_PATH));
        }
        self.copy_to_sources = sources;
        self
    }

    /// The config copied to the container: the configured YAML plus the packs: block.
    ///
    /// Panics when the configured YAML has a top-level `packs:` key already: YAML forbids the
    /// duplicate key, and mockly would see only one of the two lists.
    fn rendered_config(&self) -> String {
        if self.packs.is_empty() {
            return self.config_yaml.clone();
        }
        let has_packs = self.config_yaml.lines().any(|l| {
            l.strip_prefix("packs")
                .is_some_and(|rest| rest.trim_start_matches([' ', '\t']).starts_with(':'))
        });
        assert!(
            !has_packs,
            "the inline config already has a top-level packs: block; list every pack there or \
             with with_pack(), not both"
        );
        let mut yaml = self.config_yaml.clone();
        if !yaml.is_empty() && !yaml.ends_with('\n') {
            yaml.push('\n');
        }
        yaml.push_str("packs:\n");
        for entry in &self.packs {
            yaml.push_str(&entry.to_yaml());
        }
        yaml
    }

    pub fn with_tag(mut self, tag: impl Into<String>) -> Self {
        self.tag = tag.into();
        self
    }

    /// Replaces the config copied to the container.
    ///
    /// # Panics
    ///
    /// If `yaml` has a top-level `packs:` block and [`with_pack`](Self::with_pack) was called:
    /// list every pack in one place.
    pub fn with_inline_config(mut self, yaml: impl Into<String>) -> Self {
        self.config_yaml = yaml.into();
        self.rebuild()
    }

    /// Declares a mock pack (a reference as in a `packs:` entry's `ref`), appended to the
    /// config — the default one or [`with_inline_config`](Self::with_inline_config)'s — as a
    /// top-level `packs:` block. A pack's mocks are served on the ports the pack declares:
    /// expose them with [`with_exposed_port`](Self::with_exposed_port).
    ///
    /// # Panics
    ///
    /// If the reference is empty, or the inline config has a top-level `packs:` block of its
    /// own: list every pack in one place.
    pub fn with_pack(self, reference: impl Into<String>) -> Self {
        self.with_pack_entry(mockly_driver::PackEntry::new(reference))
    }

    /// Declares a mock pack with remaps or capabilities, appended like
    /// [`with_pack`](Self::with_pack). A pack's ports move by its port offset, so expose the
    /// moved port: a pack on 8080 with `.port_offset(100)` is served on 8180 in the container.
    ///
    /// ```
    /// use mockly_testcontainers::{MocklyImage, PackEntry, ALLOW_WEBHOOKS};
    ///
    /// let image = MocklyImage::default()
    ///     .with_pack_entry(
    ///         PackEntry::new("registry.example.com/acme/hooks:^1.0.0")
    ///             .port_offset(100)
    ///             .allow([ALLOW_WEBHOOKS]),
    ///     )
    ///     .with_exposed_port(8180); // the pack's 8080 + 100
    /// ```
    ///
    /// # Panics
    ///
    /// If mockly would refuse the entry (see [`PackEntry::validate`](mockly_driver::PackEntry::validate)),
    /// or as [`with_pack`](Self::with_pack).
    pub fn with_pack_entry(mut self, entry: mockly_driver::PackEntry) -> Self {
        if let Err(e) = entry.validate() {
            panic!("{e}");
        }
        self.packs.push(entry);
        self.rebuild()
    }

    /// Copies the project's `mockly.lock` (a host path) to [`CONTAINER_LOCK_PATH`], so the
    /// versions it pins are used.
    ///
    /// # Panics
    ///
    /// If the file can't be read, e.g. because it does not exist; see
    /// [`try_with_lock_file`](Self::try_with_lock_file) for a `Result`.
    pub fn with_lock_file(self, path: impl AsRef<std::path::Path>) -> Self {
        self.try_with_lock_file(path)
            .unwrap_or_else(|e| panic!("{e}"))
    }

    /// [`with_lock_file`](Self::with_lock_file), with an error (naming the path) when the
    /// file can't be read.
    pub fn try_with_lock_file(mut self, path: impl AsRef<std::path::Path>) -> Result<Self, String> {
        let path = path.as_ref();
        self.lock = Some(std::fs::read(path).map_err(|e| {
            if e.kind() == std::io::ErrorKind::NotFound {
                format!("lockFile {} does not exist", path.display())
            } else {
                format!("lockFile {}: {e}", path.display())
            }
        })?);
        Ok(self.rebuild())
    }

    /// Fails fast on `--offline` with `--deny-yanked`, rather than when the container exits.
    fn check_not_both(&self, other: &str) -> Result<(), String> {
        if self.flags.contains(&other) {
            return Err(
                "with_deny_yanked() can't be combined with with_offline(): --deny-yanked \
                        reads each pack's yank state from the registry"
                    .to_string(),
            );
        }
        Ok(())
    }

    /// Passes `--frozen-lockfile` to `mockly start`.
    pub fn with_frozen_lockfile(mut self) -> Self {
        if !self.flags.contains(&"--frozen-lockfile") {
            self.flags.push("--frozen-lockfile");
        }
        self
    }

    /// Passes `--offline` to `mockly start`: packs come from the lock and the pack cache only.
    ///
    /// # Panics
    ///
    /// If [`with_deny_yanked`](Self::with_deny_yanked) was called, which mockly refuses
    /// together with `--offline`; see [`try_with_offline`](Self::try_with_offline) for a
    /// `Result`.
    pub fn with_offline(self) -> Self {
        self.try_with_offline().unwrap_or_else(|e| panic!("{e}"))
    }

    /// [`with_offline`](Self::with_offline), with an error instead of a panic when
    /// [`with_deny_yanked`](Self::with_deny_yanked) was called.
    pub fn try_with_offline(mut self) -> Result<Self, String> {
        self.check_not_both("--deny-yanked")?;
        if !self.flags.contains(&"--offline") {
            self.flags.push("--offline");
        }
        Ok(self)
    }

    /// Passes `--deny-yanked` to `mockly start`: fail instead of warning when a pack version
    /// in use was yanked.
    ///
    /// # Panics
    ///
    /// If [`with_offline`](Self::with_offline) was called: `--deny-yanked` reads each pack's
    /// yank state from the registry, so mockly refuses it together with `--offline`. See
    /// [`try_with_deny_yanked`](Self::try_with_deny_yanked) for a `Result`.
    pub fn with_deny_yanked(self) -> Self {
        self.try_with_deny_yanked()
            .unwrap_or_else(|e| panic!("{e}"))
    }

    /// [`with_deny_yanked`](Self::with_deny_yanked), with an error instead of a panic when
    /// [`with_offline`](Self::with_offline) was called.
    pub fn try_with_deny_yanked(mut self) -> Result<Self, String> {
        self.check_not_both("--offline")?;
        if !self.flags.contains(&"--deny-yanked") {
            self.flags.push("--deny-yanked");
        }
        Ok(self)
    }

    /// Sets a registry's bearer token as `MOCKLY_REGISTRY_TOKEN_<HOST>` in the container's
    /// environment. Errors (naming the host only) for an invalid host.
    pub fn with_registry_token(
        mut self,
        host: &str,
        token: impl Into<String>,
    ) -> Result<Self, String> {
        let name = mockly_driver::registry_token_env_var(host)?;
        self.env.retain(|(k, _)| *k != name);
        self.env.push((name, token.into()));
        Ok(self)
    }

    /// Bind-mounts a host directory as the pack cache (`MOCKLY_CACHE_DIR`), so packs are not
    /// downloaded on every run. The container runs as UID 65532, which must be able to write
    /// to it for downloads and `--frozen-lockfile`.
    pub fn with_cache_dir(mut self, host_dir: impl AsRef<std::path::Path>) -> Self {
        let dir = std::path::absolute(host_dir.as_ref())
            .unwrap_or_else(|_| host_dir.as_ref().to_path_buf());
        self.mounts.push(Mount::bind_mount(
            dir.to_string_lossy().into_owned(),
            CONTAINER_CACHE_DIR,
        ));
        self.env.retain(|(k, _)| k != "MOCKLY_CACHE_DIR");
        self.env.push((
            "MOCKLY_CACHE_DIR".to_string(),
            CONTAINER_CACHE_DIR.to_string(),
        ));
        self
    }

    /// Exposes another container port, e.g. one a pack's own server listens on (the port the
    /// pack declares plus its entry's port offset); read it with `get_host_port_ipv4` on the
    /// container.
    pub fn with_exposed_port(mut self, port: u16) -> Self {
        self.ports.push(ContainerPort::Tcp(port));
        self
    }
}

impl Image for MocklyImage {
    fn name(&self) -> &str {
        DEFAULT_IMAGE
    }

    fn image_selection(&self) -> ImageSelection {
        ImageSelection::from_tag(self.tag.as_str())
    }

    fn ready_conditions(&self) -> Vec<WaitFor> {
        vec![WaitFor::Http(Box::new(
            HttpWaitStrategy::new("/api/protocols")
                .with_port(ContainerPort::Tcp(API_PORT))
                .with_expected_status_code(200u16),
        ))]
    }

    fn expose_ports(&self) -> &[ContainerPort] {
        &self.ports
    }

    fn cmd(&self) -> impl IntoIterator<Item = impl Into<Cow<'_, str>>> {
        let mut cmd = vec!["start", "-c", CONTAINER_CONFIG_PATH];
        cmd.extend(self.flags.iter().copied());
        cmd
    }

    fn env_vars(
        &self,
    ) -> impl IntoIterator<Item = (impl Into<Cow<'_, str>>, impl Into<Cow<'_, str>>)> {
        self.env.iter().map(|(k, v)| (k.as_str(), v.as_str()))
    }

    fn mounts(&self) -> impl IntoIterator<Item = &Mount> {
        self.mounts.iter()
    }

    fn copy_to_sources(&self) -> impl IntoIterator<Item = &CopyToContainer> {
        self.copy_to_sources.iter()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn default_image_uses_latest_tag() {
        let image = MocklyImage::default();
        assert_eq!(image.name(), DEFAULT_IMAGE);
        assert_eq!(
            image.image_selection(),
            ImageSelection::from_tag(DEFAULT_TAG)
        );
    }

    #[test]
    fn inline_config_overrides_config_yaml() {
        let image = MocklyImage::default().with_inline_config("mockly: {}");
        assert_eq!(image.config_yaml, "mockly: {}");
    }

    #[test]
    fn default_config_exposes_api_port() {
        let image = MocklyImage::default();
        assert!(image.config_yaml.contains("port: 9091"));
    }

    fn cmd_of(image: &MocklyImage) -> Vec<String> {
        image
            .cmd()
            .into_iter()
            .map(Into::into)
            .map(|s: Cow<'_, str>| s.into_owned())
            .collect()
    }

    #[test]
    fn packs_are_appended_to_the_config_in_either_order() {
        let a = MocklyImage::default()
            .with_pack("a/b:1.0.0")
            .with_inline_config("protocols: {}");
        let b = MocklyImage::default()
            .with_inline_config("protocols: {}")
            .with_pack("a/b:1.0.0");
        for image in [a, b] {
            assert_eq!(
                image.rendered_config(),
                "protocols: {}\npacks:\n  - ref: \"a/b:1.0.0\"\n"
            );
        }
        let image = MocklyImage::default().with_pack("team/o'neil");
        assert!(image
            .rendered_config()
            .ends_with("packs:\n  - ref: \"team/o'neil\"\n"));
        assert_eq!(image.copy_to_sources().into_iter().count(), 1);
    }

    #[test]
    fn pack_entries_are_written_with_remaps_and_allow() {
        let image = MocklyImage::default()
            .with_inline_config("protocols: {}")
            .with_pack("a/plain:1.0.0")
            .with_pack_entry(
                mockly_driver::PackEntry::new("team/o'neil:1.0.0")
                    .port_offset(100)
                    .path_prefix("/hooks")
                    .allow(["webhooks", "local-network"]),
            );
        assert_eq!(
            image.rendered_config(),
            "protocols: {}\npacks:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"team/o'neil:1.0.0\"\n    \
             path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\", \"local-network\"]\n"
        );
    }

    #[test]
    #[should_panic(expected = "port_offset 65535 is out of range")]
    fn an_invalid_pack_entry_panics() {
        let _ = MocklyImage::default()
            .with_pack_entry(mockly_driver::PackEntry::new("a/b").port_offset(65535));
    }

    #[test]
    #[should_panic(expected = "ref must not be empty")]
    fn an_empty_pack_ref_panics() {
        let _ = MocklyImage::default().with_pack(" ");
    }

    #[test]
    fn pack_id_uses_the_built_in_default_host() {
        assert_eq!(crate::pack_id("[::1]/ns/n").unwrap(), "[::1]/ns/n");
        assert_eq!(
            crate::pack_id("acme/api:^1.0.0").unwrap(),
            "mockly-packs.dever.dk/acme/api"
        );
        assert_eq!(
            crate::pack_id("registry.example.com/acme/api:1.2.0").unwrap(),
            "registry.example.com/acme/api"
        );
    }

    #[test]
    fn lock_file_is_copied_when_it_exists() {
        let dir = std::env::temp_dir().join(format!("mockly-tc-lock-{}", std::process::id()));
        std::fs::create_dir_all(&dir).unwrap();
        let lock = dir.join("mockly.lock");
        std::fs::write(&lock, "version: 1\nend: true\n").unwrap();
        let image = MocklyImage::default().with_lock_file(&lock);
        assert_eq!(image.lock.as_deref(), Some(&b"version: 1\nend: true\n"[..]));
        assert_eq!(image.copy_to_sources().into_iter().count(), 2);
        let missing = dir.join("nope.lock");
        let err = MocklyImage::default()
            .try_with_lock_file(&missing)
            .unwrap_err();
        assert_eq!(
            err,
            format!("lockFile {} does not exist", missing.display())
        );
        std::fs::remove_dir_all(dir).unwrap();
    }

    #[test]
    #[should_panic(expected = "does not exist")]
    fn missing_lock_file_panics() {
        let _ = MocklyImage::default().with_lock_file("/nonexistent/mockly.lock");
    }

    #[test]
    #[should_panic(expected = "already has a top-level packs: block")]
    fn pack_with_an_inline_config_that_has_packs_panics() {
        let _ = MocklyImage::default()
            .with_inline_config("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")
            .with_pack("a/b:1.0.0");
    }

    #[test]
    #[should_panic(expected = "already has a top-level packs: block")]
    fn inline_config_with_packs_after_a_pack_panics() {
        let _ = MocklyImage::default()
            .with_pack("a/b:1.0.0")
            .with_inline_config("packs :\n  - ref: x/y:1.0.0\n");
    }

    #[test]
    fn inline_config_with_packs_alone_is_kept() {
        let yaml = "packs:\n  - ref: x/y:1.0.0\n";
        let image = MocklyImage::default().with_inline_config(yaml);
        assert_eq!(image.rendered_config(), yaml);
        let nested = MocklyImage::default()
            .with_inline_config("x:\n  packs: []\n")
            .with_pack("a/b:1.0.0");
        assert!(nested
            .rendered_config()
            .ends_with("packs:\n  - ref: \"a/b:1.0.0\"\n"));
    }

    #[test]
    fn flags_tokens_cache_dir_and_ports() {
        let image = MocklyImage::default()
            .with_frozen_lockfile()
            .with_offline()
            .with_offline()
            .with_registry_token("localhost:5055", "tok")
            .unwrap()
            .with_cache_dir("/host/cache")
            .with_exposed_port(8080);
        assert_eq!(
            cmd_of(&image),
            vec![
                "start",
                "-c",
                CONTAINER_CONFIG_PATH,
                "--frozen-lockfile",
                "--offline"
            ]
        );
        let env: Vec<(String, String)> = image
            .env_vars()
            .into_iter()
            .map(|(k, v)| (k.into().into_owned(), v.into().into_owned()))
            .collect();
        assert!(env.contains(&(
            "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055".into(),
            "tok".into()
        )));
        assert!(env.contains(&("MOCKLY_CACHE_DIR".into(), CONTAINER_CACHE_DIR.into())));
        assert_eq!(image.mounts().into_iter().count(), 1);
        assert!(image.expose_ports().contains(&ContainerPort::Tcp(8080)));
        assert!(
            !format!("{:?}", image).contains("tok\""),
            "Debug prints a token"
        );
    }

    #[test]
    fn deny_yanked_adds_the_flag_once() {
        let image = MocklyImage::default().with_deny_yanked().with_deny_yanked();
        assert_eq!(
            cmd_of(&image),
            vec!["start", "-c", CONTAINER_CONFIG_PATH, "--deny-yanked"]
        );
    }

    #[test]
    #[should_panic(expected = "can't be combined with with_offline()")]
    fn deny_yanked_after_offline_panics() {
        let _ = MocklyImage::default().with_offline().with_deny_yanked();
    }

    #[test]
    #[should_panic(expected = "can't be combined with with_offline()")]
    fn offline_after_deny_yanked_panics() {
        let _ = MocklyImage::default().with_deny_yanked().with_offline();
    }

    #[test]
    fn try_offline_and_deny_yanked_return_errors() {
        let err = MocklyImage::default()
            .try_with_offline()
            .unwrap()
            .try_with_deny_yanked()
            .unwrap_err();
        assert!(
            err.contains("can't be combined with with_offline()"),
            "{err}"
        );
        let err = MocklyImage::default()
            .try_with_deny_yanked()
            .unwrap()
            .try_with_offline()
            .unwrap_err();
        assert!(
            err.contains("can't be combined with with_offline()"),
            "{err}"
        );
        let image = MocklyImage::default().try_with_deny_yanked().unwrap();
        assert_eq!(
            cmd_of(&image),
            vec!["start", "-c", CONTAINER_CONFIG_PATH, "--deny-yanked"]
        );
    }

    #[test]
    fn invalid_registry_host_names_host_not_token() {
        let err = MocklyImage::default()
            .with_registry_token("bad host", "s3cr3t")
            .unwrap_err();
        assert!(err.contains("bad host") && !err.contains("s3cr3t"));
    }

    #[test]
    fn image_starts_with_config_file() {
        let image = MocklyImage::default();
        let cmd: Vec<String> = image
            .cmd()
            .into_iter()
            .map(Into::into)
            .map(|s: Cow<'_, str>| s.into_owned())
            .collect();

        assert_eq!(cmd, vec!["start", "-c", CONTAINER_CONFIG_PATH]);
        assert_eq!(image.copy_to_sources().into_iter().count(), 1);
    }
}
