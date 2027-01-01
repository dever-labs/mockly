<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\MocklyServer;
use Mockly\Driver\Model\FaultConfig;
use Mockly\Driver\Model\Mock;
use Mockly\Driver\Model\MockRequest;
use Mockly\Driver\Model\MockResponse;
use Mockly\Driver\Model\Scenario;
use Mockly\Driver\Model\ScenarioPatch;
use PHPUnit\Framework\TestCase;

/**
 * Smoke test of the driver against a real mockly binary (the unit tests use
 * Fixtures/fake_mockly.php): start, add a mock, hit it, read its calls, activate a scenario, set
 * and clear a fault, reset and stop. Needs MOCKLY_E2E_BINARY (go build -o /tmp/mockly ./cmd/mockly
 * from the repo root); skipped without it:
 *
 *     MOCKLY_E2E_BINARY=/tmp/mockly vendor/bin/phpunit tests/MocklyRealBinaryTest.php
 */
final class MocklyRealBinaryTest extends TestCase
{
    private ?MocklyServer $server = null;

    protected function tearDown(): void
    {
        $this->server?->stop();
        $this->server = null;
    }

    /** @return array{int, string} */
    private function hit(string $path): array
    {
        $ch = curl_init($this->server->httpBase . $path);
        curl_setopt_array($ch, [CURLOPT_RETURNTRANSFER => true, CURLOPT_TIMEOUT => 5]);
        $body = (string) curl_exec($ch);

        return [(int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE), $body];
    }

    public function testDrivesARealMockly(): void
    {
        $binary = getenv('MOCKLY_E2E_BINARY');
        if ($binary === false || $binary === '') {
            self::markTestSkipped('MOCKLY_E2E_BINARY not set');
        }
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
}
