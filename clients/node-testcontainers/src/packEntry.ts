/** The registry mockly resolves a pack reference without a host against, unless MOCKLY_DEFAULT_REGISTRY_HOST says otherwise. */
export const DEFAULT_REGISTRY_HOST = 'mockly-packs.dever.dk'

/** What a pack may do beyond answering requests (see "Capabilities: allow" in the packs guide). */
export type PackCapability = 'webhooks' | 'snmp-traps' | 'local-network' | 'global-faults'

const CAPABILITIES: readonly string[] = ['webhooks', 'local-network', 'global-faults', 'snmp-traps']

/** One `packs:` entry with its remaps and capabilities. A plain string is an entry with only `ref`. */
export interface PackEntry {
  /** The pack reference, `[host/]namespace/name[:tag]`. */
  ref: string
  /** Added to every port the pack binds (0–65534). */
  portOffset?: number
  /** Confines the paths the pack serves to this prefix, such as `/orders` or `/api/v2`. */
  pathPrefix?: string
  /** The capabilities the pack is granted. */
  allow?: PackCapability[]
}

/** Throws what mockly would refuse in a packs: entry, with mockly's own rules. */
export function validatePackEntry(entry: string | PackEntry): void {
  const e = typeof entry === 'string' ? { ref: entry } : entry
  if (typeof e.ref !== 'string' || e.ref.trim() === '') throw new Error('pack entry: ref must not be empty')
  if (e.portOffset !== undefined && !(Number.isInteger(e.portOffset) && e.portOffset >= 0 && e.portOffset <= 65534)) {
    throw new Error(
      `pack ${e.ref}: port_offset ${e.portOffset} is out of range: it is added to every port the pack binds, so it must be between 0 and 65534`,
    )
  }
  if (e.pathPrefix !== undefined && e.pathPrefix !== '' && !isPathPrefix(e.pathPrefix)) {
    throw new Error(
      `pack ${e.ref}: path_prefix ${JSON.stringify(e.pathPrefix)}: it must be one or more literal path segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)`,
    )
  }
  const allow: string[] = e.allow ?? []
  for (const a of allow) {
    if (!CAPABILITIES.includes(a)) {
      throw new Error(`pack ${e.ref}: allow: unknown capability ${JSON.stringify(a)} (known: ${CAPABILITIES.join(', ')})`)
    }
  }
  if (allow.includes('local-network') && !allow.includes('webhooks') && !allow.includes('snmp-traps')) {
    throw new Error(
      `pack ${e.ref}: allow: "local-network" only widens what the pack's webhooks and SNMP traps may reach, so it needs "webhooks" or "snmp-traps" as well`,
    )
  }
}

function isPathPrefix(prefix: string): boolean {
  if (!prefix.startsWith('/') || prefix.endsWith('/')) return false
  return prefix
    .slice(1)
    .split('/')
    .every((seg) => seg !== '.' && seg !== '..' && /^[A-Za-z0-9._~-]+$/.test(seg))
}

/** The entry as mockly.yaml spells it (snake_case keys, unset fields left out). */
export function toPackSpec(entry: string | PackEntry): Record<string, unknown> {
  const e = typeof entry === 'string' ? { ref: entry } : entry
  const spec: Record<string, unknown> = { ref: e.ref }
  if (e.pathPrefix) spec.path_prefix = e.pathPrefix
  if (e.portOffset) spec.port_offset = e.portOffset
  if (e.allow && e.allow.length > 0) spec.allow = [...e.allow]
  return spec
}

/** Options for {@link packId}. */
export interface PackIdOptions {
  /** The registry a reference without a host resolves against. */
  defaultHost?: string
}

/**
 * The `host/namespace/name` id of a pack reference — what the `pack` option
 * of the call, scenario and state helpers (the management API's `?pack=`)
 * takes — read as mockly reads it: a first segment is the registry host only
 * if it contains a `.` or `:` or is `localhost`. The tag is dropped. A
 * reference without a host resolves against {@link DEFAULT_REGISTRY_HOST}
 * (or `options.defaultHost`): the container does not see this process's
 * `MOCKLY_DEFAULT_REGISTRY_HOST`.
 *
 * ```ts
 * packId('acme/api:^1.0.0')                    // 'mockly-packs.dever.dk/acme/api'
 * packId('registry.example.com/acme/api:1.2.0') // 'registry.example.com/acme/api'
 * ```
 */
export function packId(ref: string, options: PackIdOptions = {}): string {
  let raw = ref.trim()
  const hash = raw.indexOf('#')
  if (hash >= 0) raw = raw.slice(0, hash)
  let segs = raw.split('/')
  let host = options.defaultHost ?? defaultRegistryHost()
  if (/[.:]/.test(segs[0]) || segs[0] === 'localhost') {
    host = segs[0]
    segs = segs.slice(1)
  }
  if (segs.length !== 2) throw new Error(`pack reference ${JSON.stringify(ref)} must be [host/]namespace/name[:tag]`)
  let [namespace, name] = segs
  const colon = name.lastIndexOf(':')
  if (colon >= 0) {
    if (colon === name.length - 1) throw new Error(`pack reference ${JSON.stringify(ref)} has an empty tag`)
    name = name.slice(0, colon)
  }
  for (const seg of [namespace, name]) {
    if (seg.length > 128 || !/^[a-z0-9]+(?:[._-][a-z0-9]+)*$/.test(seg)) {
      throw new Error(`pack reference ${JSON.stringify(ref)}: invalid namespace or name ${JSON.stringify(seg)}`)
    }
  }
  return `${host}/${namespace}/${name}`
}

// The container does not see this process's MOCKLY_DEFAULT_REGISTRY_HOST, so
// a host-less reference means the built-in default there.
function defaultRegistryHost(): string {
  return DEFAULT_REGISTRY_HOST
}
