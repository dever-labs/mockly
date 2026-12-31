//! Pack entries (a `packs:` item with remaps and capabilities) and pack ids.

/// The registry a pack reference without a host resolves against, unless
/// `MOCKLY_DEFAULT_REGISTRY_HOST` says otherwise.
pub const DEFAULT_REGISTRY_HOST: &str = "mockly-packs.dever.dk";

/// Lets the pack's webhooks fire, to public addresses only.
pub const ALLOW_WEBHOOKS: &str = "webhooks";
/// Lets the pack send its SNMP traps, to public addresses only.
pub const ALLOW_SNMP_TRAPS: &str = "snmp-traps";
/// Lets allowed webhooks and SNMP traps also reach this machine, loopback, link-local and
/// private addresses. Only valid together with [`ALLOW_WEBHOOKS`] or [`ALLOW_SNMP_TRAPS`].
pub const ALLOW_LOCAL_NETWORK: &str = "local-network";
/// Keeps protocol-wide faults in the pack's scenarios.
pub const ALLOW_GLOBAL_FAULTS: &str = "global-faults";

const CAPABILITIES: [&str; 4] = [
    ALLOW_WEBHOOKS,
    ALLOW_LOCAL_NETWORK,
    ALLOW_GLOBAL_FAULTS,
    ALLOW_SNMP_TRAPS,
];

/// One `packs:` entry: a pack reference plus its remaps (`port_offset`, `path_prefix`) and
/// the capabilities it is granted (`allow`). A plain reference in
/// [`PackOptions::packs`](crate::PackOptions::packs) is an entry with only the reference.
///
/// ```
/// use mockly_driver::{PackEntry, ALLOW_WEBHOOKS};
///
/// let entry = PackEntry::new("registry.example.com/acme/hooks:^1.0.0")
///     .port_offset(100)
///     .path_prefix("/hooks")
///     .allow([ALLOW_WEBHOOKS]);
/// assert!(entry.validate().is_ok());
/// ```
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct PackEntry {
    /// The pack reference, `[host/]namespace/name[:tag]`.
    pub reference: String,
    /// Added to every port the pack binds (0–65534).
    pub port_offset: u32,
    /// Confines the paths the pack serves to this prefix, such as `/orders` or `/api/v2`.
    pub path_prefix: Option<String>,
    /// The capabilities the pack is granted (`ALLOW_*`).
    pub allow: Vec<String>,
}

impl PackEntry {
    /// An entry for `reference` without remaps or capabilities.
    pub fn new(reference: impl Into<String>) -> Self {
        PackEntry {
            reference: reference.into(),
            ..Default::default()
        }
    }

    /// Sets the port offset (0–65534), added to every port the pack binds.
    pub fn port_offset(mut self, offset: u32) -> Self {
        self.port_offset = offset;
        self
    }

    /// Sets the path prefix the pack's paths are confined to, such as `/orders`.
    pub fn path_prefix(mut self, prefix: impl Into<String>) -> Self {
        self.path_prefix = Some(prefix.into());
        self
    }

    /// Sets the capabilities the pack is granted, replacing any set before.
    pub fn allow<I, S>(mut self, capabilities: I) -> Self
    where
        I: IntoIterator<Item = S>,
        S: Into<String>,
    {
        self.allow = capabilities.into_iter().map(Into::into).collect();
        self
    }

    /// Reports what mockly would refuse in this entry, with mockly's own rules: an empty
    /// reference, a port offset over 65534, a malformed path prefix, an unknown capability,
    /// or `local-network` without `webhooks` or `snmp-traps`.
    pub fn validate(&self) -> Result<(), String> {
        let r = &self.reference;
        if r.trim().is_empty() {
            return Err("pack entry: ref must not be empty".into());
        }
        if self.port_offset > 65534 {
            return Err(format!(
                "pack {r}: port_offset {} is out of range: it is added to every port the pack \
                 binds, so it must be between 0 and 65534",
                self.port_offset
            ));
        }
        if let Some(prefix) = self.path_prefix.as_deref().filter(|p| !p.is_empty()) {
            if !is_path_prefix(prefix) {
                return Err(format!(
                    "pack {r}: path_prefix {prefix:?}: it must be one or more literal path \
                     segments such as \"/payments\" or \"/api/v2\" (letters, digits, \"-\", \"_\", \
                     \".\" and \"~\" only)"
                ));
            }
        }
        for a in &self.allow {
            if !CAPABILITIES.contains(&a.as_str()) {
                return Err(format!(
                    "pack {r}: allow: unknown capability {a:?} (known: {})",
                    CAPABILITIES.join(", ")
                ));
            }
        }
        let has = |c: &str| self.allow.iter().any(|a| a == c);
        if has(ALLOW_LOCAL_NETWORK) && !has(ALLOW_WEBHOOKS) && !has(ALLOW_SNMP_TRAPS) {
            return Err(format!(
                "pack {r}: allow: \"local-network\" only widens what the pack's webhooks and \
                 SNMP traps may reach, so it needs \"webhooks\" or \"snmp-traps\" as well"
            ));
        }
        Ok(())
    }

    /// This entry as an item of a `packs:` list (`  - ref: ...`, then the fields that are
    /// set), every string quoted, ending in a newline.
    pub fn to_yaml(&self) -> String {
        // A JSON string is a valid YAML double-quoted scalar.
        let q = |s: &str| serde_json::to_string(s).expect("a string always serializes");
        let mut out = format!("  - ref: {}\n", q(&self.reference));
        if let Some(prefix) = self.path_prefix.as_deref().filter(|p| !p.is_empty()) {
            out.push_str(&format!("    path_prefix: {}\n", q(prefix)));
        }
        if self.port_offset != 0 {
            out.push_str(&format!("    port_offset: {}\n", self.port_offset));
        }
        if !self.allow.is_empty() {
            let items: Vec<String> = self.allow.iter().map(|a| q(a)).collect();
            out.push_str(&format!("    allow: [{}]\n", items.join(", ")));
        }
        out
    }
}

impl From<&str> for PackEntry {
    fn from(reference: &str) -> Self {
        PackEntry::new(reference)
    }
}

impl From<String> for PackEntry {
    fn from(reference: String) -> Self {
        PackEntry::new(reference)
    }
}

fn is_path_prefix(prefix: &str) -> bool {
    let Some(rest) = prefix.strip_prefix('/') else {
        return false;
    };
    !prefix.ends_with('/')
        && rest.split('/').all(|seg| {
            !seg.is_empty()
                && seg != "."
                && seg != ".."
                && seg
                    .chars()
                    .all(|c| c.is_ascii_alphanumeric() || "-_.~".contains(c))
        })
}

fn is_pack_segment(seg: &str) -> bool {
    // [a-z0-9]+(?:[._-][a-z0-9]+)*
    let alnum = |c: char| c.is_ascii_lowercase() || c.is_ascii_digit();
    let mut prev_sep = true;
    for c in seg.chars() {
        if alnum(c) {
            prev_sep = false;
        } else if "._-".contains(c) && !prev_sep {
            prev_sep = true;
        } else {
            return false;
        }
    }
    !seg.is_empty() && !prev_sep && seg.len() <= 128
}

/// The `host/namespace/name` id of a pack reference — what the `pack` argument of the call,
/// scenario and state helpers (`?pack=`) takes — read as mockly reads it: a first segment is
/// the registry host only if it contains a `.` or `:` or is `localhost`; otherwise
/// `MOCKLY_DEFAULT_REGISTRY_HOST`, else [`DEFAULT_REGISTRY_HOST`]. The tag is dropped.
///
/// ```
/// assert_eq!(mockly_driver::pack_id_with_default_host("acme/api:^1.0.0", "mockly-packs.dever.dk").unwrap(),
///            "mockly-packs.dever.dk/acme/api");
/// assert_eq!(mockly_driver::pack_id("registry.example.com/acme/api:1.2.0").unwrap(),
///            "registry.example.com/acme/api");
/// ```
pub fn pack_id(reference: &str) -> Result<String, String> {
    let env = std::env::var("MOCKLY_DEFAULT_REGISTRY_HOST").unwrap_or_default();
    let host = match env.trim() {
        "" => DEFAULT_REGISTRY_HOST,
        h => h,
    };
    pack_id_with_default_host(reference, host)
}

/// [`pack_id`] with the registry a reference without a host resolves against given
/// explicitly.
pub fn pack_id_with_default_host(reference: &str, default_host: &str) -> Result<String, String> {
    let raw = reference.trim();
    let raw = raw.split('#').next().unwrap_or("");
    let mut segs: Vec<&str> = raw.split('/').collect();
    let mut host = default_host;
    if segs[0].contains('.') || segs[0].contains(':') || segs[0] == "localhost" {
        host = segs.remove(0);
    }
    if segs.len() != 2 {
        return Err(format!(
            "pack reference {reference:?} must be [host/]namespace/name[:tag]"
        ));
    }
    let namespace = segs[0];
    let mut name = segs[1];
    if let Some((n, tag)) = name.rsplit_once(':') {
        if tag.is_empty() {
            return Err(format!("pack reference {reference:?} has an empty tag"));
        }
        name = n;
    }
    for seg in [namespace, name] {
        if !is_pack_segment(seg) {
            return Err(format!(
                "pack reference {reference:?}: invalid namespace or name {seg:?}"
            ));
        }
    }
    Ok(format!("{host}/{namespace}/{name}"))
}
