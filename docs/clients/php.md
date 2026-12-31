# Mockly — PHP Client

The PHP client starts, controls, and stops a Mockly process from your PHPUnit tests.

## Install

```sh
composer require --dev dever-labs/mockly-driver
```

## Quickstart

```php
use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\{Mock, MockRequest, MockResponse};

$server = MocklyServer::ensure();

$server->addMock(new Mock(
    id: 'get-user',
    request: new MockRequest(method: 'GET', path: '/users/1'),
    response: new MockResponse(
        status: 200,
        body: '{"id":1,"name":"Alice"}',
        headers: ['Content-Type' => 'application/json'],
    ),
));

// Point your service under test at $server->httpBase
// e.g. "http://127.0.0.1:45678"

$server->stop();
```

## Factory methods

| Method | Description |
|---|---|
| `MocklyServer::ensure(?array $scenarios = null, ?string $version = null, ?string $baseUrl = null, ?string $binDir = null)` | Downloads the binary if not present, then starts the server. **Recommended for most cases.** |
| `MocklyServer::create(?array $scenarios = null)` | Starts using an already-installed binary. Throws `RuntimeException` if binary is not found. |

Both retry up to 3 times on ephemeral port conflicts.

## Configuration

```php
use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\{Scenario, ScenarioPatch};

$server = MocklyServer::ensure(scenarios: [
    new Scenario(
        id: 'payment-fail',
        name: 'Payment Failure',
        patches: [
            new ScenarioPatch(mockId: 'charge', status: 503, body: '{"error":"unavailable"}'),
        ],
    ),
]);
```

### Starting with mock packs

`create()` and `ensure()` take named pack arguments that merge
[mock packs](../packs/using-packs.md) into the server at startup:

```php
$server = MocklyServer::create(
    packs: ['mockly-registry.acme.internal/payments-team/payments-api:^2.3.0'],
    lockFile: __DIR__ . '/mockly.lock',   // the project's committed lock
    // updateLock: true,                  // write a changed lock back to lockFile
    frozenLockfile: getenv('CI') !== false,
    registryTokens: ['mockly-registry.acme.internal' => getenv('ACME_REGISTRY_TOKEN')],
);
```

| Argument | Description |
|---|---|
| `packs` | Pack references (the `ref` of a `packs:` entry), or `PackEntry` objects with [remaps](../packs/using-packs.md#remaps-path_prefix-and-port_offset) and [capabilities](../packs/using-packs.md#capabilities-allow) (`new PackEntry($ref, portOffset: 100, pathPrefix: '/orders', allow: [PackEntry::WEBHOOKS])`), written to the generated config's `packs:` list. Entries are checked with mockly's own rules (`portOffset` 0–65534, a `pathPrefix` such as `/orders`, known `allow` names) before anything starts. |
| `lockFile` | The project's `mockly.lock`. Copied next to the generated config before start, so the versions it pins are used. Starting fails when it does not exist, unless `updateLock` is set (the write-back then creates it). |
| `updateLock` | After a successful start, write the lock Mockly ended up with back to `lockFile` if it changed. Default `false`, so tests never rewrite a committed lock on their own; turn it on (or run `mockly fetch`) to pin new packs. |
| `frozenLockfile` | `mockly start --frozen-lockfile`: fail unless the lock pins exactly the declared packs, and verify every pack against it. |
| `offline` | `mockly start --offline`: take packs from the lock and the local cache only. |
| `denyYanked` | `mockly start --deny-yanked`: fail instead of warning when a pack version in use was [yanked](../packs/using-packs.md#yanked-and-deprecated-packs). Needs the network: combined with offline, starting fails before mockly runs. |
| `startupTimeoutMs` | How long start waits for the management API (default 10000; must be positive). |
| `registryTokens` | Registry host (`host[:port]`) → token, set as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only (`RegistryTokens::envVarName($host)` gives the name). |

A pack that needs a port of its own and may fire its webhooks:

```php
use Mockly\Driver\PackEntry;

$ref = 'mockly-registry.acme.internal/orders-team/orders-api:^1.4.0';
$server = MocklyServer::create(packs: [
    new PackEntry($ref, portOffset: 100, pathPrefix: '/orders', // the pack's HTTP port 8080 becomes 8180
        allow: [PackEntry::WEBHOOKS, PackEntry::LOCAL_NETWORK]),
]);
$calls = $server->getCalls('create-order', PackEntry::packId($ref));
```

`PackEntry::packId($ref)` returns the `host/namespace/name` id the `$pack`
arguments take, reading the reference as mockly does: a reference without a
host resolves against `MOCKLY_DEFAULT_REGISTRY_HOST`, else
`mockly-packs.dever.dk` (`PackEntry::packId($ref, $defaultHost)` names it
explicitly).

The pack cache is the usual one (`MOCKLY_CACHE_DIR`, or the user cache
directory), shared with the `mockly` CLI. A pack's mocks are served on the
ports the pack declares, plus its `portOffset` — an HTTP pack on its own port is reachable at
`http://127.0.0.1:<that port>`, not at `$server->httpBase`.

## API reference

### Mocks

```php
use Mockly\Driver\Model\{Mock, MockRequest, MockResponse, MockResponsePatch};

// Add a mock
$server->addMock(new Mock(
    id: 'get-orders',
    request: new MockRequest(
        method: 'GET',
        path: '/orders',
        headers: ['Authorization' => '******'],
    ),
    response: new MockResponse(
        status: 200,
        body: '[{"id":1}]',
        headers: ['Content-Type' => 'application/json'],
        delay: '100ms',
    ),
));

// Inspect the currently registered mocks
$mocks = $server->listMocks();

// Replace a mock definition
$updated = $server->updateMock('get-orders', new Mock(
    id: 'get-orders',
    request: new MockRequest(method: 'GET', path: '/orders'),
    response: new MockResponse(
        status: 200,
        body: '[{"id":1},{"id":2}]',
        headers: ['Content-Type' => 'application/json'],
    ),
));

// Patch only the response fields you want to change
$patched = $server->patchMock('get-orders', new MockResponsePatch(
    status: 201,
    body: '[]',
    headers: ['X-Mock-Version' => 'v2'],
    delay: '250ms',
));

// Remove a mock
$server->deleteMock('get-orders');
```

### Scenarios

```php
use Mockly\Driver\Model\{Scenario, ScenarioPatch};

$createdScenario = $server->createScenario(new Scenario(
    id: 'slow-checkout',
    name: 'Slow checkout',
    description: 'Used for retry-path tests',
    patches: [
        new ScenarioPatch(mockId: 'charge', status: 503, delay: '750ms'),
    ],
));

$scenarios = $server->listScenarios();
$loadedScenario = $server->getScenario('slow-checkout');

$updatedScenario = $server->updateScenario('slow-checkout', new Scenario(
    id: $loadedScenario->id,
    name: 'Slow checkout v2',
    patches: $loadedScenario->patches,
    description: $loadedScenario->description,
));

// Activate a scenario before exercising your service
$server->activateScenario('slow-checkout');
$activeScenarios = $server->listActiveScenarios();
print_r($activeScenarios->active);

// Deactivate or delete it when you're done
$server->deactivateScenario('slow-checkout');
$server->deleteScenario('slow-checkout');
```

### Call verification

```php
$summary = $server->waitForCalls('get-orders', count: 2, timeoutSeconds: 5);
assert($summary->count === 2);

$latestCalls = $server->getCalls('get-orders');
echo $latestCalls->calls[0]->path;

$server->clearCalls('get-orders');
$server->clearAllCalls();
```

### State

```php
$state = $server->getState();
echo $state['order-status'] ?? null;

$updatedState = $server->setState([
    'order-status' => 'pending',
    'retry-count' => '1',
]);
echo $updatedState['retry-count'];

$server->deleteState('retry-count');
```

#### Mocks from a pack

A mock from a [mock pack](../packs/using-packs.md) is addressed by its id together with the pack's `host/namespace/name` (without a version), which the client sends as the [management API](../reference/management-api.md#call-verification-http)'s `?pack=`. Leave the pack out and the call addresses the local config's mock, as before; log entries carry `matched_source`, the pack the matched mock came from.

```php
$pack = 'registry.example.com/acme/payments';
$summary = $server->getCalls('get-orders', $pack);
$server->waitForCalls('get-orders', pack: $pack);
$server->clearCalls('get-orders', $pack);
$logs = $server->getLogs('get-orders', $pack); // $logs[0]->matchedSource
```

The trailing `?string $pack = null` is on `getCalls`, `clearCalls`, `waitForCalls`, `getLogs` and `getLogsCount`, in both `mockly-driver` and `mockly-testcontainers`.

#### Scenarios and state from a pack

`getScenario`, `activateScenario` and `deactivateScenario` take the same trailing `?string $pack = null` — a pack's scenario is read-only, but it can be activated and deactivated — and so do `getState`, `setState` and `deleteState`, which then address that pack's own state namespace (it shares nothing with the local state or another pack's), in both packages:

```php
$server->activateScenario('payments-down', $pack);
$server->setState(['balance' => '0'], $pack);
$state = $server->getState($pack);
$server->deactivateScenario('payments-down', $pack);
```

### Logs

```php
$allLogs = $server->getLogs();
$matchedLogs = $server->getLogs('get-orders');

echo $server->getLogsCount();
echo $server->getLogsCount('get-orders');
echo $allLogs[0]?->path;
echo $matchedLogs[0]?->matchedId;

$server->clearLogs();
```

### Fault injection

```php
use Mockly\Driver\Model\FaultConfig;

// Add latency and override status codes on all requests
$server->setFault(new FaultConfig(
    enabled: true,
    delay: '500ms',
    status: 503,
    errorRate: 0.5, // 50% of requests
));

// Remove the fault
$server->clearFault();
```

### Reset and stop

```php
// Reset all dynamic mocks, active scenarios, and faults; keeps startup config
$server->reset();

// Kill the process
$server->stop();
```

## Integration with PHPUnit

### Shared server across a test class

```php
use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\{Mock, MockRequest, MockResponse};
use PHPUnit\Framework\TestCase;

final class PaymentTest extends TestCase
{
    private static MocklyServer $mockly;

    public static function setUpBeforeClass(): void
    {
        self::$mockly = MocklyServer::ensure();
    }

    public static function tearDownAfterClass(): void
    {
        self::$mockly->stop();
    }

    protected function tearDown(): void
    {
        self::$mockly->reset(); // clean state between tests
    }

    public function testReturnsUser(): void
    {
        self::$mockly->addMock(new Mock(
            id: 'get-user',
            request: new MockRequest(method: 'GET', path: '/users/1'),
            response: new MockResponse(status: 200, body: '{"id":1,"name":"Alice"}'),
        ));
        // ... call your service at self::$mockly->httpBase ...
    }

    public function testHandles503ViaScenario(): void
    {
        self::$mockly->addMock(new Mock(
            id: 'charge',
            request: new MockRequest(method: 'POST', path: '/charge'),
            response: new MockResponse(status: 200, body: '{"ok":true}'),
        ));
        self::$mockly->activateScenario('payment-fail');
        // ... assert your service handles 503 gracefully ...
    }
}
```

### Per-test server

```php
protected function setUp(): void
{
    $this->isolatedMockly = MocklyServer::ensure();
}

protected function tearDown(): void
{
    $this->isolatedMockly->stop();
}
```

## Server properties

| Property | Description |
|---|---|
| `$server->httpBase` | Base URL of the mock HTTP server, e.g. `http://127.0.0.1:45123` |
| `$server->apiBase` | Base URL of the management API, e.g. `http://127.0.0.1:45124` |
| `$server->httpPort` | Numeric HTTP port |
| `$server->apiPort` | Numeric API port |

## Testcontainers

Mockly also ships a Docker-backed PHP testcontainers module: `dever-labs/mockly-testcontainers`.

Use it instead of the driver when you want Docker-managed lifecycle, no local binary download, and the same container image in local tests and CI.

### Install

```sh
composer require --dev dever-labs/mockly-testcontainers
```

### Example

```php
use Mockly\Testcontainers\MocklyContainer;
use Mockly\Testcontainers\Model\{Mock, MockRequest, MockResponse};

$container = (new MocklyContainer())->start();

$container->addMock(new Mock(
    id: 'get-user',
    request: new MockRequest(method: 'GET', path: '/users/1'),
    response: new MockResponse(status: 200, body: '{"id":1}'),
));

$body = file_get_contents($container->getHttpBase() . '/users/1');
assert($body === '{"id":1}');

$container->stop();
```

### Key API

- `MocklyContainer::withInlineConfig(string $yaml)`
- Mock packs: `withPacks(...$refs)` (appended to the config as `packs:`),
  `withPackEntries(...$entries)` (`Mockly\Testcontainers\PackEntry` with a port
  offset, path prefix and allow list), `PackEntry::packId($ref)` (the id the
  `$pack` arguments take; a host-less ref resolves against
  `mockly-packs.dever.dk`, since the container does not see your
  `MOCKLY_DEFAULT_REGISTRY_HOST`),
  `withLockFile($path)` (copied to `/config/mockly.lock`), `withFrozenLockfile()`,
  `withOffline()`, `withDenyYanked()`, `withRegistryToken($host, $token)` (container environment),
  `withCacheDir($path)` (bind-mounted as `MOCKLY_CACHE_DIR`; writable by UID
  65532 for downloads and `--frozen-lockfile`) and `withExposedPort($port)` /
  `getMappedPort($port)` for ports a pack's own servers listen on — the
  pack's port plus its `portOffset`
- `getHttpBase()` / `getApiBase()`
- `addMock()`, `deleteMock()`, `reset()`
- `activateScenario()`, `deactivateScenario()`
- `setFault()`, `clearFault()`

### Requirements

- PHP 8.1+
- Docker

See `clients/php-testcontainers/README.md` for the full module reference.
