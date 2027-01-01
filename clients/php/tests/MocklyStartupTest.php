<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\Internal\ConfigWriter;
use Mockly\Driver\MocklyServer;
use PHPUnit\Framework\TestCase;
use RuntimeException;

/**
 * Starting against the fake mockly (Fixtures/fake_mockly.php): the retry on a port conflict (with
 * a port-conflicts file holding N beside it, its first N starts fail with mockly's "address
 * already in use", and every start appends its API port to attempts), and where its output goes.
 */
final class MocklyStartupTest extends TestCase
{
    private string $dir;
    private string $fake;
    private ?MocklyServer $server = null;

    protected function setUp(): void
    {
        if (PHP_OS_FAMILY === 'Windows') {
            $this->markTestSkipped('the fake mockly is a script');
        }
        $this->dir = sys_get_temp_dir() . '/mockly-php-startup-test-' . bin2hex(random_bytes(6));
        mkdir($this->dir);
        $this->fake = $this->dir . '/mockly';
        copy(__DIR__ . '/Fixtures/fake_mockly.php', $this->fake);
        chmod($this->fake, 0755);
    }

    protected function tearDown(): void
    {
        $this->server?->stop();
        $this->server = null;
        if (isset($this->dir)) {
            ConfigWriter::removeDir($this->dir);
        }
    }

    /** @return list<string> */
    private function attempts(): array
    {
        return preg_split('/\s+/', trim((string) file_get_contents($this->dir . '/attempts')), -1, PREG_SPLIT_NO_EMPTY);
    }

    private static function get(string $url): int
    {
        $ch = curl_init($url);
        curl_setopt_array($ch, [CURLOPT_RETURNTRANSFER => true, CURLOPT_TIMEOUT => 5]);
        curl_exec($ch);

        return (int) curl_getinfo($ch, CURLINFO_RESPONSE_CODE);
    }

    public function testRetriesOnFreshPortsUntilTheServerStarts(): void
    {
        file_put_contents($this->dir . '/port-conflicts', '2');
        $this->server = MocklyServer::start($this->fake, null);

        $ports = $this->attempts();
        self::assertCount(3, $ports);
        self::assertCount(3, array_unique($ports), 'a retry reused a port');
        self::assertSame((string) $this->server->apiPort, $ports[2]);
        self::assertSame(200, self::get($this->server->apiBase . '/api/protocols'));
    }

    public function testGivesUpAfterThreeAttempts(): void
    {
        file_put_contents($this->dir . '/port-conflicts', '100');
        try {
            MocklyServer::start($this->fake, null);
            self::fail('start succeeded');
        } catch (RuntimeException $e) {
            self::assertMatchesRegularExpression('/after 3 attempts \(port conflict\):\n.*address already in use/', $e->getMessage());
        }
        self::assertCount(3, $this->attempts());
    }

    public function testDoesNotRetryAnotherFailure(): void
    {
        file_put_contents($this->dir . '/fail', 'Error: loading config: boom');
        try {
            MocklyServer::start($this->fake, null);
            self::fail('start succeeded');
        } catch (RuntimeException $e) {
            self::assertStringContainsString('boom', $e->getMessage());
        }
        self::assertCount(1, $this->attempts());
    }

    public function testStderrStaysWritableAfterStart(): void
    {
        // mockly logs request-time errors to stderr; a closed pipe there would kill it.
        file_put_contents($this->dir . '/log-requests', '');
        $this->server = MocklyServer::start($this->fake, null);

        self::assertSame(200, self::get($this->server->apiBase . '/api/protocols'));
        self::assertSame(200, self::get($this->server->apiBase . '/api/protocols'));
    }
}
