<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests;

use Mockly\Driver\Installer;
use PHPUnit\Framework\TestCase;
use RuntimeException;

final class InstallerTest extends TestCase
{
    private array $envBackup = [];

    protected function setUp(): void
    {
        foreach (['MOCKLY_BINARY_PATH', 'MOCKLY_NO_INSTALL', 'MOCKLY_VERSION', 'MOCKLY_DOWNLOAD_BASE_URL', 'HTTPS_PROXY', 'HTTP_PROXY', Installer::ALLOW_INSECURE_ENV] as $key) {
            $this->envBackup[$key] = getenv($key);
            putenv($key);
        }
        // The fake release is served over plain HTTP.
        putenv(Installer::ALLOW_INSECURE_ENV . '=1');
    }

    protected function tearDown(): void
    {
        foreach ($this->envBackup as $key => $value) {
            putenv($value === false ? $key : "{$key}={$value}");
        }
        if ($this->release !== null) {
            proc_terminate($this->release);
            proc_close($this->release);
            $this->release = null;
        }
        if ($this->releaseDir !== null) {
            self::removeTree($this->releaseDir);
            $this->releaseDir = null;
        }
    }

    /** @var resource|null the `php -S` serving the fake release */
    private $release = null;
    private ?string $releaseDir = null;

    private static function binName(): string
    {
        return PHP_OS_FAMILY === 'Windows' ? 'mockly.exe' : 'mockly';
    }

    private static function removeTree(string $path): void
    {
        if (is_dir($path) && !is_link($path)) {
            foreach (scandir($path) ?: [] as $entry) {
                if ($entry !== '.' && $entry !== '..') {
                    self::removeTree($path . '/' . $entry);
                }
            }
            @rmdir($path);
        } else {
            @unlink($path);
        }
    }

    /**
     * Serves a fake release (Fixtures/release_router.php) and returns its base URL: $files maps a
     * path ("/v1.2.3/mockly-linux-amd64") to its body; a path ending in ".truncated" is sent cut off.
     *
     * @param array<string, string> $files
     */
    private function serveRelease(array $files): string
    {
        $this->releaseDir = sys_get_temp_dir() . '/mockly-release-' . bin2hex(random_bytes(6));
        mkdir($this->releaseDir . '/files', 0o755, true);
        foreach ($files as $path => $body) {
            $file = $this->releaseDir . '/files' . $path;
            if (!is_dir(dirname($file))) {
                mkdir(dirname($file), 0o755, true);
            }
            file_put_contents($file, $body);
        }
        file_put_contents($this->releaseDir . '/requests.log', '');

        $socket = stream_socket_server('tcp://127.0.0.1:0');
        $name = stream_socket_get_name($socket, false);
        fclose($socket);
        $port = (int) substr($name, strrpos($name, ':') + 1);

        $env = array_merge(getenv(), ['RELEASE_DIR' => $this->releaseDir]);
        $null = PHP_OS_FAMILY === 'Windows' ? 'NUL' : '/dev/null';
        $this->release = proc_open(
            [PHP_BINARY, '-S', "127.0.0.1:{$port}", __DIR__ . '/Fixtures/release_router.php'],
            [0 => ['file', $null, 'r'], 1 => ['file', $null, 'w'], 2 => ['file', $null, 'w']],
            $pipes,
            null,
            $env,
        );
        $deadline = microtime(true) + 10;
        while (@fsockopen('127.0.0.1', $port) === false) {
            if (microtime(true) > $deadline) {
                self::fail('php -S did not start');
            }
            usleep(20_000);
        }

        return "http://127.0.0.1:{$port}";
    }

    /** @return list<string> */
    private function requested(): array
    {
        return array_values(array_filter(explode("\n", (string) file_get_contents($this->releaseDir . '/requests.log'))));
    }

    /** A checksums.txt in goreleaser's format, with the .deb/.rpm entries sharing the binary's name prefix. */
    private static function checksums(string $asset, string $binary): string
    {
        return hash('sha256', 'deb') . "  {$asset}.deb\n" . hash('sha256', $binary) . "  {$asset}\n"
            . hash('sha256', 'rpm') . "  {$asset}.rpm\n";
    }

    private const BINARY = "#!/bin/sh\necho fake mockly\n";

    /** @return iterable<string, array{string, string, string}> */
    public static function assetNames(): iterable
    {
        // The names goreleaser gives the raw binaries (.goreleaser.yaml: archives
        // name_template "mockly-{{ .Os }}-{{ .Arch }}", formats: [binary]).
        yield 'linux amd64' => ['Linux', 'x86_64', 'mockly-linux-amd64'];
        yield 'linux arm64' => ['Linux', 'aarch64', 'mockly-linux-arm64'];
        yield 'darwin amd64' => ['Darwin', 'x86_64', 'mockly-darwin-amd64'];
        yield 'darwin arm64' => ['Darwin', 'arm64', 'mockly-darwin-arm64'];
        yield 'windows amd64' => ['Windows', 'AMD64', 'mockly-windows-amd64.exe'];
        // No windows/arm64 build: Windows on Arm emulates x64.
        yield 'windows arm64' => ['Windows', 'ARM64', 'mockly-windows-amd64.exe'];
    }

    #[\PHPUnit\Framework\Attributes\DataProvider('assetNames')]
    public function testAssetName(string $os, string $machine, string $want): void
    {
        self::assertSame($want, Installer::assetName($os, $machine));
    }

    public function testAssetNameRejectsUnreleasedPlatforms(): void
    {
        foreach ([['Windows', 'x86'], ['BSD', 'amd64'], ['Linux', 'i686']] as [$os, $machine]) {
            try {
                Installer::assetName($os, $machine);
                self::fail("{$os}/{$machine} should be unsupported");
            } catch (RuntimeException $e) {
                self::assertStringContainsString('Unsupported', $e->getMessage());
            }
        }
    }

    public function testParseChecksum(): void
    {
        $sum = hash('sha256', 'x');
        $listing = hash('sha256', 'deb') . "  mockly-linux-amd64.deb\n" . strtoupper($sum) . " *mockly-linux-amd64\r\n";
        self::assertSame($sum, Installer::parseChecksum($listing, 'mockly-linux-amd64'));
        self::assertNull(Installer::parseChecksum($listing, 'mockly-linux'));
        self::assertNull(Installer::parseChecksum("abc  mockly-linux-amd64\n", 'mockly-linux-amd64'));
    }

    public function testInstallDownloadsAndVerifiesTheBinary(): void
    {
        $asset = Installer::assetName();
        $base = $this->serveRelease([
            "/mirror/v1.2.3/{$asset}" => self::BINARY,
            '/mirror/v1.2.3/checksums.txt' => self::checksums($asset, self::BINARY),
        ]);
        // The env var applies when no baseUrl is given; a trailing slash is fine.
        putenv("MOCKLY_DOWNLOAD_BASE_URL={$base}/mirror/");
        $binDir = $this->releaseDir . '/bin';

        $got = Installer::install(version: 'v1.2.3', binDir: $binDir);

        self::assertSame($binDir . '/' . self::binName(), $got);
        self::assertSame(self::BINARY, file_get_contents($got));
        if (PHP_OS_FAMILY !== 'Windows') {
            self::assertSame(0o755, fileperms($got) & 0o777, 'the binary is executable');
        }
        self::assertSame([self::binName()], array_values(array_diff(scandir($binDir), ['.', '..'])), 'no leftover temporary file');
        self::assertSame(['/mirror/v1.2.3/checksums.txt', "/mirror/v1.2.3/{$asset}"], $this->requested());

        // Installed: a second install downloads nothing.
        Installer::install(version: 'v1.2.3', binDir: $binDir);
        self::assertCount(2, $this->requested());
    }

    /** @return iterable<string, array{string, string}> */
    public static function installFailures(): iterable
    {
        yield 'binary missing' => ['binary-missing', '/Failed to download mockly binary from .*404/'];
        yield 'checksums missing' => ['checksums-missing', '/checksums\.txt to verify the mockly binary: .*404/'];
        yield 'asset not listed' => ['asset-not-listed', '/has no sha256 for/'];
        yield 'checksum mismatch' => ['mismatch', '/checksum mismatch/'];
        // curl's wording varies ("transfer closed with N bytes remaining to read", "end of
        // response with N bytes missing"); either way a download error, not a checksum mismatch.
        yield 'truncated' => ['truncated', '/^Failed to download mockly binary from \\S+: /'];
    }

    #[\PHPUnit\Framework\Attributes\DataProvider('installFailures')]
    public function testInstallFailuresLeaveNoBinary(string $case, string $want): void
    {
        $asset = Installer::assetName();
        $files = [];
        if ($case !== 'checksums-missing') {
            $files['/v1.2.3/checksums.txt'] = $case === 'asset-not-listed'
                ? hash('sha256', self::BINARY) . "  mockly-plan9-amd64\n"
                : self::checksums($asset, self::BINARY);
        }
        match ($case) {
            'checksums-missing', 'asset-not-listed' => $files["/v1.2.3/{$asset}"] = self::BINARY,
            'mismatch' => $files["/v1.2.3/{$asset}"] = 'a tampered binary',
            'truncated' => $files["/v1.2.3/{$asset}.truncated"] = self::BINARY,
            default => null,
        };
        $base = $this->serveRelease($files);
        $binDir = $this->releaseDir . '/bin';

        try {
            Installer::install(version: 'v1.2.3', baseUrl: $base, binDir: $binDir, force: true);
            self::fail('install succeeded');
        } catch (RuntimeException $e) {
            self::assertMatchesRegularExpression($want, $e->getMessage());
        }
        self::assertSame([], is_dir($binDir) ? array_values(array_diff(scandir($binDir), ['.', '..'])) : []);
    }

    /** @return iterable<string, array{string|null}> */
    public static function notOptedIn(): iterable
    {
        yield 'unset' => [null];
        yield 'only exactly 1 opts in' => ['true'];
    }

    #[\PHPUnit\Framework\Attributes\DataProvider('notOptedIn')]
    public function testInstallRefusesAnHttpBaseUrlWithoutTheOptIn(?string $value): void
    {
        $base = $this->serveRelease([]);
        putenv($value === null ? Installer::ALLOW_INSECURE_ENV : Installer::ALLOW_INSECURE_ENV . "={$value}");
        try {
            Installer::install(version: 'v1.2.3', baseUrl: $base, binDir: $this->releaseDir . '/bin', force: true);
            self::fail('install succeeded');
        } catch (RuntimeException $e) {
            self::assertMatchesRegularExpression('/not https.*MOCKLY_ALLOW_INSECURE_DOWNLOAD=1/', $e->getMessage());
        }
        self::assertSame([], $this->requested());
    }

    public function testEveryRedirectHopMustBeHttps(): void
    {
        $secure = Installer::curlOptions(false);
        self::assertSame(CURLPROTO_HTTPS, $secure[CURLOPT_REDIR_PROTOCOLS]);
        self::assertSame(CURLPROTO_HTTPS, $secure[CURLOPT_PROTOCOLS]);
        self::assertSame(10, $secure[CURLOPT_MAXREDIRS]);
        self::assertSame(CURLPROTO_HTTP | CURLPROTO_HTTPS, Installer::curlOptions(true)[CURLOPT_REDIR_PROTOCOLS]);
    }

    public function testInstallFollowsRedirectsUpToTen(): void
    {
        $asset = Installer::assetName();
        // checksums.txt is one hop away; the binary's redirects loop forever.
        $base = $this->serveRelease([
            '/v1.2.3/checksums.txt.redirect' => '/moved/checksums.txt',
            '/moved/checksums.txt' => self::checksums($asset, self::BINARY),
            "/v1.2.3/{$asset}.redirect" => "/v1.2.3/{$asset}",
        ]);
        try {
            Installer::install(version: 'v1.2.3', baseUrl: $base, binDir: $this->releaseDir . '/bin', force: true);
            self::fail('install succeeded');
        } catch (RuntimeException $e) {
            self::assertStringContainsString('redirect', strtolower($e->getMessage()));
        }
        $requested = $this->requested();
        self::assertSame(['/v1.2.3/checksums.txt', '/moved/checksums.txt'], array_slice($requested, 0, 2));
        self::assertCount(2 + 11, $requested, 'the first request and 10 redirects');
    }

    public function testInstallFailsWhenBinaryPathDoesNotExist(): void
    {
        putenv('MOCKLY_BINARY_PATH=' . sys_get_temp_dir() . '/no-such-mockly-' . uniqid());

        $this->expectException(RuntimeException::class);
        $this->expectExceptionMessageMatches('/MOCKLY_BINARY_PATH is set to .* does not exist/');

        Installer::install();
    }

    public function testInstallUsesAStagedBinaryEvenWithNoInstall(): void
    {
        $tmp = tempnam(sys_get_temp_dir(), 'mockly-env-');
        putenv("MOCKLY_BINARY_PATH={$tmp}");
        putenv('MOCKLY_NO_INSTALL=1');

        self::assertSame($tmp, Installer::install());

        unlink($tmp);
    }

    public function testGetBinaryPathReturnsNullWhenMissing(): void
    {
        $dir = sys_get_temp_dir() . '/mockly-installer-test-' . uniqid();
        self::assertNull(Installer::getBinaryPath($dir));
    }

    public function testGetBinaryPathFindsExecutableInBinDir(): void
    {
        $dir = sys_get_temp_dir() . '/mockly-installer-test-' . uniqid();
        mkdir($dir, 0o755, true);
        $binary = $dir . '/' . self::binName();
        file_put_contents($binary, '#!/bin/sh');
        chmod($binary, 0o755);

        self::assertSame($binary, Installer::getBinaryPath($dir));

        unlink($binary);
        rmdir($dir);
    }

    public function testGetBinaryPathPrefersEnvVar(): void
    {
        $tmp = tempnam(sys_get_temp_dir(), 'mockly-env-');
        putenv("MOCKLY_BINARY_PATH={$tmp}");

        self::assertSame($tmp, Installer::getBinaryPath('/nonexistent'));

        unlink($tmp);
    }

    public function testGetBinaryPathEnvVarMissingFileReturnsNull(): void
    {
        putenv('MOCKLY_BINARY_PATH=/nonexistent/mockly');

        self::assertNull(Installer::getBinaryPath());
    }

    public function testInstallThrowsWhenNoInstallSet(): void
    {
        putenv('MOCKLY_NO_INSTALL=1');

        $this->expectException(RuntimeException::class);
        $this->expectExceptionMessageMatches('/MOCKLY_NO_INSTALL/');

        Installer::install();
    }

    public function testInstallReturnsExistingBinaryViaEnv(): void
    {
        $tmp = tempnam(sys_get_temp_dir(), 'mockly-env-');
        putenv("MOCKLY_BINARY_PATH={$tmp}");

        self::assertSame($tmp, Installer::install());

        unlink($tmp);
    }

    public function testInstallReturnsStagedBinaryWithoutDownloading(): void
    {
        $dir = sys_get_temp_dir() . '/mockly-installer-test-' . uniqid();
        mkdir($dir, 0o755, true);
        $binary = $dir . '/' . self::binName();
        file_put_contents($binary, '#!/bin/sh');

        self::assertSame($binary, Installer::install(binDir: $dir));

        unlink($binary);
        rmdir($dir);
    }
}
