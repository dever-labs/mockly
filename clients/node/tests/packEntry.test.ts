import { describe, it, expect, afterEach } from 'vitest'
import yaml from 'js-yaml'
import { packId, validatePackEntry } from '../src/index.js'
import { toPackSpec } from '../src/packEntry.js'

// The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
const PACK_ID_CASES: Array<[string, string]> = [
  ['payments-team/payments-api', 'mockly-packs.dever.dk/payments-team/payments-api'],
  ['payments-team/payments-api:2.3.0', 'mockly-packs.dever.dk/payments-team/payments-api'],
  ['mockly-registry.acme.internal/payments-team/payments-api:^2.3.0', 'mockly-registry.acme.internal/payments-team/payments-api'],
  ['localhost:5000/ns/name:1.0.0', 'localhost:5000/ns/name'],
  ['localhost/ns/name', 'localhost/ns/name'],
  ['acme.example/a/b:~1.4.0', 'acme.example/a/b'],
  ['a.io/ns/name:latest', 'a.io/ns/name'],
  ['a.io/ns/name:1.2.3-rc.1', 'a.io/ns/name'],
  ['a.io/my.ns/my-name_v2', 'a.io/my.ns/my-name_v2'],
  ['[::1]:5000/ns/name:1.0.0', '[::1]:5000/ns/name'],
  ['  acme/api:^1.0.0  ', 'mockly-packs.dever.dk/acme/api'],
  ['[::1]/ns/n', '[::1]/ns/n'],
  ['a/b#frag', 'mockly-packs.dever.dk/a/b'],
  ['A.Example.COM/ns/name:1.0.0', 'A.Example.COM/ns/name'],
]
const PACK_ID_ERRORS = [
  '', '   ', 'just-a-name', 'a.io/too/many/segments', 'a.io/ns/name:',
  'a.io/UPPER/name', 'a.io/ns/Name', 'a.io/ns/-bad', 'a.io/ns/bad-', 'acme/api\n:1.0.0',
]

describe('packId', () => {
  afterEach(() => {
    delete process.env.MOCKLY_DEFAULT_REGISTRY_HOST
  })

  it.each(PACK_ID_CASES)('%s → %s', (ref, want) => {
    expect(packId(ref)).toBe(want)
  })

  it.each(PACK_ID_ERRORS)('rejects %j', (ref) => {
    expect(() => packId(ref)).toThrow()
  })

  it('uses MOCKLY_DEFAULT_REGISTRY_HOST for a host-less ref only', () => {
    process.env.MOCKLY_DEFAULT_REGISTRY_HOST = ' my.internal.registry '
    expect(packId('team/api:1.0.0')).toBe('my.internal.registry/team/api')
    expect(packId('other.host/team/api:1.0.0')).toBe('other.host/team/api')
    expect(packId('team/api', { defaultHost: 'packs.acme.internal' })).toBe('packs.acme.internal/team/api')
  })
})

describe('validatePackEntry', () => {
  it.each([
    [{ ref: ' ' }, 'ref must not be empty'],
    [{ ref: 'a/b', portOffset: -1 }, 'port_offset -1 is out of range'],
    [{ ref: 'a/b', portOffset: 65535 }, 'port_offset 65535 is out of range'],
    [{ ref: 'a/b', portOffset: 1.5 }, 'out of range'],
    [{ ref: 'a/b', pathPrefix: 'orders' }, 'path_prefix'],
    [{ ref: 'a/b', pathPrefix: '/orders/' }, 'path_prefix'],
    [{ ref: 'a/b', pathPrefix: '/a//b' }, 'path_prefix'],
    [{ ref: 'a/b', pathPrefix: '/a/..' }, 'path_prefix'],
    [{ ref: 'a/b', pathPrefix: '/{id}' }, 'path_prefix'],
    [{ ref: 'a/b', pathPrefix: '/orders\n' }, 'path_prefix'],
    [{ ref: 'a/b', allow: ['webhook'] }, 'unknown capability "webhook"'],
    [{ ref: 'a/b', allow: ['local-network'] }, 'needs'],
  ])('rejects %j', (entry, want) => {
    expect(() => validatePackEntry(entry as never)).toThrow(want)
  })

  it('accepts the edges mockly accepts', () => {
    validatePackEntry({ ref: 'a/b', portOffset: 65534, pathPrefix: '/api/v2.1~x_y-z', allow: ['snmp-traps', 'local-network', 'global-faults'] })
    validatePackEntry('a/b')
    validatePackEntry({ ref: 'a/b', allow: ['webhooks', 'webhooks'] }) // duplicates are fine, as in mockly
  })

  it('renders snake_case keys and leaves unset ones out', () => {
    expect(toPackSpec('a/b')).toEqual({ ref: 'a/b' })
    const spec = toPackSpec({ ref: "team/o'neil", portOffset: 100, pathPrefix: '/x', allow: ['webhooks'] })
    expect(yaml.load(yaml.dump([spec]))).toEqual([{ ref: "team/o'neil", path_prefix: '/x', port_offset: 100, allow: ['webhooks'] }])
  })
})
