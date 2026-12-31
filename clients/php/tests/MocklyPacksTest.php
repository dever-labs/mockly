<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\Internal\ConfigWriter;
use Mockly\Driver\MocklyServer;
use Mockly\Driver\PackEntry;
use Mockly\Driver\RegistryTokens;
use PHPUnit\Framework\Attributes\DataProvider;
use PHPUnit\Framework\TestCase;

/**
 * Starting with mock packs, against a fake mockly (Fixtures/fake_mockly.php) that records how it
 * was started to record.json beside itself, writes the content of write-lock (if any) as the new
 * mockly.lock, and answers HTTP on the API port.
 */
final class MocklyPacksTest extends TestCase
{
    private string $dir;
    private string $fake;
    private ?MocklyServer $server = null;

    protected function setUp(): void
    {
        if (PHP_OS_FAMILY === 'Windows') {
            $this->markTestSkipped('the fake mockly is a script');
        }
        $this->dir = sys_get_temp_dir() . '/mockly-php-packs-test-' . bin2hex(random_bytes(6));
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

    /** @return array{args: list<string>, config: string, lock_before: ?string, token_env: array<string, string>} */
    private function record(): array
    {
        return json_decode((string) file_get_contents($this->dir . '/record.json'), true);
    }

    /** @param list<string> $packs @param array<string, string> $tokens */
    private function start(array $packs = [], ?string $lockFile = null, bool $updateLock = false,
        bool $frozenLockfile = false, bool $offline = false, array $tokens = [], bool $denyYanked = false,
        int $startupTimeoutMs = MocklyServer::DEFAULT_STARTUP_TIMEOUT_MS): MocklyServer
    {
        $this->server = MocklyServer::start($this->fake, null, packs: $packs, lockFile: $lockFile,
            updateLock: $updateLock, frozenLockfile: $frozenLockfile, offline: $offline,
            registryTokens: $tokens, denyYanked: $denyYanked, startupTimeoutMs: $startupTimeoutMs);

        return $this->server;
    }

    public function testPacksAreWrittenToTheConfig(): void
    {
        $this->start(['localhost:5000/acme/pay:^1.0.0', 'team/o"neil']);
        $rec = $this->record();
        self::assertStringContainsString("packs:\n  - ref: \"localhost:5000/acme/pay:^1.0.0\"\n  - ref: \"team/o\\\"neil\"\n", $rec['config']);
        self::assertNotContains('--frozen-lockfile', $rec['args']);
        self::assertNotContains('--offline', $rec['args']);
        self::assertNotContains('--deny-yanked', $rec['args']);
    }

    public function testPackEntriesAreWrittenToTheConfig(): void
    {
        $this->start(['a/plain:1.0.0', new PackEntry('localhost:5000/acme/hooks:1.0.0', portOffset: 100,
            pathPrefix: '/hooks', allow: [PackEntry::WEBHOOKS])]);
        self::assertStringContainsString("packs:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"localhost:5000/acme/hooks:1.0.0\"\n"
            . "    path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\"]\n", $this->record()['config']);
    }

    public function testInvalidPackEntryIsRejectedBeforeStarting(): void
    {
        try {
            MocklyServer::create(packs: [new PackEntry('a/b', portOffset: 70000)]);
            self::fail('created with an invalid pack entry');
        } catch (\InvalidArgumentException $e) {
            self::assertStringContainsString('port_offset 70000', $e->getMessage());
        }
        self::assertFileDoesNotExist($this->dir . '/record.json');
    }

    public function testNoPacksNoPacksBlock(): void
    {
        $this->start();
        self::assertStringNotContainsString('packs:', $this->record()['config']);
    }

    public function testFrozenLockfileAndOfflineFlags(): void
    {
        $this->start(['a/b:1.0.0'], frozenLockfile: true, offline: true);
        $args = $this->record()['args'];
        self::assertContains('--frozen-lockfile', $args);
        self::assertContains('--offline', $args);
        self::assertNotContains('--deny-yanked', $args);
    }

    public function testDenyYankedFlag(): void
    {
        $this->start(['a/b:1.0.0'], denyYanked: true);
        self::assertContains('--deny-yanked', $this->record()['args']);
    }

    public function testDenyYankedWithOfflineIsRejectedBeforeStarting(): void
    {
        try {
            $this->start(['a/b:1.0.0'], offline: true, denyYanked: true);
            self::fail('start succeeded');
        } catch (\InvalidArgumentException $e) {
            self::assertStringContainsString("can't be combined with offline", $e->getMessage());
        }
        self::assertFileDoesNotExist($this->dir . '/record.json');
        $this->expectException(\InvalidArgumentException::class);
        MocklyServer::create(offline: true, denyYanked: true);
    }

    public function testStartupTimeoutIsConfigurable(): void
    {
        touch($this->dir . '/hang');
        $t = microtime(true);
        try {
            $this->start(startupTimeoutMs: 300);
            self::fail('start succeeded');
        } catch (\RuntimeException $e) {
            self::assertStringContainsString('within 300ms', $e->getMessage());
        }
        self::assertLessThan(5, microtime(true) - $t);
    }

    /** @return iterable<array{int}> */
    public static function badTimeouts(): iterable
    {
        yield [0];
        yield [-1];
    }

    #[DataProvider('badTimeouts')]
    public function testNonPositiveStartupTimeoutIsRejected(int $ms): void
    {
        try {
            $this->start(startupTimeoutMs: $ms);
            self::fail('start succeeded');
        } catch (\InvalidArgumentException $e) {
            self::assertStringContainsString('startupTimeoutMs must be positive', $e->getMessage());
        }
        self::assertFileDoesNotExist($this->dir . '/record.json');
    }

    public function testMissingLockFileFailsFastWithoutUpdateLock(): void
    {
        $lock = $this->dir . '/missing.lock';
        try {
            $this->start(['a/b:1.0.0'], lockFile: $lock);
            self::fail('start succeeded');
        } catch (\InvalidArgumentException $e) {
            self::assertSame("lockFile {$lock} does not exist", $e->getMessage());
        }
        self::assertFileDoesNotExist($this->dir . '/record.json');
    }

    public function testUpdateLockWithoutLockFileIsRejected(): void
    {
        $this->expectException(\InvalidArgumentException::class);
        $this->expectExceptionMessage('updateLock needs a lockFile');
        $this->start(['a/b:1.0.0'], updateLock: true);
    }

    public function testFailedLockWriteBackSurfacesItsOwnError(): void
    {
        $lock = $this->dir . '/lock-is-a-dir';
        mkdir($lock); // rename() onto a directory fails
        file_put_contents($this->dir . '/write-lock', "version: 1\nnew\nend: true\n");
        try {
            $this->start(['a/b:1.0.0'], lockFile: $lock, updateLock: true);
            self::fail('start succeeded');
        } catch (\RuntimeException $e) {
            self::assertSame("Failed to write {$lock}", $e->getMessage());
        }
        self::assertSame([], glob($this->dir . '/.mockly.lock-*'));
    }

    public function testLockIsCopiedInAndNotWrittenBackByDefault(): void
    {
        $lock = $this->dir . '/project.lock';
        file_put_contents($lock, "version: 1\nend: true\n");
        file_put_contents($this->dir . '/write-lock', "version: 1\nchanged\nend: true\n");
        $this->start(['a/b:1.0.0'], lockFile: $lock);
        self::assertSame("version: 1\nend: true\n", $this->record()['lock_before']);
        self::assertSame("version: 1\nend: true\n", file_get_contents($lock));
    }

    public function testUpdateLockWritesTheNewLockBack(): void
    {
        $lock = $this->dir . '/project.lock'; // does not exist yet
        file_put_contents($this->dir . '/write-lock', "version: 1\nnew\nend: true\n");
        $this->start(['a/b:1.0.0'], lockFile: $lock, updateLock: true);
        self::assertNull($this->record()['lock_before']);
        self::assertSame("version: 1\nnew\nend: true\n", file_get_contents($lock));
    }

    public function testConfigDirIsRemovedOnStop(): void
    {
        $server = $this->start();
        $cfg = $this->record()['args'][2];
        self::assertSame('mockly.yaml', basename($cfg));
        self::assertFileExists($cfg);
        $server->stop();
        $this->server = null;
        self::assertDirectoryDoesNotExist(dirname($cfg));
    }

    public function testRegistryTokensReachTheProcessOnly(): void
    {
        $this->start(tokens: ['localhost:5055' => 'tok-a', 'mockly-packs.dever.dk' => 'tok-b']);
        $rec = $this->record();
        self::assertSame('tok-a', $rec['token_env']['MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055']);
        self::assertSame('tok-b', $rec['token_env']['MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK']);
        self::assertFalse(getenv('MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055'));
        self::assertStringNotContainsString('tok-', implode(' ', $rec['args']) . $rec['config']);
    }

    public function testExitDuringStartupFailsWithStderrButNotTheToken(): void
    {
        file_put_contents($this->dir . '/fail', 'Error: pack: mockly.lock is missing');
        try {
            $this->start(['a/b:1.0.0'], frozenLockfile: true, tokens: ['localhost:5055' => 's3cr3t']);
            self::fail('start succeeded');
        } catch (\RuntimeException $e) {
            self::assertStringContainsString('mockly.lock is missing', $e->getMessage());
            self::assertStringNotContainsString('s3cr3t', $e->getMessage());
        }
    }

    public function testInvalidRegistryHostNamesHostNotToken(): void
    {
        try {
            MocklyServer::create(registryTokens: ['bad host' => 's3cr3t']);
            self::fail('create succeeded');
        } catch (\InvalidArgumentException $e) {
            self::assertStringContainsString('bad host', $e->getMessage());
            self::assertStringNotContainsString('s3cr3t', $e->getMessage());
            self::assertStringNotContainsString('s3cr3t', $e->getTraceAsString());
            self::assertStringNotContainsString('s3cr3t', print_r($e->getTrace(), true));
        }
    }

    /** @return iterable<array{string, string}> */
    public static function hosts(): iterable
    {
        yield ['mockly-packs.dever.dk', 'MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK'];
        yield ['mockly-registry.acme.internal:5000', 'MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000'];
        yield ['localhost:5055', 'MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055'];
        yield ['LocalHost.:05055', 'MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055'];
        yield ['packs-acme.com', 'MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM'];
        yield ['127.0.0.1:5000', 'MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000'];
        yield ['[::1]:5000', 'MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000'];
        yield ['[::ffff:1.2.3.4]', 'MOCKLY_REGISTRY_TOKEN__00000000000000000000FFFF01020304'];
    }

    #[DataProvider('hosts')]
    public function testEnvVarNameMatchesMockly(string $host, string $want): void
    {
        self::assertSame($want, RegistryTokens::envVarName($host));
    }

    /** @return iterable<array{string}> */
    public static function badHosts(): iterable
    {
        foreach (['', 'bad host', '-x.com', 'x.com:', 'x.com:0', 'x.com:70000', '[::1', '[1.2.3.4]', 'a_b.com'] as $h) {
            yield [$h];
        }
    }

    #[DataProvider('badHosts')]
    public function testEnvVarNameRejectsInvalidHosts(string $host): void
    {
        $this->expectException(\InvalidArgumentException::class);
        RegistryTokens::envVarName($host);
    }
}
