<?php

declare(strict_types=1);

namespace Mockly\Testcontainers;

use Mockly\Testcontainers\Internal\ConfigRenderer;
use Mockly\Testcontainers\Model\ActiveScenariosResponse;
use Mockly\Testcontainers\Model\CallEntry;
use Mockly\Testcontainers\Model\CallSummary;
use Mockly\Testcontainers\Model\FaultConfig;
use Mockly\Testcontainers\Model\Mock;
use Mockly\Testcontainers\Model\MockRequest;
use Mockly\Testcontainers\Model\MockResponse;
use Mockly\Testcontainers\Model\MockResponsePatch;
use Mockly\Testcontainers\Model\Scenario;
use Mockly\Testcontainers\Model\ScenarioPatch;
use RuntimeException;
use Testcontainers\Container\GenericContainer;
use Testcontainers\Container\StartedGenericContainer;
use Testcontainers\Wait\WaitForHttp;

/**
 * Runs Mockly as a Docker container (`ghcr.io/dever-labs/mockly:latest`) and exposes
 * the same HTTP management API wrapper as {@see \Mockly\Driver\MocklyServer}.
 */
final class MocklyContainer
{
    public const DEFAULT_IMAGE = 'ghcr.io/dever-labs/mockly:latest';

    private const HTTP_PORT = 8090;
    private const API_PORT = 9091;
    private const CONTAINER_CONFIG_PATH = '/config/mockly.yaml';
    /** Where withLockFile() puts the project's mockly.lock, next to the config. */
    public const CONTAINER_LOCK_PATH = '/config/mockly.lock';
    /** Where withCacheDir() mounts the pack cache. */
    public const CONTAINER_CACHE_DIR = '/cache';

    private readonly GenericContainer $container;
    private ?StartedGenericContainer $started = null;
    private ?string $httpBase = null;
    private ?string $apiBase = null;
    private string $configYaml;
    /** @var list<string|PackEntry> */
    private array $packs = [];
    private ?string $lockFile = null;
    /** @var list<string> */
    private array $flags = [];

    public function __construct(string $image = self::DEFAULT_IMAGE)
    {
        $this->container = new GenericContainer($image);
        $this->container->withExposedPorts(self::HTTP_PORT, self::API_PORT);
        $this->configYaml = ConfigRenderer::render(self::HTTP_PORT, self::API_PORT, null);
    }

    /**
     * What var_dump()/print_r() show: everything but the Testcontainers request, whose
     * environment holds the registry tokens.
     *
     * @return array<string, mixed>
     */
    public function __debugInfo(): array
    {
        $vars = get_object_vars($this);
        unset($vars['container'], $vars['started']);

        return $vars + ['started' => $this->started !== null];
    }

    /** Overrides the rendered YAML config outright. */
    public function withInlineConfig(string $yaml): self
    {
        $this->configYaml = $yaml;

        return $this;
    }

    /** @param list<Scenario>|null $scenarios */
    public function withScenarios(?array $scenarios): self
    {
        $this->configYaml = ConfigRenderer::render(self::HTTP_PORT, self::API_PORT, $scenarios);

        return $this;
    }

    /**
     * Declares mock packs (references as in a `packs:` entry's `ref`), appended to the config —
     * the default one, withInlineConfig()'s or withScenarios()'s — as a top-level `packs:` block.
     * An inline config with a `packs:` block of its own can't be combined with this: list every
     * pack in one place. A pack's mocks are served on the ports the pack declares: expose them with withExposedPort().
     */
    public function withPacks(string ...$references): self
    {
        foreach ($references as $reference) {
            (new PackEntry($reference))->validate();
        }
        array_push($this->packs, ...$references);

        return $this;
    }

    /**
     * Declares mock packs with remaps or capabilities (a port offset, path prefix or allow list),
     * appended like withPacks(). A pack's ports move by its port offset, so expose the moved
     * port: a pack on 8080 with `portOffset: 100` is served on 8180 (withExposedPort(8180)).
     *
     * @throws \InvalidArgumentException for an entry mockly would refuse (see PackEntry::validate())
     */
    public function withPackEntries(PackEntry ...$entries): self
    {
        foreach ($entries as $entry) {
            $entry->validate();
        }
        array_push($this->packs, ...$entries);

        return $this;
    }

    /**
     * Copies the project's mockly.lock (a host path) to CONTAINER_LOCK_PATH so the versions it
     * pins are used. start() fails when the file does not exist.
     */
    public function withLockFile(string $hostPath): self
    {
        $this->lockFile = $hostPath;

        return $this;
    }

    /** Passes --frozen-lockfile to `mockly start`. */
    public function withFrozenLockfile(): self
    {
        $this->flags = array_values(array_unique([...$this->flags, '--frozen-lockfile']));

        return $this;
    }

    /** Passes --offline to `mockly start`: packs come from the lock and the pack cache only. */
    public function withOffline(): self
    {
        $this->flags = array_values(array_unique([...$this->flags, '--offline']));

        return $this;
    }

    /**
     * Passes --deny-yanked to `mockly start`: fail instead of warning when a pack version in use was yanked.
     * Can't be combined with withOffline() (it reads each pack's yank state from the registry).
     */
    public function withDenyYanked(): self
    {
        $this->flags = array_values(array_unique([...$this->flags, '--deny-yanked']));

        return $this;
    }

    /**
     * Sets a registry's bearer token as MOCKLY_REGISTRY_TOKEN_<HOST> in the container's
     * environment (see RegistryTokens::envVarName()).
     *
     * @throws \InvalidArgumentException for an invalid host (the message names the host only)
     */
    public function withRegistryToken(string $host, #[\SensitiveParameter] string $token): self
    {
        $this->container->withEnvironment([RegistryTokens::envVarName($host) => $token]);

        return $this;
    }

    /**
     * Bind-mounts a host directory as the pack cache (MOCKLY_CACHE_DIR), so packs are not
     * downloaded on every run. The container runs as UID 65532, which must be able to write to
     * it for downloads and --frozen-lockfile. A relative path is resolved against the working
     * directory.
     */
    public function withCacheDir(string $hostDir): self
    {
        $this->container
            ->withEnvironment(['MOCKLY_CACHE_DIR' => self::CONTAINER_CACHE_DIR])
            ->withMount(realpath($hostDir) ?: self::absolutePath($hostDir), self::CONTAINER_CACHE_DIR);

        return $this;
    }

    /** $path made absolute against the working directory (Docker needs an absolute bind source). */
    private static function absolutePath(string $path): string
    {
        if (str_starts_with($path, '/') || str_starts_with($path, '\\') || preg_match('~^[A-Za-z]:[\\\\/]~', $path) === 1) {
            return $path;
        }
        $cwd = getcwd();
        if ($cwd === false) {
            throw new RuntimeException("Can't resolve the relative cache dir {$path}: the working directory is unknown");
        }

        return rtrim($cwd, '/\\') . DIRECTORY_SEPARATOR . $path;
    }

    /**
     * Exposes another container port, e.g. one a pack's own server listens on — the port the
     * pack declares plus its entry's port offset (see getMappedPort()).
     */
    public function withExposedPort(int $port): self
    {
        $this->container->withExposedPorts($port);

        return $this;
    }

    /** The host port a container port is mapped to, once started. */
    public function getMappedPort(int $port): int
    {
        return $this->started?->getMappedPort($port)
            ?? throw new RuntimeException('MocklyContainer has not been started; call start() first.');
    }

    /**
     * @internal The config copied to the container: the configured YAML plus the packs: block.
     * @throws \InvalidArgumentException when withPacks() meets an inline config's own packs: block
     */
    public function renderedConfig(): string
    {
        return ConfigRenderer::appendPacks($this->configYaml, $this->packs);
    }

    /**
     * @internal
     * @return list<string>
     * @throws \InvalidArgumentException for flags mockly refuses together
     */
    public function startCommand(): array
    {
        if (in_array('--offline', $this->flags, true) && in_array('--deny-yanked', $this->flags, true)) {
            throw new \InvalidArgumentException(
                "withDenyYanked() can't be combined with withOffline(): --deny-yanked reads each pack's yank state from the registry"
            );
        }

        return ['start', '-c', self::CONTAINER_CONFIG_PATH, ...$this->flags];
    }

    public function start(): self
    {
        $command = $this->startCommand();
        $contents = [['content' => $this->renderedConfig(), 'target' => self::CONTAINER_CONFIG_PATH, 'mode' => 0o644]];
        if ($this->lockFile !== null) {
            if (!is_file($this->lockFile)) {
                throw new \InvalidArgumentException("lockFile {$this->lockFile} does not exist");
            }
            $contents[] = ['content' => (string) file_get_contents($this->lockFile), 'target' => self::CONTAINER_LOCK_PATH, 'mode' => 0o644];
        }
        $this->container
            ->withCopyContentToContainer($contents)
            ->withCommand($command)
            ->withWait((new WaitForHttp(self::API_PORT))->withPath('/api/protocols'));

        $this->started = $this->container->start();
        $this->httpBase = "http://{$this->started->getHost()}:{$this->started->getMappedPort(self::HTTP_PORT)}";
        $this->apiBase = "http://{$this->started->getHost()}:{$this->started->getMappedPort(self::API_PORT)}";

        return $this;
    }

    public function stop(): void
    {
        $this->started?->stop();
        $this->started = null;
        $this->httpBase = null;
        $this->apiBase = null;
    }

    public function getHttpBase(): string
    {
        return $this->httpBase ?? throw new RuntimeException('MocklyContainer has not been started; call start() first.');
    }

    public function getApiBase(): string
    {
        return $this->apiBase ?? throw new RuntimeException('MocklyContainer has not been started; call start() first.');
    }

    public function addMock(Mock $mock): void
    {
        $this->request('POST', '/api/mocks/http', self::mockToArray($mock), [200, 201]);
    }

    /** @return list<Mock> */
    public function listMocks(): array
    {
        return array_map(self::parseMock(...), $this->requestJson('GET', '/api/mocks/http', expected: [200]));
    }

    public function updateMock(string $mockId, Mock $mock): Mock
    {
        $path = '/api/mocks/http/' . rawurlencode($mockId);

        return self::parseMock($this->requestJson('PUT', $path, self::mockToArray($mock), [200]));
    }

    public function patchMock(string $mockId, MockResponsePatch $patch): Mock
    {
        $path = '/api/mocks/http/' . rawurlencode($mockId);

        return self::parseMock($this->requestJson('PATCH', $path, self::mockResponsePatchToArray($patch), [200]));
    }

    public function deleteMock(string $mockId): void
    {
        $this->request('DELETE', '/api/mocks/http/' . rawurlencode($mockId), expected: [200]);
    }

    /**
     * The local config's state, or with $pack (a mock pack's host/namespace/name) that pack's own state namespace.
     *
     * @return array<string, string>
     */
    public function getState(?string $pack = null): array
    {
        return $this->requestJson('GET', self::withQuery('/api/state', ['pack' => $pack]), expected: [200]);
    }

    /**
     * Writes keys to the local state, or with $pack to that pack's own state namespace.
     *
     * @param array<string, string> $kvMap
     * @return array<string, string>
     */
    public function setState(array $kvMap, ?string $pack = null): array
    {
        return $this->requestJson('POST', self::withQuery('/api/state', ['pack' => $pack]), $kvMap, [200]);
    }

    /** Deletes a key from the local state, or with $pack from that pack's own state namespace. */
    public function deleteState(string $key, ?string $pack = null): void
    {
        $this->request('DELETE', self::withQuery('/api/state/' . rawurlencode($key), ['pack' => $pack]), expected: [200]);
    }

    public function reset(): void
    {
        $this->request('POST', '/api/reset', expected: [200]);
    }

    /** Activates the local scenario with that ID, or with $pack (host/namespace/name) that pack's. */
    public function activateScenario(string $scenarioId, ?string $pack = null): void
    {
        $path = self::withQuery('/api/scenarios/' . rawurlencode($scenarioId) . '/activate', ['pack' => $pack]);
        $this->request('POST', $path, expected: [200]);
    }

    /** Deactivates the local scenario with that ID, or with $pack (host/namespace/name) that pack's. */
    public function deactivateScenario(string $scenarioId, ?string $pack = null): void
    {
        $path = self::withQuery('/api/scenarios/' . rawurlencode($scenarioId) . '/deactivate', ['pack' => $pack]);
        $this->request('POST', $path, expected: [200]);
    }

    /** @return list<Scenario> */
    public function listScenarios(): array
    {
        return array_map(self::parseScenario(...), $this->requestJson('GET', '/api/scenarios', expected: [200]));
    }

    public function createScenario(Scenario $scenario): Scenario
    {
        return self::parseScenario($this->requestJson('POST', '/api/scenarios', self::scenarioToArray($scenario), [201]));
    }

    /** The local scenario with that ID, or with $pack (host/namespace/name) that pack's. */
    public function getScenario(string $scenarioId, ?string $pack = null): Scenario
    {
        $path = self::withQuery('/api/scenarios/' . rawurlencode($scenarioId), ['pack' => $pack]);

        return self::parseScenario($this->requestJson('GET', $path, expected: [200]));
    }

    public function updateScenario(string $scenarioId, Scenario $scenario): Scenario
    {
        $path = '/api/scenarios/' . rawurlencode($scenarioId);

        return self::parseScenario($this->requestJson('PUT', $path, self::scenarioToArray($scenario), [200]));
    }

    public function deleteScenario(string $scenarioId): void
    {
        $this->request('DELETE', '/api/scenarios/' . rawurlencode($scenarioId), expected: [200]);
    }

    public function listActiveScenarios(): ActiveScenariosResponse
    {
        $data = $this->requestJson('GET', '/api/scenarios/active', expected: [200]);

        return new ActiveScenariosResponse(
            active: array_values($data['active'] ?? []),
            scenarios: array_map(self::parseScenario(...), $data['scenarios'] ?? []),
        );
    }

    public function setFault(FaultConfig $config): void
    {
        $this->request('POST', '/api/fault/http', self::faultConfigToArray($config), [200]);
    }

    public function clearFault(): void
    {
        $this->request('DELETE', '/api/fault', expected: [200, 204]);
    }

    /**
     * Recorded logs, optionally filtered by matched mock ID; with $pack (a mock
     * pack's host/namespace/name, sent as ?pack=) that pack's mock with that ID.
     *
     * @return list<CallEntry>
     */
    public function getLogs(?string $matchedId = null, ?string $pack = null): array
    {
        $path = self::withQuery('/api/logs', ['matched_id' => $matchedId, 'pack' => $pack]);

        return array_map(self::parseCallEntry(...), $this->requestJson('GET', $path, expected: [200]));
    }

    /** The number of recorded logs, filtered as getLogs() does. */
    public function getLogsCount(?string $matchedId = null, ?string $pack = null): int
    {
        $path = self::withQuery('/api/logs/count', ['matched_id' => $matchedId, 'pack' => $pack]);

        return (int) ($this->requestJson('GET', $path, expected: [200])['count'] ?? 0);
    }

    public function clearLogs(): void
    {
        $this->request('DELETE', '/api/logs', expected: [200]);
    }

    /** Recorded calls of the local mock with that ID, or with $pack (host/namespace/name) that pack's. */
    public function getCalls(string $mockId, ?string $pack = null): CallSummary
    {
        $path = self::withQuery('/api/calls/http/' . rawurlencode($mockId), ['pack' => $pack]);

        return self::parseCallSummary($this->requestJson('GET', $path, expected: [200]));
    }

    /** Clears the recorded calls of a mock, addressed as getCalls() does. */
    public function clearCalls(string $mockId, ?string $pack = null): void
    {
        $this->request('DELETE', self::withQuery('/api/calls/http/' . rawurlencode($mockId), ['pack' => $pack]), expected: [200]);
    }

    public function clearAllCalls(): void
    {
        $this->request('DELETE', '/api/calls/http', expected: [200]);
    }

    /** Waits on a mock addressed as getCalls() does. */
    public function waitForCalls(string $mockId, int $count = 1, int $timeoutSeconds = 10, ?string $pack = null): CallSummary
    {
        $path = self::withQuery('/api/calls/http/' . rawurlencode($mockId) . '/wait', ['pack' => $pack]);
        $body = ['count' => $count, 'timeout' => "{$timeoutSeconds}s"];

        try {
            $data = $this->requestJson('POST', $path, $body, [200]);
        } catch (RuntimeException $exc) {
            if (str_contains($exc->getMessage(), '408')) {
                throw new RuntimeException(
                    "waitForCalls: timeout waiting for {$count} call(s) on '{$mockId}'",
                    previous: $exc,
                );
            }
            throw $exc;
        }

        return self::parseCallSummary($data);
    }

    /** @param array<string, ?string> $params appended when non-empty, URL-encoded */
    private static function withQuery(string $path, array $params): string
    {
        $parts = [];
        foreach ($params as $name => $value) {
            if ($value !== null && $value !== '') {
                $parts[] = $name . '=' . rawurlencode($value);
            }
        }

        return $parts === [] ? $path : $path . '?' . implode('&', $parts);
    }

    /**
     * @param array<string, mixed>|list<mixed>|null $body
     * @param list<int> $expected
     * @return array<string, mixed>|list<mixed>
     */
    private function requestJson(string $method, string $path, array|null $body = null, array $expected = [200]): array
    {
        $raw = $this->request($method, $path, $body, $expected);

        return $raw === '' ? [] : json_decode($raw, true, flags: JSON_THROW_ON_ERROR);
    }

    /**
     * @param array<string, mixed>|list<mixed>|null $body
     * @param list<int> $expected
     */
    private function request(string $method, string $path, array|null $body = null, array $expected = [200]): string
    {
        $url = "{$this->getApiBase()}{$path}";
        $ch = curl_init($url);
        $options = [
            CURLOPT_CUSTOMREQUEST => $method,
            CURLOPT_RETURNTRANSFER => true,
        ];

        if ($body !== null) {
            $options[CURLOPT_POSTFIELDS] = json_encode($body, JSON_THROW_ON_ERROR);
            $options[CURLOPT_HTTPHEADER] = ['Content-Type: application/json'];
        }

        curl_setopt_array($ch, $options);
        $response = curl_exec($ch);
        $status = (int) curl_getinfo($ch, CURLINFO_HTTP_CODE);
        $curlError = curl_error($ch);
        curl_close($ch);

        if ($response === false) {
            throw new RuntimeException("Request failed for {$method} {$path}: {$curlError}");
        }

        if (!in_array($status, $expected, true)) {
            throw new RuntimeException("HTTP {$status} for {$method} {$path}: {$response}");
        }

        return $response;
    }

    /** @return array<string, mixed> */
    private static function mockToArray(Mock $mock): array
    {
        $request = ['method' => $mock->request->method, 'path' => $mock->request->path];
        if (!empty($mock->request->headers)) {
            $request['headers'] = $mock->request->headers;
        }

        return ['id' => $mock->id, 'request' => $request, 'response' => self::mockResponseToArray($mock->response)];
    }

    /** @return array<string, mixed> */
    private static function mockResponseToArray(MockResponse $response): array
    {
        $body = ['status' => $response->status];
        if ($response->body !== '') {
            $body['body'] = $response->body;
        }
        if (!empty($response->headers)) {
            $body['headers'] = $response->headers;
        }
        if ($response->delay !== null) {
            $body['delay'] = $response->delay;
        }

        return $body;
    }

    /** @return array<string, mixed> */
    private static function mockResponsePatchToArray(MockResponsePatch $patch): array
    {
        $body = [];
        if ($patch->status !== null) {
            $body['status'] = $patch->status;
        }
        if ($patch->body !== null) {
            $body['body'] = $patch->body;
        }
        if ($patch->headers !== null) {
            $body['headers'] = $patch->headers;
        }
        if ($patch->delay !== null) {
            $body['delay'] = $patch->delay;
        }

        return $body;
    }

    /** @return array<string, mixed> */
    private static function scenarioToArray(Scenario $scenario): array
    {
        $body = [
            'id' => $scenario->id,
            'name' => $scenario->name,
            'patches' => array_map(self::scenarioPatchToArray(...), $scenario->patches),
        ];
        if ($scenario->description !== null) {
            $body['description'] = $scenario->description;
        }

        return $body;
    }

    /** @return array<string, mixed> */
    private static function scenarioPatchToArray(ScenarioPatch $patch): array
    {
        $body = ['mock_id' => $patch->mockId];
        if ($patch->status !== null) {
            $body['status'] = $patch->status;
        }
        if ($patch->body !== null) {
            $body['body'] = $patch->body;
        }
        if ($patch->headers !== null) {
            $body['headers'] = $patch->headers;
        }
        if ($patch->delay !== null) {
            $body['delay'] = $patch->delay;
        }
        if ($patch->disabled !== null) {
            $body['disabled'] = $patch->disabled;
        }

        return $body;
    }

    /** @return array<string, mixed> */
    private static function faultConfigToArray(FaultConfig $config): array
    {
        $body = ['enabled' => $config->enabled];
        if ($config->delay !== null) {
            $body['delay'] = $config->delay;
        }
        if ($config->status !== null) {
            $body['status'] = $config->status;
        }
        if ($config->errorRate !== null) {
            $body['error_rate'] = $config->errorRate;
        }

        return $body;
    }

    /** @param array<string, mixed> $data */
    private static function parseMock(array $data): Mock
    {
        $request = $data['request'] ?? [];
        $response = $data['response'] ?? [];

        return new Mock(
            id: $data['id'] ?? '',
            request: new MockRequest(
                method: $request['method'] ?? '',
                path: $request['path'] ?? '',
                headers: $request['headers'] ?? [],
            ),
            response: new MockResponse(
                status: $response['status'] ?? 0,
                body: $response['body'] ?? '',
                headers: $response['headers'] ?? [],
                delay: $response['delay'] ?? null,
            ),
        );
    }

    /** @param array<string, mixed> $data */
    private static function parseScenario(array $data): Scenario
    {
        return new Scenario(
            id: $data['id'] ?? '',
            name: $data['name'] ?? '',
            patches: array_map(self::parseScenarioPatch(...), $data['patches'] ?? []),
            description: $data['description'] ?? null,
        );
    }

    /** @param array<string, mixed> $data */
    private static function parseScenarioPatch(array $data): ScenarioPatch
    {
        return new ScenarioPatch(
            mockId: $data['mock_id'] ?? '',
            status: $data['status'] ?? null,
            body: $data['body'] ?? null,
            headers: $data['headers'] ?? null,
            delay: $data['delay'] ?? null,
            disabled: $data['disabled'] ?? null,
        );
    }

    /** @param array<string, mixed> $data */
    private static function parseCallSummary(array $data): CallSummary
    {
        return new CallSummary(
            mockId: $data['mock_id'] ?? '',
            count: $data['count'] ?? 0,
            calls: array_map(self::parseCallEntry(...), $data['calls'] ?? []),
        );
    }

    /** @param array<string, mixed> $data */
    private static function parseCallEntry(array $data): CallEntry
    {
        return new CallEntry(
            id: $data['id'] ?? '',
            timestamp: $data['timestamp'] ?? '',
            protocol: $data['protocol'] ?? '',
            path: $data['path'] ?? '',
            durationMs: $data['duration_ms'] ?? 0,
            method: $data['method'] ?? null,
            status: $data['status'] ?? null,
            headers: $data['headers'] ?? [],
            body: $data['body'] ?? null,
            matchedId: $data['matched_id'] ?? null,
            pathParams: $data['path_params'] ?? [],
            matchedSource: $data['matched_source'] ?? null,
        );
    }
}
