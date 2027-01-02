<?php

declare(strict_types=1);

namespace Mockly\Driver\Tests\Fixtures;

use PHPUnit\Framework\Assert;

/**
 * The fake mockly shared by every SDK's tests (clients/fake-mockly, a small Go program; see its
 * main.go for the files beside it that drive it). MOCKLY_FAKE_BINARY names a built one; without
 * it the fake is built once per test run with `go build`. Without Go the tests using it are
 * skipped, or fail on CI (CI=true).
 */
final class FakeMockly
{
    private static ?string $built = null;

    /** Copies the fake into $dir as mockly (mockly.exe on Windows) and returns its path. */
    public static function copyTo(string $dir): string
    {
        $dst = $dir . DIRECTORY_SEPARATOR . (PHP_OS_FAMILY === 'Windows' ? 'mockly.exe' : 'mockly');
        if (!copy(self::binary(), $dst)) {
            Assert::fail("copying the fake mockly to {$dst} failed");
        }
        chmod($dst, 0755);

        return $dst;
    }

    private static function binary(): string
    {
        $env = getenv('MOCKLY_FAKE_BINARY');
        if ($env !== false && $env !== '') {
            return $env;
        }
        if (self::$built !== null) {
            return self::$built;
        }
        $out = sys_get_temp_dir() . DIRECTORY_SEPARATOR . 'mockly-php-fake-' . bin2hex(random_bytes(6))
            . DIRECTORY_SEPARATOR . (PHP_OS_FAMILY === 'Windows' ? 'fake-mockly.exe' : 'fake-mockly');
        if (!self::goOnPath()) {
            self::noGo();
        }
        $src = dirname(__DIR__, 3) . DIRECTORY_SEPARATOR . 'fake-mockly';
        $proc = proc_open(['go', 'build', '-o', $out, '.'], [1 => ['pipe', 'w'], 2 => ['pipe', 'w']], $pipes, $src);
        if (!is_resource($proc)) {
            Assert::fail('go build could not be started');
        }
        $output = stream_get_contents($pipes[1]) . stream_get_contents($pipes[2]);
        fclose($pipes[1]);
        fclose($pipes[2]);
        if (proc_close($proc) !== 0) {
            Assert::fail("building the fake mockly in {$src} failed:\n{$output}");
        }

        register_shutdown_function(static function () use ($out): void {
            @unlink($out);
            @rmdir(dirname($out));
        });

        return self::$built = $out;
    }

    private static function goOnPath(): bool
    {
        $name = PHP_OS_FAMILY === 'Windows' ? 'go.exe' : 'go';
        foreach (explode(PATH_SEPARATOR, (string) getenv('PATH')) as $dir) {
            if ($dir !== '' && is_file($dir . DIRECTORY_SEPARATOR . $name)) {
                return true;
            }
        }

        return false;
    }

    private static function noGo(): never
    {
        if (strcasecmp((string) getenv('CI'), 'true') === 0) {
            Assert::fail('the fake mockly needs Go, which is not on PATH: set up Go or set MOCKLY_FAKE_BINARY');
        }
        Assert::markTestSkipped('the fake mockly needs Go (not on PATH) or MOCKLY_FAKE_BINARY');
    }
}
