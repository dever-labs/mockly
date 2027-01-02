<?php

declare(strict_types=1);

namespace Mockly\Driver\Internal;

use Mockly\Driver\Model\Scenario;
use Mockly\Driver\PackEntry;

/**
 * Renders the Mockly YAML config written to a temp file before starting a process.
 * Kept separate from {@see \Mockly\Driver\MocklyServer} so it's independently unit-testable.
 *
 * @internal
 */
final class ConfigWriter
{
    private function __construct()
    {
    }

    /**
     * @param list<Scenario>|null $scenarios
     * @param list<string|PackEntry>|null $packs mock packs for a top-level packs: block
     */
    public static function render(int $httpPort, int $apiPort, ?array $scenarios, ?array $packs = null): string
    {
        $lines = [
            'mockly:',
            '  api:',
            "    port: {$apiPort}",
            'protocols:',
            '  http:',
            '    enabled: true',
            "    port: {$httpPort}",
        ];

        if (!empty($scenarios)) {
            $lines[] = 'scenarios:';
            foreach ($scenarios as $scenario) {
                $lines[] = '  - id: ' . self::yamlStr($scenario->id);
                $lines[] = '    name: ' . self::yamlStr($scenario->name);
                if ($scenario->description !== null) {
                    $lines[] = '    description: ' . self::yamlStr($scenario->description);
                }
                if (!empty($scenario->patches)) {
                    $lines[] = '    patches:';
                    foreach ($scenario->patches as $patch) {
                        $lines[] = '      - mock_id: ' . self::yamlStr($patch->mockId);
                        if ($patch->status !== null) {
                            $lines[] = "        status: {$patch->status}";
                        }
                        if ($patch->body !== null) {
                            $lines[] = '        body: ' . self::yamlStr($patch->body);
                        }
                        if (!empty($patch->headers)) {
                            $lines[] = '        headers:';
                            foreach ($patch->headers as $key => $value) {
                                $lines[] = '          ' . self::yamlStr($key) . ': ' . self::yamlStr($value);
                            }
                        }
                        if ($patch->delay !== null) {
                            $lines[] = '        delay: ' . self::yamlStr($patch->delay);
                        }
                        if ($patch->disabled !== null) {
                            $lines[] = '        disabled: ' . ($patch->disabled ? 'true' : 'false');
                        }
                    }
                }
            }
        }

        if (!empty($packs)) {
            $lines[] = 'packs:';
            foreach ($packs as $pack) {
                array_push($lines, ...PackEntry::of($pack)->toYamlLines());
            }
        }

        return implode("\n", $lines) . "\n";
    }

    /**
     * Writes mockly.yaml into a new temporary directory of its own (`mockly start`
     * reads and writes mockly.lock next to the config) and returns its path.
     *
     * @param list<Scenario>|null $scenarios
     * @param list<string|PackEntry>|null $packs
     */
    public static function writeToTempDir(int $httpPort, int $apiPort, ?array $scenarios, ?array $packs = null): string
    {
        $base = tempnam(sys_get_temp_dir(), 'mockly-');
        if ($base === false) {
            throw new \RuntimeException('Failed to create temporary config directory');
        }
        // tempnam() created a file; the directory takes its place.
        unlink($base);
        if (!mkdir($base, 0700)) {
            throw new \RuntimeException('Failed to create temporary config directory');
        }
        $path = $base . DIRECTORY_SEPARATOR . 'mockly.yaml';
        try {
            self::writeFully($path, self::render($httpPort, $apiPort, $scenarios, $packs));
        } catch (\RuntimeException $e) {
            self::removeDir($base);
            throw $e;
        }

        return $path;
    }

    /** Removes a directory made by writeToTempDir(). */
    public static function removeDir(string $dir): void
    {
        foreach (glob($dir . DIRECTORY_SEPARATOR . '{,.}[!.]*', GLOB_BRACE) ?: [] as $file) {
            @unlink($file);
        }
        @rmdir($dir);
    }

    /** Writes the lock mockly used ($src) back to the project's lock ($dst) when it differs. */
    public static function copyBackLock(string $src, string $dst): void
    {
        if (!is_file($src)) {
            return; // no packs: mockly never wrote one
        }
        $data = (string) file_get_contents($src);
        if (is_file($dst) && file_get_contents($dst) === $data) {
            return;
        }
        $dir = dirname($dst);
        $tmp = tempnam($dir === '' ? '.' : $dir, '.mockly.lock-');
        if ($tmp === false) {
            throw new \RuntimeException("Failed to write {$dst}");
        }
        try {
            self::writeFully($tmp, $data);
        } catch (\RuntimeException $e) {
            @unlink($tmp);
            throw new \RuntimeException("Failed to write {$dst}", previous: $e);
        }
        chmod($tmp, 0644);
        if (!@rename($tmp, $dst)) {
            @unlink($tmp);
            throw new \RuntimeException("Failed to write {$dst}");
        }
    }

    /**
     * Writes all of $data to $path, throwing when the write fails or is short (a full disk)
     * so that a partial file is never mistaken for a complete one.
     */
    public static function writeFully(string $path, string $data): void
    {
        $written = @file_put_contents($path, $data);
        if ($written !== strlen($data)) {
            throw new \RuntimeException("Failed to write {$path}");
        }
    }

    /** @param list<Scenario>|null $scenarios */
    public static function writeToTempFile(int $httpPort, int $apiPort, ?array $scenarios): string
    {
        // tempnam() creates the file at its returned path; renaming to a
        // ".yaml" suffix would otherwise leak that original zero-byte file,
        // so we reuse the created path instead of appending a suffix to it.
        $path = tempnam(sys_get_temp_dir(), 'mockly-');
        if ($path === false) {
            throw new \RuntimeException('Failed to create temporary config file');
        }

        $yamlPath = $path . '.yaml';
        rename($path, $yamlPath);
        try {
            self::writeFully($yamlPath, self::render($httpPort, $apiPort, $scenarios));
        } catch (\RuntimeException $e) {
            @unlink($yamlPath);
            throw $e;
        }

        return $yamlPath;
    }

    /** Wraps a string in double-quotes with minimal escaping for YAML. */
    public static function yamlStr(string $value): string
    {
        $escaped = str_replace(['\\', '"', "\n"], ['\\\\', '\\"', '\\n'], $value);

        return "\"{$escaped}\"";
    }

    /**
     * Whether a failed start lost a port: mockly prints Go's "bind: address already in use" on
     * Unix and WSAEADDRINUSE's text ("Only one usage of each socket address ... is normally
     * permitted") on Windows.
     */
    public static function isPortConflict(string $errorMsg): bool
    {
        $msg = strtolower($errorMsg);
        foreach (['address already in use', 'eaddrinuse', 'only one usage of each socket address'] as $token) {
            if (str_contains($msg, $token)) {
                return true;
            }
        }

        return false;
    }
}
