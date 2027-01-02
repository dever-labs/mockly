<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\Internal\ConfigWriter;
use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\FaultConfig;
use Mockly\Driver\Model\Mock;
use Mockly\Driver\Model\MockRequest;
use Mockly\Driver\Model\MockResponse;
use Mockly\Driver\Model\Scenario;
use Mockly\Driver\Model\ScenarioPatch;
use Mockly\Driver\PackEntry;
use Mockly\Driver\RegistryTokens;
use PHPUnit\Framework\TestCase;

/**
 * Smoke test of the driver against a real mockly binary (the unit tests use the fake,
 * clients/fake-mockly): start, add a mock, hit it, read its calls, activate a scenario, set
 * and clear a fault, reset and stop; and a pack published to a local `mockly registry serve`,
 * served with a port offset and a path prefix, its scenario and state driven through ?pack=.
 * Needs MOCKLY_BINARY (go build -o /tmp/mockly ./cmd/mockly from the repo root); skipped
 * without it, except on CI (CI=true), where that is a failure:
 *
 *     MOCKLY_BINARY=/tmp/mockly vendor/bin/phpunit tests/MocklyRealBinaryTest.php
 */
final class MocklyRealBinaryTest extends TestCase
{
    private ?MocklyServer $server = null;
    /** @var resource|null the registry process */
    private $registry = null;
    private ?string $dir = null;
    private string|false $savedCacheDir = false;

    protected function tearDown(): void
    {
        $this->server?->stop();
        $this->server = null;
        if (is_resource($this->registry)) {
            proc_terminate($this->registry);
            proc_close($this->registry);
        }
        if ($this->dir !== null) {
            putenv($this->savedCacheDir === false ? 'MOCKLY_CACHE_DIR' : "MOCKLY_CACHE_DIR={$this->savedCacheDir}");
            ConfigWriter::removeDir($this->dir);
        }
    }

    private static function binary(): string
    {
        $binary = getenv('MOCKLY_BINARY');
        if ($binary === false || $binary === '') {
            if (strcasecmp((string) getenv('CI'), 'true') === 0) {
                self::fail('MOCKLY_BINARY is not set on CI: build mockly and point MOCKLY_BINARY at it');
            }
            self::markTestSkipped('MOCKLY_BINARY not set');
        }

        return $binary;
    }

    /** @return array{int, string} */
    private static function get(string $url): array
    {
        $ch = curl_init($url);
        curl_setopt_array($ch, [CURLOPT_RETURNTRANSFER => true, CURLOPT_TIMEOUT => 5]);
        $body = (string) curl_exec($ch);

        return [(int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE), $body];
    }

    /** @return array{int, string} */
    private function hit(string $path): array
    {
        return self::get($this->server->httpBase . $path);
    }

    private static function freePort(): int
    {
        $socket = stream_socket_server('tcp://127.0.0.1:0');
        $name = stream_socket_get_name($socket, false);
        fclose($socket);

        return (int) substr($name, strrpos($name, ':') + 1);
    }

    public function testDrivesARealMockly(): void
    {
        $binary = self::binary();
        $this->server = $server = MocklyServer::start($binary, [
            new Scenario('from-config', 'From config', [new ScenarioPatch('hello', status: 201, body: 'configured')]),
        ]);

        $server->addMock(new Mock('hello', new MockRequest('GET', '/hello'), new MockResponse(200, 'hi')));
        self::assertSame([200, 'hi'], $this->hit('/hello'));

        $calls = $server->getCalls('hello');
        self::assertSame(1, $calls->count);
        self::assertSame('/hello', $calls->calls[0]->path);
        // PHP has no threads: the second call is made first, the wait returns at once.
        $this->hit('/hello');
        self::assertGreaterThanOrEqual(2, $server->waitForCalls('hello', 2, 5)->count);

        // A scenario from the generated config, and one created through the API.
        $server->activateScenario('from-config');
        self::assertSame([201, 'configured'], $this->hit('/hello'));
        $server->deactivateScenario('from-config');
        $server->createScenario(new Scenario('down', 'Down', [new ScenarioPatch('hello', status: 503, body: 'down')]));
        $server->activateScenario('down');
        self::assertSame([503, 'down'], $this->hit('/hello'));
        self::assertSame(['down'], $server->listActiveScenarios()->active);
        $server->deactivateScenario('down');

        $server->setFault(new FaultConfig(true, status: 502));
        self::assertSame(502, $this->hit('/hello')[0]);
        $server->clearFault();
        self::assertSame([200, 'hi'], $this->hit('/hello'));

        $server->reset();
        self::assertNotContains('hello', array_map(static fn (Mock $m) => $m->id, $server->listMocks()));

        $apiBase = $server->apiBase;
        $server->stop();
        $this->server = null;
        $ch = curl_init($apiBase . '/api/protocols');
        curl_setopt_array($ch, [CURLOPT_RETURNTRANSFER => true, CURLOPT_TIMEOUT => 2]);
        self::assertFalse(curl_exec($ch), 'the management API still answers after stop()');
    }

    public function testServesAPackAndDrivesItsScenarioAndState(): void
    {
        $binary = self::binary();
        $this->dir = $dir = sys_get_temp_dir() . '/mockly-php-e2e-' . bin2hex(random_bytes(6));
        mkdir($dir . '/src', 0777, true);
        $this->savedCacheDir = getenv('MOCKLY_CACHE_DIR');
        putenv("MOCKLY_CACHE_DIR={$dir}/cache"); // inherited by the mockly the driver starts

        // A local registry.
        $regPort = self::freePort();
        $host = "localhost:{$regPort}";
        $token = 'e2e-registry-token';
        file_put_contents("{$dir}/registry.yaml", "listen: \"127.0.0.1:{$regPort}\"\nstorage: "
            . json_encode("{$dir}/storage", JSON_UNESCAPED_SLASHES) . "\ntokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: [\"*\"]\n");
        $this->registry = proc_open([$binary, 'registry', 'serve', '--config', "{$dir}/registry.yaml"],
            [0 => ['pipe', 'r'], 1 => ['file', "{$dir}/registry.log", 'w'], 2 => ['redirect', 1]],
            $pipes, null, array_merge(getenv(), ['E2E_REGISTRY_TOKEN' => $token]));
        self::assertIsResource($this->registry);
        fclose($pipes[0]);
        $deadline = microtime(true) + 15;
        while (self::get("http://127.0.0.1:{$regPort}/readyz")[0] !== 200) {
            if (microtime(true) > $deadline) {
                self::fail('registry not ready: ' . file_get_contents("{$dir}/registry.log"));
            }
            usleep(100_000);
        }

        // A pack whose mock reads the pack's state, with a scenario; published to it. It declares
        // servedPort - 7; the entry's port offset moves it to servedPort.
        $servedPort = self::freePort();
        file_put_contents("{$dir}/src/pack.yaml", "description: php driver e2e pack\n");
        file_put_contents("{$dir}/src/mockly.yaml", 'protocols:
  http:
    enabled: true
    port: ' . ($servedPort - 7) . '
    mocks:
      - id: hello
        request: {method: GET, path: /hello}
        response: {status: 200, body: \'from-pack{{state "mode"}}\'}
scenarios:
  - id: down
    name: Down
    patches:
      - mock_id: hello
        status: 503
        body: pack-down
');
        $publish = proc_open([$binary, 'publish', "{$dir}/src", '-t', "{$host}/acme/hello:1.0.0"],
            [0 => ['pipe', 'r'], 1 => ['file', "{$dir}/publish.log", 'w'], 2 => ['redirect', 1]],
            $pipes, null, array_merge(getenv(), [RegistryTokens::envVarName($host) => $token]));
        fclose($pipes[0]);
        self::assertSame(0, proc_close($publish), 'mockly publish: ' . file_get_contents("{$dir}/publish.log"));

        $ref = "{$host}/acme/hello:^1.0.0";
        $this->server = $server = MocklyServer::start($binary, null,
            packs: [new PackEntry($ref, portOffset: 7, pathPrefix: '/p', allow: [PackEntry::WEBHOOKS])]);
        $url = "http://127.0.0.1:{$servedPort}/p/hello";
        self::assertSame([200, 'from-pack'], self::get($url));

        $pack = PackEntry::packId($ref);
        self::assertSame("{$host}/acme/hello", $pack);

        // The pack's own state namespace, not the local one.
        $server->setState(['mode' => '-on'], $pack);
        self::assertSame([200, 'from-pack-on'], self::get($url));
        self::assertSame(['mode' => '-on'], $server->getState($pack));
        self::assertArrayNotHasKey('mode', $server->getState());

        // The pack's scenario.
        $server->activateScenario('down', $pack);
        self::assertSame([503, 'pack-down'], self::get($url));
        self::assertSame('Down', $server->getScenario('down', $pack)->name);
        $server->deactivateScenario('down', $pack);
        self::assertSame([200, 'from-pack-on'], self::get($url));

        $server->deleteState('mode', $pack);
        self::assertSame([200, 'from-pack'], self::get($url));
    }
}
