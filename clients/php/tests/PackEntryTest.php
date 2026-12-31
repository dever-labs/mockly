<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\PackEntry;
use PHPUnit\Framework\Attributes\DataProvider;
use PHPUnit\Framework\TestCase;

final class PackEntryTest extends TestCase
{
    /** The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id. */
    public static function packIdCases(): array
    {
        return [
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
        ];
    }

    #[DataProvider('packIdCases')]
    public function testPackId(string $ref, string $want): void
    {
        self::assertSame($want, PackEntry::packId($ref, PackEntry::DEFAULT_REGISTRY_HOST));
    }

    public static function packIdErrors(): array
    {
        return array_map(fn (string $r) => [$r], ['', '   ', 'just-a-name', 'a.io/too/many/segments', 'a.io/ns/name:',
            'a.io/UPPER/name', 'a.io/ns/Name', 'a.io/ns/-bad', 'a.io/ns/bad-', "acme/api\n:1.0.0"]);
    }

    #[DataProvider('packIdErrors')]
    public function testPackIdRejects(string $ref): void
    {
        $this->expectException(\InvalidArgumentException::class);
        PackEntry::packId($ref, PackEntry::DEFAULT_REGISTRY_HOST);
    }

    public function testPackIdDefaultHost(): void
    {
        self::assertSame('packs.acme.internal/team/api', PackEntry::packId('team/api:1.0.0', 'packs.acme.internal'));
        self::assertSame('other.host/team/api', PackEntry::packId('other.host/team/api:1.0.0', 'packs.acme.internal'));
        $old = getenv('MOCKLY_DEFAULT_REGISTRY_HOST');
        putenv('MOCKLY_DEFAULT_REGISTRY_HOST= my.internal.registry ');
        try {
            self::assertSame('my.internal.registry/team/api', PackEntry::packId('team/api'));
        } finally {
            putenv($old === false ? 'MOCKLY_DEFAULT_REGISTRY_HOST' : "MOCKLY_DEFAULT_REGISTRY_HOST={$old}");
        }
    }

    public static function invalidEntries(): array
    {
        return [
            [new PackEntry(' '), 'ref must not be empty'],
            [new PackEntry('a/b', portOffset: -1), 'port_offset -1 is out of range'],
            [new PackEntry('a/b', portOffset: 65535), 'port_offset 65535 is out of range'],
            [new PackEntry('a/b', pathPrefix: 'orders'), 'path_prefix'],
            [new PackEntry('a/b', pathPrefix: '/orders/'), 'path_prefix'],
            [new PackEntry('a/b', pathPrefix: '/a//b'), 'path_prefix'],
            [new PackEntry('a/b', pathPrefix: '/a/..'), 'path_prefix'],
            [new PackEntry('a/b', pathPrefix: '/{id}'), 'path_prefix'],
            [new PackEntry('a/b', pathPrefix: "/a\n"), 'path_prefix'],
            [new PackEntry('a/b', allow: ['webhook']), 'unknown capability "webhook"'],
            [new PackEntry('a/b', allow: [PackEntry::LOCAL_NETWORK]), 'needs'],
        ];
    }

    #[DataProvider('invalidEntries')]
    public function testValidateRejects(PackEntry $entry, string $want): void
    {
        $this->expectException(\InvalidArgumentException::class);
        $this->expectExceptionMessage($want);
        $entry->validate();
    }

    public function testValidateAcceptsTheEdgesMocklyAccepts(): void
    {
        (new PackEntry('a/b', portOffset: 65534, pathPrefix: '/api/v2.1~x_y-z',
            allow: [PackEntry::SNMP_TRAPS, PackEntry::LOCAL_NETWORK, PackEntry::GLOBAL_FAULTS]))->validate();
        (new PackEntry('a/b', allow: [PackEntry::WEBHOOKS, PackEntry::WEBHOOKS]))->validate(); // duplicates are fine, as in mockly
        $this->addToAssertionCount(1);
    }

    public function testToYamlLinesQuotesEveryString(): void
    {
        self::assertSame(['  - ref: "a/b"'], (new PackEntry('a/b'))->toYamlLines());
        self::assertSame([
            '  - ref: "team/o\'neil\"x"',
            '    path_prefix: "/hooks"',
            '    port_offset: 100',
            '    allow: ["webhooks", "local-network"]',
        ], (new PackEntry("team/o'neil\"x", portOffset: 100, pathPrefix: '/hooks', allow: ['webhooks', 'local-network']))->toYamlLines());
    }
}
