<?php

declare(strict_types=1);

namespace Mockly\Driver;

use Mockly\Driver\Model\ActiveScenariosResponse;
use Mockly\Driver\Model\CallEntry;
use Mockly\Driver\Model\CallSummary;
use Mockly\Driver\Internal\ConfigWriter;
use Mockly\Driver\Model\FaultConfig;
use Mockly\Driver\Model\Mock;
use Mockly\Driver\Model\MockRequest;
use Mockly\Driver\Model\MockResponse;
use Mockly\Driver\Model\MockResponsePatch;
use Mockly\Driver\Model\Scenario;
use Mockly\Driver\Model\ScenarioPatch;
use RuntimeException;

/** A running Mockly process with helpers for managing HTTP mocks. */
final class MocklyServer
{
    /** How long start() waits for the API to answer by default. */
    public const DEFAULT_STARTUP_TIMEOUT_MS = 10000;

    public readonly int $httpPort;
    public readonly int $apiPort;
    public readonly string $httpBase;
    public readonly string $apiBase;

    /** @var resource */
    private $process;
    private readonly string $configPath;
    /** The temporary directory start() wrote the config to, removed on stop(). */
    private ?string $configDir = null;

    /** @param resource $process */
    private function __construct($process, int $httpPort, int $apiPort, string $configPath)
    {
        $this->process = $process;
        $this->configPath = $configPath;
        $this->httpPort = $httpPort;
        $this->apiPort = $apiPort;
        $this->httpBase = "http://127.0.0.1:{$httpPort}";
        $this->apiBase = "http://127.0.0.1:{$apiPort}";
    }

    /**
     * Starts Mockly using an already-installed binary.
     *
     * $packs are mock pack references (the `ref` of a `packs:` entry) or PackEntry objects
     * (with a port offset, path prefix or allow list) written to the generated config, and
     * checked with mockly's own rules first. $lockFile is the project's mockly.lock: copied next to that config
     * before start when it exists, and written back afterwards — only if it changed — when
     * $updateLock is true. $frozenLockfile, $offline and $denyYanked pass --frozen-lockfile /
     * --offline / --deny-yanked.
     * $denyYanked can't be combined with $offline (it reads each pack's yank state from the
     * registry). $registryTokens maps a registry host to a token, set as MOCKLY_REGISTRY_TOKEN_<HOST>
     * in the mockly process's environment only. $startupTimeoutMs bounds the wait for the API to
     * answer and must be positive.
     *
     * A $lockFile that does not exist is an error unless $updateLock is set (the lock is then
     * created by the write-back), and $updateLock needs a $lockFile.
     *
     * @param list<Scenario>|null $scenarios
     * @param list<string|PackEntry>|null $packs
     * @param array<string, string> $registryTokens
     * @throws RuntimeException if the binary cannot be found
     */
    public static function create(
        ?array $scenarios = null,
        ?array $packs = null,
        ?string $lockFile = null,
        bool $updateLock = false,
        bool $frozenLockfile = false,
        bool $offline = false,
        #[\SensitiveParameter] array $registryTokens = [],
        bool $denyYanked = false,
        int $startupTimeoutMs = self::DEFAULT_STARTUP_TIMEOUT_MS,
    ): self {
        self::checkPackOptions($offline, $denyYanked, $lockFile, $updateLock, $startupTimeoutMs, $packs ?? []);
        RegistryTokens::toEnv($registryTokens); // fail fast on an invalid host
        $binary = Installer::getBinaryPath();
        if ($binary === null) {
            throw new RuntimeException(
                'mockly binary not found. Call Installer::install() or set MOCKLY_BINARY_PATH.'
            );
        }

        return self::start($binary, $scenarios, packs: $packs ?? [], lockFile: $lockFile, updateLock: $updateLock,
            frozenLockfile: $frozenLockfile, offline: $offline, registryTokens: $registryTokens, denyYanked: $denyYanked,
            startupTimeoutMs: $startupTimeoutMs);
    }

    /**
     * Installs the binary if necessary, then starts Mockly. Recommended for most cases.
     *
     * The pack arguments are those of create().
     *
     * @param list<Scenario>|null $scenarios
     * @param list<string|PackEntry>|null $packs
     * @param array<string, string> $registryTokens
     */
    public static function ensure(
        ?array $scenarios = null,
        ?string $version = null,
        ?string $baseUrl = null,
        ?string $binDir = null,
        ?array $packs = null,
        ?string $lockFile = null,
        bool $updateLock = false,
        bool $frozenLockfile = false,
        bool $offline = false,
        #[\SensitiveParameter] array $registryTokens = [],
        bool $denyYanked = false,
        int $startupTimeoutMs = self::DEFAULT_STARTUP_TIMEOUT_MS,
    ): self {
        self::checkPackOptions($offline, $denyYanked, $lockFile, $updateLock, $startupTimeoutMs, $packs ?? []);
        RegistryTokens::toEnv($registryTokens); // fail fast on an invalid host
        Installer::install(version: $version, baseUrl: $baseUrl, binDir: $binDir);

        return self::create($scenarios, $packs, $lockFile, $updateLock, $frozenLockfile, $offline, $registryTokens,
            $denyYanked, $startupTimeoutMs);
    }

    /**
     * Starts $binary (tests use a fake mockly). The other arguments are those of create().
     *
     * @internal Use create() or ensure().
     * @param list<Scenario>|null $scenarios
     * @param list<string|PackEntry> $packs
     * @param array<string, string> $registryTokens registry host to token
     */
    public static function start(
        string $binary,
        ?array $scenarios,
        int $attempts = 3,
        array $packs = [],
        ?string $lockFile = null,
        bool $updateLock = false,
        bool $frozenLockfile = false,
        bool $offline = false,
        #[\SensitiveParameter] array $registryTokens = [],
        bool $denyYanked = false,
        int $startupTimeoutMs = self::DEFAULT_STARTUP_TIMEOUT_MS,
    ): self {
        self::checkPackOptions($offline, $denyYanked, $lockFile, $updateLock, $startupTimeoutMs, $packs ?? []);
        $tokens = RegistryTokens::toEnv($registryTokens);
        $lastError = null;
        $lastStderr = '';
        $env = $tokens === [] ? null : array_merge(getenv(), $tokens);

        for ($i = 0; $i < $attempts; $i++) {
            $httpPort = self::getFreePort();
            $apiPort = self::getFreePort();
            $configPath = ConfigWriter::writeToTempDir($httpPort, $apiPort, $scenarios, $packs);
            $configDir = dirname($configPath);
            $lockPath = $configDir . DIRECTORY_SEPARATOR . 'mockly.lock';
            if ($lockFile !== null && is_file($lockFile) && !@copy($lockFile, $lockPath)) {
                ConfigWriter::removeDir($configDir);
                throw new RuntimeException("Failed to copy {$lockFile}");
            }

            // Output goes to files, not pipes: mockly logs request-time errors to stderr, and a
            // write to a pipe nobody reads blocks it once full, or kills it (SIGPIPE) once the
            // read end is closed. stderr is read back if the start fails.
            $stderrPath = $configDir . DIRECTORY_SEPARATOR . 'mockly.stderr';
            $descriptors = [
                0 => ['pipe', 'r'],
                1 => ['file', PHP_OS_FAMILY === 'Windows' ? 'NUL' : '/dev/null', 'w'],
                2 => ['file', $stderrPath, 'w'],
            ];

            $command = [$binary, 'start', '--config', $configPath, '--api-port', (string) $apiPort];
            if ($frozenLockfile) {
                $command[] = '--frozen-lockfile';
            }
            if ($offline) {
                $command[] = '--offline';
            }
            if ($denyYanked) {
                $command[] = '--deny-yanked';
            }
            $process = proc_open($command, $descriptors, $pipes, null, $env);

            if (!is_resource($process)) {
                ConfigWriter::removeDir($configDir);
                throw new RuntimeException("Failed to start mockly binary at {$binary}");
            }
            fclose($pipes[0]);

            $server = new self($process, $httpPort, $apiPort, $configPath);
            $server->configDir = $configDir;

            try {
                $server->waitReady($startupTimeoutMs);
            } catch (RuntimeException $exc) {
                $status = proc_get_status($process);
                $stderr = (string) @file_get_contents($stderrPath);

                if (!$status['running'] && ConfigWriter::isPortConflict($stderr)) {
                    $lastError = $exc;
                    $lastStderr = trim($stderr);
                    proc_close($process);
                    ConfigWriter::removeDir($configDir);
                    continue;
                }

                proc_terminate($process);
                proc_close($process);
                ConfigWriter::removeDir($configDir);
                if (!$status['running']) {
                    throw new RuntimeException(
                        "mockly exited before it was ready:\n" . trim($stderr),
                        previous: $exc,
                    );
                }
                throw $exc;
            }

            // Outside the startup try: a failed write-back is its own error, and stop()
            // has already closed the process the startup handler would inspect.
            if ($updateLock && $lockFile !== null) {
                try {
                    ConfigWriter::copyBackLock($lockPath, $lockFile);
                } catch (RuntimeException $e) {
                    $server->stop();
                    throw $e;
                }
            }

            return $server;
        }

        throw new RuntimeException(
            "Failed to start mockly after {$attempts} attempts (port conflict):\n{$lastStderr}",
            previous: $lastError,
        );
    }

    /** @throws \InvalidArgumentException for options mockly refuses together, or that can't work */
    private static function checkPackOptions(
        bool $offline,
        bool $denyYanked,
        ?string $lockFile,
        bool $updateLock,
        int $startupTimeoutMs,
        array $packs = [],
    ): void {
        foreach ($packs as $pack) {
            PackEntry::of($pack)->validate();
        }
        if ($offline && $denyYanked) {
            throw new \InvalidArgumentException(
                "denyYanked can't be combined with offline: --deny-yanked reads each pack's yank state from the registry"
            );
        }
        if ($startupTimeoutMs <= 0) {
            throw new \InvalidArgumentException("startupTimeoutMs must be positive, got {$startupTimeoutMs}");
        }
        if ($updateLock && $lockFile === null) {
            throw new \InvalidArgumentException('updateLock needs a lockFile to write the lock back to');
        }
        if ($lockFile !== null && !$updateLock && !file_exists($lockFile)) {
            throw new \InvalidArgumentException("lockFile {$lockFile} does not exist");
        }
    }

    private static function getFreePort(): int
    {
        $socket = stream_socket_server('tcp://127.0.0.1:0', $errno, $errstr);
        if ($socket === false) {
            throw new RuntimeException("Failed to allocate a free port: {$errstr}");
        }
        $name = stream_socket_get_name($socket, false);
        fclose($socket);

        return (int) substr($name, strrpos($name, ':') + 1);
    }

    private function waitReady(int $maxMs): void
    {
        $deadline = microtime(true) + $maxMs / 1000;
        while (microtime(true) < $deadline) {
            if (is_resource($this->process) && !proc_get_status($this->process)['running']) {
                throw new RuntimeException('mockly exited before it was ready');
            }
            $ch = curl_init("{$this->apiBase}/api/protocols");
            curl_setopt_array($ch, [
                CURLOPT_RETURNTRANSFER => true,
                CURLOPT_TIMEOUT_MS => 1000,
                CURLOPT_NOBODY => true,
            ]);
            curl_exec($ch);
            $ok = curl_errno($ch) === 0;
            curl_close($ch);
            if ($ok) {
                return;
            }
            usleep(50_000);
        }

        throw new RuntimeException("Mockly did not become ready within {$maxMs}ms (api={$this->apiBase})");
    }

    /** Kills the Mockly process and cleans up the config directory. */
    public function stop(): void
    {
        if (is_resource($this->process)) {
            $status = proc_get_status($this->process);
            if ($status['running']) {
                proc_terminate($this->process);
                proc_close($this->process);
            } else {
                proc_close($this->process);
            }
        }
        if ($this->configDir !== null) {
            ConfigWriter::removeDir($this->configDir);
        } else {
            @unlink($this->configPath);
        }
    }

    public function addMock(Mock $mock): void
    {
        $this->request('POST', '/api/mocks/http', self::mockToArray($mock), [200, 201]);
    }

    /** @return list<Mock> */
    public function listMocks(): array
    {
        $data = $this->requestJson('GET', '/api/mocks/http', expected: [200]);

        return array_map(self::parseMock(...), $data);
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

    public function clearLogs(): void
    {
        $this->request('DELETE', '/api/logs', expected: [200]);
    }

    /** The number of recorded logs, filtered as getLogs() does. */
    public function getLogsCount(?string $matchedId = null, ?string $pack = null): int
    {
        $path = self::withQuery('/api/logs/count', ['matched_id' => $matchedId, 'pack' => $pack]);
        $data = $this->requestJson('GET', $path, expected: [200]);

        return (int) ($data['count'] ?? 0);
    }

    /** @return list<Scenario> */
    public function listScenarios(): array
    {
        return array_map(self::parseScenario(...), $this->requestJson('GET', '/api/scenarios', expected: [200]));
    }

    public function createScenario(Scenario $scenario): Scenario
    {
        $data = $this->requestJson('POST', '/api/scenarios', self::scenarioToArray($scenario), [201]);

        return self::parseScenario($data);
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

    public function setFault(FaultConfig $config): void
    {
        $this->request('POST', '/api/fault/http', self::faultConfigToArray($config), [200]);
    }

    public function clearFault(): void
    {
        $this->request('DELETE', '/api/fault', expected: [200, 204]);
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

        // `?? []`: mockly answers null, not [], for an empty mock list.
        return $raw === '' ? [] : json_decode($raw, true, flags: JSON_THROW_ON_ERROR) ?? [];
    }

    /**
     * @param array<string, mixed>|list<mixed>|null $body
     * @param list<int> $expected
     */
    private function request(string $method, string $path, array|null $body = null, array $expected = [200]): string
    {
        $url = "{$this->apiBase}{$path}";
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
        $request = [
            'method' => $mock->request->method,
            'path' => $mock->request->path,
        ];
        if (!empty($mock->request->headers)) {
            $request['headers'] = $mock->request->headers;
        }

        return [
            'id' => $mock->id,
            'request' => $request,
            'response' => self::mockResponseToArray($mock->response),
        ];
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
