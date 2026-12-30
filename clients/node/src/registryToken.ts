import { isIPv6 } from 'net'

const HOSTNAME_RE = /^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$/

/** The 16 bytes of an IPv6 address already checked with isIPv6, as 32 upper-case hex digits. */
function ipv6Hex(addr: string): string {
  let s = addr
  const v4 = /(\d+)\.(\d+)\.(\d+)\.(\d+)$/.exec(s)
  if (v4) {
    const b = v4.slice(1).map(Number)
    s = s.slice(0, v4.index) + ((b[0] << 8) | b[1]).toString(16) + ':' + ((b[2] << 8) | b[3]).toString(16)
  }
  const [head, tail] = s.split('::')
  const left = head ? head.split(':') : []
  const right = tail !== undefined && tail !== '' ? tail.split(':') : []
  const groups = tail === undefined ? left : [...left, ...Array(8 - left.length - right.length).fill('0'), ...right]
  return groups.map((g) => g.padStart(4, '0')).join('').toUpperCase()
}

/**
 * The environment variable mockly reads a registry's bearer token from:
 * `MOCKLY_REGISTRY_TOKEN_` followed by the host upper-cased, with `.` written
 * as `_`, `-` as `__` and the `:` before a port as `___` (a bracketed IPv6
 * address becomes `_` and its 32 hex digits). A trailing dot and leading
 * zeros of the port are dropped first, as mockly does.
 *
 * @example registryTokenEnvVar('localhost:5000') // 'MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000'
 * @throws for something that is not a `host[:port]`
 */
export function registryTokenEnvVar(host: string): string {
  const h = host.trim()
  const invalid = new Error(`invalid registry host ${JSON.stringify(host)} (want host[:port])`)
  let name: string
  let port: string | undefined
  if (h.startsWith('[')) {
    const end = h.indexOf(']')
    if (end < 0 || !isIPv6(h.slice(1, end))) throw invalid
    const rest = h.slice(end + 1)
    if (rest !== '') {
      if (!rest.startsWith(':')) throw invalid
      port = rest.slice(1)
    }
    name = '_' + ipv6Hex(h.slice(1, end))
  } else {
    const i = h.lastIndexOf(':')
    let hostname = h
    if (i >= 0) {
      hostname = h.slice(0, i)
      port = h.slice(i + 1)
    }
    hostname = hostname.replace(/\.$/, '')
    if (hostname.length > 253 || !HOSTNAME_RE.test(hostname)) throw invalid
    name = hostname.toUpperCase().replace(/-/g, '__').replace(/\./g, '_')
  }
  let suffix = ''
  if (port !== undefined) {
    const n = Number(port)
    if (!/^\d{1,5}$/.test(port) || n < 1 || n > 65535) throw invalid
    suffix = `___${n}`
  }
  return `MOCKLY_REGISTRY_TOKEN_${name}${suffix}`
}

/** `registryTokens` as environment variables; errors name the host, never the token. */
export function registryTokenEnv(tokens: Record<string, string> | undefined): Record<string, string> {
  const env: Record<string, string> = {}
  const seen: Record<string, string> = {}
  for (const [host, token] of Object.entries(tokens ?? {})) {
    const name = registryTokenEnvVar(host)
    if (seen[name] !== undefined) {
      throw new Error(`registry hosts ${JSON.stringify(seen[name])} and ${JSON.stringify(host)} are the same registry`)
    }
    seen[name] = host
    env[name] = token
  }
  return env
}
