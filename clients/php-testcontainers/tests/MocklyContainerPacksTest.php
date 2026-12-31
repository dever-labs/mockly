<?php

declare(strict_types=1);

namespace Mockly\Testcontainers\Tests;

use Mockly\Testcontainers\MocklyContainer;
use Mockly\Testcontainers\PackEntry;
use Mockly\Testcontainers\RegistryTokens;
use PHPUnit\Framework\TestCase;
use ReflectionProperty;
use Testcontainers\Container\GenericContainer;

/** The pack options' effect on the container request, without starting Docker. */
final class MocklyContainerPacksTest extends TestCase
{
    private static function generic(MocklyContainer $c): GenericContainer
    {
        return (new ReflectionProperty(MocklyContainer::class, 'container'))->getValue($c);
    }

    /** @return mixed */
    private static function genericProperty(MocklyContainer $c, string $name)
    {
        return (new ReflectionProperty(GenericContainer::class, $name))->getValue(self::generic($c));
    }

    public function testPacksAreAppendedToTheDefaultConfig(): void
    {
        $c = (new MocklyContainer())->withPacks('localhost:5000/acme/pay:^1.0.0', 'team/o"neil');
        self::assertStringEndsWith(
            "packs:\n  - ref: \"localhost:5000/acme/pay:^1.0.0\"\n  - ref: \"team/o\\\"neil\"\n",
            $c->renderedConfig(),
        );
        self::assertStringStartsWith("mockly:\n", $c->renderedConfig());
        self::assertSame(['start', '-c', '/config/mockly.yaml'], $c->startCommand());
    }

    public function testPacksAreAppendedToAnInlineConfigInEitherOrder(): void
    {
        $want = "protocols: {}\npacks:\n  - ref: \"a/b:1.0.0\"\n";
        self::assertSame($want, (new MocklyContainer())->withPacks('a/b:1.0.0')->withInlineConfig('protocols: {}')->renderedConfig());
        self::assertSame($want, (new MocklyContainer())->withInlineConfig('protocols: {}')->withPacks('a/b:1.0.0')->renderedConfig());
    }

    public function testPackEntriesAreWrittenWithRemapsAndAllow(): void
    {
        $c = (new MocklyContainer())->withInlineConfig('protocols: {}')->withPacks('a/plain:1.0.0')
            ->withPackEntries(new PackEntry("team/o'neil:1.0.0", portOffset: 100, pathPrefix: '/hooks',
                allow: [PackEntry::WEBHOOKS, PackEntry::LOCAL_NETWORK]));
        self::assertSame("protocols: {}\npacks:\n  - ref: \"a/plain:1.0.0\"\n  - ref: \"team/o'neil:1.0.0\"\n"
            . "    path_prefix: \"/hooks\"\n    port_offset: 100\n    allow: [\"webhooks\", \"local-network\"]\n",
            $c->renderedConfig());
    }

    public function testInvalidPackEntriesAreRejected(): void
    {
        foreach ([new PackEntry('a/b', portOffset: 65535), new PackEntry('a/b', pathPrefix: '/x/'),
            new PackEntry('a/b', pathPrefix: "/x\n"),
            new PackEntry('a/b', allow: [PackEntry::LOCAL_NETWORK])] as $entry) {
            try {
                (new MocklyContainer())->withPackEntries($entry);
                self::fail('accepted an invalid pack entry');
            } catch (\InvalidArgumentException) {
                $this->addToAssertionCount(1);
            }
        }
        $this->expectException(\InvalidArgumentException::class);
        (new MocklyContainer())->withPacks(' ');
    }

    public function testPackIdUsesTheBuiltInDefaultHost(): void
    {
        $old = getenv('MOCKLY_DEFAULT_REGISTRY_HOST');
        putenv('MOCKLY_DEFAULT_REGISTRY_HOST=packs.acme.internal');
        try {
            self::assertSame('mockly-packs.dever.dk/acme/api', PackEntry::packId('acme/api:^1.0.0'));
            self::assertSame('registry.example.com/acme/api', PackEntry::packId('registry.example.com/acme/api:1.2.0'));
            self::assertSame('packs.acme.internal/acme/api', PackEntry::packId('acme/api', 'packs.acme.internal'));
            self::assertSame('[::1]/ns/n', PackEntry::packId('[::1]/ns/n'));
        } finally {
            putenv($old === false ? 'MOCKLY_DEFAULT_REGISTRY_HOST' : "MOCKLY_DEFAULT_REGISTRY_HOST={$old}");
        }
    }

    public function testPacksWithAnInlineConfigThatHasPacksAreRejected(): void
    {
        $c = (new MocklyContainer())->withInlineConfig("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")->withPacks('a/b:1.0.0');
        $this->expectException(\InvalidArgumentException::class);
        $this->expectExceptionMessage('already has a top-level packs: block');
        $c->renderedConfig();
    }

    public function testAnInlineConfigWithPacksAloneIsKept(): void
    {
        $yaml = "packs:\n  - ref: x/y:1.0.0\n";
        self::assertSame($yaml, (new MocklyContainer())->withInlineConfig($yaml)->renderedConfig());
    }

    public function testMissingLockFileFailsAtStart(): void
    {
        $lock = sys_get_temp_dir() . '/mockly-missing-' . bin2hex(random_bytes(6)) . '.lock';
        $c = (new MocklyContainer())->withPacks('a/b:1.0.0')->withLockFile($lock);
        $this->expectException(\InvalidArgumentException::class);
        $this->expectExceptionMessage("lockFile {$lock} does not exist");
        $c->start(); // fails before reaching Docker
    }

    public function testRelativeMissingCacheDirIsMadeAbsolute(): void
    {
        $c = (new MocklyContainer())->withCacheDir('no-such-cache-dir');
        $mounts = self::genericProperty($c, 'mounts');
        self::assertSame(getcwd() . DIRECTORY_SEPARATOR . 'no-such-cache-dir', $mounts[0]->getSource());
    }

    public function testNoPacksLeavesTheConfigAlone(): void
    {
        self::assertStringNotContainsString('packs:', (new MocklyContainer())->renderedConfig());
    }

    public function testFlagsAreAddedOnce(): void
    {
        $c = (new MocklyContainer())->withFrozenLockfile()->withOffline()->withOffline();
        self::assertSame(['start', '-c', '/config/mockly.yaml', '--frozen-lockfile', '--offline'], $c->startCommand());
        $c = (new MocklyContainer())->withDenyYanked()->withDenyYanked();
        self::assertSame(['start', '-c', '/config/mockly.yaml', '--deny-yanked'], $c->startCommand());
    }

    public function testDenyYankedWithOfflineIsRejected(): void
    {
        $c = (new MocklyContainer())->withOffline()->withDenyYanked();
        $this->expectException(\InvalidArgumentException::class);
        $this->expectExceptionMessage("can't be combined with withOffline()");
        $c->start(); // fails before reaching Docker
    }

    public function testTokensCacheDirAndPortsReachTheContainerRequest(): void
    {
        $c = (new MocklyContainer())
            ->withRegistryToken('localhost:5055', 'tok')
            ->withCacheDir('/host/cache')
            ->withExposedPort(8080);
        $env = self::genericProperty($c, 'env');
        self::assertSame('tok', $env['MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055']);
        self::assertSame(MocklyContainer::CONTAINER_CACHE_DIR, $env['MOCKLY_CACHE_DIR']);
        $mounts = self::genericProperty($c, 'mounts');
        self::assertCount(1, $mounts);
        self::assertSame('/host/cache', $mounts[0]->getSource());
        self::assertSame(MocklyContainer::CONTAINER_CACHE_DIR, $mounts[0]->getTarget());
        self::assertStringNotContainsString('tok', $c->renderedConfig());
    }

    public function testDumpingTheContainerDoesNotPrintTokens(): void
    {
        $c = (new MocklyContainer())->withPacks('a/b:1.0.0')->withRegistryToken('localhost:5055', 's3cr3t');
        $dump = print_r($c, true) . var_export($c->__debugInfo(), true);
        ob_start();
        var_dump($c);
        $dump .= ob_get_clean();
        self::assertStringContainsString('a/b:1.0.0', $dump);
        self::assertStringNotContainsString('s3cr3t', $dump);
    }

    public function testInvalidRegistryHostNamesHostNotToken(): void
    {
        try {
            (new MocklyContainer())->withRegistryToken('bad host', 's3cr3t');
            self::fail('accepted an invalid host');
        } catch (\InvalidArgumentException $e) {
            self::assertStringContainsString('bad host', $e->getMessage());
            self::assertStringNotContainsString('s3cr3t', $e->getMessage());
            self::assertStringNotContainsString('s3cr3t', $e->getTraceAsString());
            self::assertStringNotContainsString('s3cr3t', print_r($e->getTrace(), true));
        }
    }

    public function testEnvVarNameMatchesMockly(): void
    {
        self::assertSame('MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000', RegistryTokens::envVarName('mockly-registry.acme.internal:5000'));
        self::assertSame('MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001', RegistryTokens::envVarName('[::1]'));
    }
}
