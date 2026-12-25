# Mock Packs

A **mock pack** is a versioned bundle of Mockly config — an ordinary
`mockly.yaml` plus the files it needs — that is published to a registry and
pulled into other projects by reference, the way a Docker image or an npm
package is. The team that owns a service publishes its mocks once; every team
that depends on the service declares one line and gets the same mocks, pinned
by digest.

```yaml
# mockly.yaml
packs:
  - ref: mockly-registry.acme.internal/payments-team/payments-api:^2.3.0
```

```sh
mockly start        # resolves, downloads, verifies and merges the pack, then starts
```

- [Using packs](using-packs.md) — declare packs, `mockly fetch` / `mockly update`,
  `mockly.lock`, the cache, how packs merge into `mockly start`, conflicts,
  remaps and capabilities, `--frozen-lockfile`, CI.
- [Authoring packs](authoring-packs.md) — `mockly new`, `pack.yaml`,
  `mockly pack`, what a pack may contain, `mockly publish`, `mockly auth`.
- [Pack Registry](../registry/index.md) — run your own registry with
  `mockly registry serve`.

## How it fits together

| Piece | What it is |
|---|---|
| **Reference** | `host/namespace/name:tag` — names a pack and the registry it lives on. The host segment *is* the registry; there is no list of registries to configure. |
| **Registry** | An HTTP server (or any static file host) serving an `index.json` per pack and a `manifest.json`, `info.json` and `pack.tar.gz` per version. Run one with [`mockly registry serve`](../registry/index.md). |
| **`pack.tar.gz`** | The pack: its entrypoint config, the files it lists, and checksums. Built by `mockly pack`. |
| **`mockly.lock`** | Written next to `mockly.yaml`: the exact version and sha256 digests each declared pack resolved to, ending with an `end: true` line. Commit it. |
| **Cache** | Verified packs on the local machine, tarball and extracted files, keyed by digest. A pack that is locked and cached needs no network. |
| **Sandbox** | A pack is third-party content. It is loaded without your environment, it can't move or shadow your mocks, and its webhooks, SNMP traps and protocol-wide faults are off unless its `packs:` entry has `allow:`. |

## A two-minute tour

Everything below runs on one machine, against a registry on `localhost`
(plain HTTP is only used for loopback hosts; any other host is contacted over
HTTPS).

```sh
# 1. A registry, with a token that may publish to the "payments-team" namespace.
#    Every run makes a new token, so take yours from the output, not this page:
#      token:  mkr_0000…0000      (secret: what clients send)
#      sha256: f040e028…5713      (its hash: what the registry is configured with)
mockly registry token > token.txt
TOKEN=$(awk '/^token:/ {print $2}' token.txt)
SHA256=$(awk '/^sha256:/ {print $2}' token.txt)
rm token.txt
cat > registry.yaml <<EOF
listen: "127.0.0.1:5000"
storage: ./registry-data
tokens:
  - name: ci
    sha256: $SHA256
    publish: ["payments-team"]
EOF
mockly registry serve --config registry.yaml &

# 2. Scaffold, build and publish a pack. The scaffold is a working pack with
#    one mock, GET /hello; edit pack.yaml and mockly.yaml to make it yours.
mockly new ./payments-api
mockly pack ./payments-api -t localhost:5000/payments-team/payments-api:1.0.0
echo "$TOKEN" | mockly auth login localhost:5000 --token-stdin
mockly publish localhost:5000/payments-team/payments-api:1.0.0

# 3. Use it from another project
mkdir shop
cat > shop/mockly.yaml <<'EOF'
packs:
  - ref: localhost:5000/payments-team/payments-api:^1.0.0
EOF
cd shop
mockly fetch                              # optional: `mockly start` does this too
mockly start --frozen-lockfile &
sleep 1
curl http://localhost:8080/hello
#   hello from your new mock pack
```

The pack brings its own server settings (HTTP on port 8080, the management
API on 9091), so the project's `mockly.yaml` needs nothing but the `packs:`
entry. Stop both servers with `kill %1 %2` when you are done.

`mockly fetch` prints what each pack resolved to and writes `mockly.lock`:

```
  localhost:5000/payments-team/payments-api ^1.0.0 → 1.0.0  sha256-31a457c8d346affced8566acec2a04c6b67a678a9ec638a84384b87f201f639d
```

## Packs and presets

[Presets](../presets.md) are configs compiled into the Mockly binary; packs are
configs published to a registry. `mockly new <dir> --from-preset <name>` turns a
preset into a pack source directory you can edit and publish
(see [Authoring packs](authoring-packs.md#scaffold-a-pack-with-mockly-new)).

## Not yet available

The pack design ([#229](https://github.com/dever-labs/mockly/issues/229))
describes more than is implemented. These do **not** exist yet:

- `mockly search`, `mockly info` and `mockly show`. The registry does serve a
  search endpoint ([`GET /v1/search`](../registry/index.md#search)) and each
  version's `info.json`, which you can query with `curl`.
- A registry web UI. The registry is an HTTP API only.
- Inline single-mock references (`from: host/ns/name:tag#mock-id`). A reference
  with a `#fragment` is rejected in `packs:`.
- Interactive or browser login. `mockly auth login` takes a token or a
  credential helper.
- Pack signing. Integrity is by sha256 digest, pinned in `mockly.lock`.
- Deleting or replacing a published version (see
  [Versioning and immutability](authoring-packs.md#versioning-and-immutability)).
