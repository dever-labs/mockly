"""The MOCKLY_REGISTRY_TOKEN_<HOST> variable name mockly reads a registry's token from."""

import ipaddress
import re

_HOSTNAME_RE = re.compile(r"^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$")


def registry_token_env_var(host: str) -> str:
    """Return the environment variable mockly reads ``host``'s bearer token from.

    ``MOCKLY_REGISTRY_TOKEN_`` followed by the host upper-cased, with ``.``
    written as ``_``, ``-`` as ``__`` and the ``:`` before a port as ``___``
    (a bracketed IPv6 address becomes ``_`` and its 32 hex digits). A trailing
    dot and leading zeros of the port are dropped first, as mockly does::

        registry_token_env_var("localhost:5000")  # MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000

    Raises ValueError for something that is not a ``host[:port]``.
    """
    h = host.strip()
    invalid = ValueError(f"invalid registry host {host!r} (want host[:port])")
    port: str | None = None
    if h.startswith("["):
        end = h.find("]")
        if end < 0:
            raise invalid
        try:
            addr = ipaddress.IPv6Address(h[1:end])
        except ValueError:
            raise invalid from None
        if addr.scope_id:
            raise invalid
        rest = h[end + 1:]
        if rest:
            if not rest.startswith(":"):
                raise invalid
            port = rest[1:]
        name = "_" + addr.packed.hex().upper()
    else:
        hostname = h
        if ":" in h:
            hostname, port = h.rsplit(":", 1)
        if hostname.endswith("."):
            hostname = hostname[:-1]
        if len(hostname) > 253 or not _HOSTNAME_RE.match(hostname):
            raise invalid
        name = hostname.upper().replace("-", "__").replace(".", "_")
    suffix = ""
    if port is not None:
        if not re.fullmatch(r"[0-9]{1,5}", port) or not 1 <= int(port) <= 65535:
            raise invalid
        suffix = f"___{int(port)}"
    return f"MOCKLY_REGISTRY_TOKEN_{name}{suffix}"


def registry_token_env(tokens: dict[str, str] | None) -> dict[str, str]:
    """``registry_tokens`` as environment variables; errors name the host, never the token."""
    env: dict[str, str] = {}
    seen: dict[str, str] = {}
    for host, token in (tokens or {}).items():
        name = registry_token_env_var(host)
        if name in seen:
            raise ValueError(f"registry hosts {seen[name]!r} and {host!r} are the same registry")
        seen[name] = host
        env[name] = token
    return env
