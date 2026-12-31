"""Pack entries (a ``packs:`` item with remaps and capabilities) and pack ids."""

from __future__ import annotations

import json
import os
import re
from dataclasses import dataclass
from typing import Iterable, Union

DEFAULT_REGISTRY_HOST = "mockly-packs.dever.dk"
"""The registry a pack reference without a host resolves against, unless
MOCKLY_DEFAULT_REGISTRY_HOST says otherwise."""

PACK_CAPABILITIES = ("webhooks", "local-network", "global-faults", "snmp-traps")
"""The capabilities a pack can be granted with ``allow``."""

_PREFIX_SEGMENT = re.compile(r"[A-Za-z0-9._~-]+")
_PACK_SEGMENT = re.compile(r"[a-z0-9]+(?:[._-][a-z0-9]+)*")


@dataclass(frozen=True)
class PackEntry:
    """One ``packs:`` entry with its remaps and capabilities.

    ``port_offset`` is added to every port the pack binds (0-65534);
    ``path_prefix`` confines the paths it serves (``"/orders"``); ``allow``
    grants capabilities: ``"webhooks"``, ``"snmp-traps"``,
    ``"local-network"``, ``"global-faults"``. A plain string in ``packs`` is
    an entry with only ``ref``.
    """

    ref: str
    port_offset: int = 0
    path_prefix: str | None = None
    allow: tuple[str, ...] = ()


PackLike = Union[str, PackEntry]


def _as_entry(pack: PackLike) -> PackEntry:
    return PackEntry(ref=pack) if isinstance(pack, str) else pack


def validate_pack_entry(pack: PackLike) -> None:
    """Raise ValueError for what mockly would refuse in the entry, with mockly's own rules."""
    e = _as_entry(pack)
    if not isinstance(e.ref, str) or not e.ref.strip():
        raise ValueError("pack entry: ref must not be empty")
    off = e.port_offset
    if isinstance(off, bool) or not isinstance(off, int) or not 0 <= off <= 65534:
        raise ValueError(
            f"pack {e.ref}: port_offset {off!r} is out of range: it is added to every "
            "port the pack binds, so it must be between 0 and 65534"
        )
    if e.path_prefix and not _is_path_prefix(e.path_prefix):
        raise ValueError(
            f"pack {e.ref}: path_prefix {e.path_prefix!r}: it must be one or more literal path "
            'segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)'
        )
    if isinstance(e.allow, str):
        raise ValueError(f"pack {e.ref}: allow must be a list of capabilities, not a string")
    for a in e.allow:
        if a not in PACK_CAPABILITIES:
            raise ValueError(
                f"pack {e.ref}: allow: unknown capability {a!r} (known: {', '.join(PACK_CAPABILITIES)})"
            )
    if "local-network" in e.allow and "webhooks" not in e.allow and "snmp-traps" not in e.allow:
        raise ValueError(
            f'pack {e.ref}: allow: "local-network" only widens what the pack\'s webhooks and '
            'SNMP traps may reach, so it needs "webhooks" or "snmp-traps" as well'
        )


def _is_path_prefix(prefix: str) -> bool:
    if not prefix.startswith("/") or prefix.endswith("/"):
        return False
    return all(
        seg not in (".", "..") and _PREFIX_SEGMENT.fullmatch(seg) is not None
        for seg in prefix[1:].split("/")
    )


def pack_yaml(packs: Iterable[PackLike]) -> str:
    """The ``packs:`` block for ``packs`` (empty when there are none)."""
    entries = [_as_entry(p) for p in packs]
    if not entries:
        return ""
    q = json.dumps  # a JSON string is a valid YAML double-quoted scalar
    out = ["packs:"]
    for e in entries:
        out.append(f"  - ref: {q(e.ref)}")
        if e.path_prefix:
            out.append(f"    path_prefix: {q(e.path_prefix)}")
        if e.port_offset:
            out.append(f"    port_offset: {e.port_offset}")
        if e.allow:
            out.append(f"    allow: [{', '.join(q(a) for a in e.allow)}]")
    return "\n".join(out) + "\n"


def pack_id(ref: str, *, default_host: str | None = None) -> str:
    """The ``host/namespace/name`` id of a pack reference, for the ``pack=`` helpers.

    Read as mockly reads it: a first segment is the registry host only if it
    contains a ``.`` or ``:`` or is ``localhost``; otherwise ``default_host``,
    else MOCKLY_DEFAULT_REGISTRY_HOST, else ``mockly-packs.dever.dk``. The
    tag is dropped::

        pack_id("acme/api:^1.0.0")                     # "mockly-packs.dever.dk/acme/api"
        pack_id("registry.example.com/acme/api:1.2.0") # "registry.example.com/acme/api"
    """
    if default_host is None:
        default_host = os.environ.get("MOCKLY_DEFAULT_REGISTRY_HOST", "").strip() or DEFAULT_REGISTRY_HOST
    return _pack_id(ref, default_host)


def _pack_id(ref: str, default_host: str) -> str:
    raw = ref.strip().split("#", 1)[0]
    segs = raw.split("/")
    host = default_host
    if "." in segs[0] or ":" in segs[0] or segs[0] == "localhost":
        host, segs = segs[0], segs[1:]
    if len(segs) != 2:
        raise ValueError(f"pack reference {ref!r} must be [host/]namespace/name[:tag]")
    namespace, name = segs
    if ":" in name:
        name, tag = name.rsplit(":", 1)
        if not tag:
            raise ValueError(f"pack reference {ref!r} has an empty tag")
    for seg in (namespace, name):
        if len(seg) > 128 or _PACK_SEGMENT.fullmatch(seg) is None:
            raise ValueError(f"pack reference {ref!r}: invalid namespace or name {seg!r}")
    return f"{host}/{namespace}/{name}"
