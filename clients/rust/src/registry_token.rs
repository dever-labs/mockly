//! The `MOCKLY_REGISTRY_TOKEN_<HOST>` environment variables mockly reads registry
//! bearer tokens from.

use std::collections::HashMap;
use std::net::Ipv6Addr;

fn is_hostname(s: &str) -> bool {
    if s.is_empty() || s.len() > 253 {
        return false;
    }
    s.split('.').all(|label| {
        let b = label.as_bytes();
        !b.is_empty()
            && b[0].is_ascii_alphanumeric()
            && b[b.len() - 1].is_ascii_alphanumeric()
            && b.iter().all(|c| c.is_ascii_alphanumeric() || *c == b'-')
    })
}

/// Returns the environment variable mockly reads `host`'s bearer token from:
/// `MOCKLY_REGISTRY_TOKEN_` followed by the host upper-cased, with `.` written as
/// `_`, `-` as `__` and the `:` before a port as `___` (a bracketed IPv6 address
/// becomes `_` and its 32 hex digits). A trailing dot and leading zeros of the
/// port are dropped first, as mockly does:
///
/// ```
/// assert_eq!(
///     mockly_driver::registry_token_env_var("localhost:5000").unwrap(),
///     "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000"
/// );
/// ```
///
/// Errors (naming the host) for something that is not a `host[:port]`.
pub fn registry_token_env_var(host: &str) -> Result<String, String> {
    let h = host.trim();
    let invalid = || format!("invalid registry host {:?} (want host[:port])", host);
    let name;
    let mut port: Option<&str> = None;
    if let Some(rest) = h.strip_prefix('[') {
        let end = rest.find(']').ok_or_else(invalid)?;
        let addr: Ipv6Addr = rest[..end].parse().map_err(|_| invalid())?;
        name = format!(
            "_{}",
            addr.octets()
                .iter()
                .map(|b| format!("{:02X}", b))
                .collect::<String>()
        );
        let after = &rest[end + 1..];
        if !after.is_empty() {
            port = Some(after.strip_prefix(':').ok_or_else(invalid)?);
        }
    } else {
        let mut hostname = h;
        if let Some(i) = h.rfind(':') {
            hostname = &h[..i];
            port = Some(&h[i + 1..]);
        }
        let hostname = hostname.strip_suffix('.').unwrap_or(hostname);
        if !is_hostname(hostname) {
            return Err(invalid());
        }
        name = hostname
            .to_ascii_uppercase()
            .replace('-', "__")
            .replace('.', "_");
    }
    let suffix = match port {
        None => String::new(),
        Some(p) => {
            if p.is_empty() || p.len() > 5 || !p.bytes().all(|c| c.is_ascii_digit()) {
                return Err(invalid());
            }
            let n: u32 = p.parse().map_err(|_| invalid())?;
            if !(1..=65535).contains(&n) {
                return Err(invalid());
            }
            format!("___{}", n)
        }
    };
    Ok(format!("MOCKLY_REGISTRY_TOKEN_{}{}", name, suffix))
}

/// Maps registry host to token into environment variables. Errors name the
/// host, never the token.
pub fn registry_token_env(
    tokens: &HashMap<String, String>,
) -> Result<Vec<(String, String)>, String> {
    let mut seen: HashMap<String, &str> = HashMap::new();
    let mut env = Vec::with_capacity(tokens.len());
    for (host, token) in tokens {
        let name = registry_token_env_var(host)?;
        if let Some(other) = seen.insert(name.clone(), host) {
            return Err(format!(
                "registry hosts {:?} and {:?} are the same registry",
                other, host
            ));
        }
        env.push((name, token.clone()));
    }
    env.sort();
    Ok(env)
}
