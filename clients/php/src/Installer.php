<?php

declare(strict_types=1);

namespace Mockly\Driver;

use RuntimeException;

/** Binary download and location helpers for mockly-driver. */
final class Installer
{
    public const DEFAULT_VERSION = 'v0.19.0'; // x-release-please-version

    private const DEFAULT_BASE_URL = 'https://github.com/dever-labs/mockly/releases/download';

    private function __construct()
    {
    }

    private static function exeSuffix(): string
    {
        return PHP_OS_FAMILY === 'Windows' ? '.exe' : '';
    }

    /**
     * The release asset holding the binary for a PHP_OS_FAMILY / php_uname('m') pair (the
     * current one by default): goreleaser's archive name_template "mockly-{{ .Os }}-{{ .Arch }}"
     * (.goreleaser.yaml), with ".exe" on Windows. Windows has an amd64 build only, which Windows
     * on Arm runs emulated.
     *
     * @internal
     */
    public static function assetName(?string $osFamily = null, ?string $machine = null): string
    {
        $machine = strtolower($machine ?? php_uname('m'));
        $osFamily ??= PHP_OS_FAMILY;
        $arch = match (true) {
            in_array($machine, ['x86_64', 'amd64'], true) => 'amd64',
            in_array($machine, ['arm64', 'aarch64'], true) => 'arm64',
            default => throw new RuntimeException("Unsupported architecture: {$machine}"),
        };

        $osName = match ($osFamily) {
            'Linux' => 'linux',
            'Darwin' => 'darwin',
            'Windows' => 'windows',
            default => throw new RuntimeException('Unsupported OS: ' . $osFamily),
        };
        if ($osName === 'windows') {
            $arch = 'amd64'; // no windows/arm64 build: Windows on Arm runs amd64 emulated
        }

        $suffix = $osName === 'windows' ? '.exe' : '';

        return "mockly-{$osName}-{$arch}{$suffix}";
    }

    /**
     * The release asset listing every other asset's sha256 (goreleaser's checksum.name_template
     * in .goreleaser.yaml). A mirror set with MOCKLY_DOWNLOAD_BASE_URL must serve it beside the
     * binaries.
     */
    private const CHECKSUMS_ASSET = 'checksums.txt';

    /**
     * Finds $asset's sha256 in a sha256sum-style listing ("<hex>  <name>" per line; a "*"
     * before the name marks binary mode), or null.
     *
     * @internal
     */
    public static function parseChecksum(string $listing, string $asset): ?string
    {
        foreach (preg_split('/\r?\n/', $listing) ?: [] as $line) {
            $fields = preg_split('/\s+/', trim($line)) ?: [];
            if (count($fields) === 2 && ltrim($fields[1], '*') === $asset && preg_match('/^[0-9a-fA-F]{64}$/', $fields[0])) {
                return strtolower($fields[0]);
            }
        }

        return null;
    }

    /**
     * Returns the path to an existing mockly binary, or null if not found.
     *
     * Search order:
     * 1. MOCKLY_BINARY_PATH environment variable (if set and file exists)
     * 2. <binDir>/mockly[.exe] (if binDir provided and file exists)
     * 3. <cwd>/bin/mockly[.exe]
     */
    public static function getBinaryPath(?string $binDir = null): ?string
    {
        $envPath = getenv('MOCKLY_BINARY_PATH');
        if ($envPath !== false && $envPath !== '') {
            return is_file($envPath) ? $envPath : null;
        }

        $name = 'mockly' . self::exeSuffix();

        if ($binDir !== null) {
            $candidate = rtrim($binDir, '/') . '/' . $name;
            if (is_file($candidate)) {
                return $candidate;
            }
        }

        $cwdCandidate = getcwd() . '/bin/' . $name;
        if (is_file($cwdCandidate)) {
            return $cwdCandidate;
        }

        return null;
    }

    /**
     * Downloads the mockly binary and returns its path.
     *
     * The download is checked against the release's checksums.txt.
     *
     * Respects:
     * - MOCKLY_BINARY_PATH        — return it if the file exists, throw if it doesn't
     * - MOCKLY_NO_INSTALL         — throw instead of downloading
     * - MOCKLY_VERSION            — version override
     * - MOCKLY_DOWNLOAD_BASE_URL  — base URL override
     * - HTTPS_PROXY / HTTP_PROXY  — proxy for downloads
     */
    public static function install(
        ?string $version = null,
        ?string $baseUrl = null,
        ?string $binDir = null,
        bool $force = false,
    ): string {
        $envPath = getenv('MOCKLY_BINARY_PATH');
        if ($envPath !== false && $envPath !== '') {
            if (is_file($envPath)) {
                return $envPath;
            }
            throw new RuntimeException("MOCKLY_BINARY_PATH is set to {$envPath} but the file does not exist");
        }

        $version ??= getenv('MOCKLY_VERSION') ?: self::DEFAULT_VERSION;
        $baseUrl ??= getenv('MOCKLY_DOWNLOAD_BASE_URL') ?: self::DEFAULT_BASE_URL;
        $baseUrl = rtrim($baseUrl, '/');

        $name = 'mockly' . self::exeSuffix();
        $destDir = rtrim($binDir ?? (getcwd() . '/bin'), '/\\');
        $destPath = $destDir . '/' . $name;

        if (!$force && is_file($destPath)) {
            return $destPath;
        }

        if (getenv('MOCKLY_NO_INSTALL') !== false) {
            throw new RuntimeException(
                'MOCKLY_NO_INSTALL is set; refusing to download the mockly binary. ' .
                'Provide a pre-staged binary via MOCKLY_BINARY_PATH or disable MOCKLY_NO_INSTALL.'
            );
        }

        // Only https, unless opted out, before any request.
        $insecure = self::allowInsecure();
        self::requireSecure($baseUrl, $insecure);
        if (!str_starts_with($baseUrl, 'https://')) {
            fwrite(STDERR, "WARNING: downloading over an insecure connection ({$baseUrl}); the checksum does not protect against tampering.\n");
        }

        $asset = self::assetName();
        $url = "{$baseUrl}/{$version}/{$asset}";
        $checksumsUrl = "{$baseUrl}/{$version}/" . self::CHECKSUMS_ASSET;

        if (!is_dir($destDir) && !mkdir($destDir, 0o755, true) && !is_dir($destDir)) {
            throw new RuntimeException("Failed to create directory: {$destDir}");
        }

        $listing = self::download($checksumsUrl, null, $insecure, $error);
        if ($listing === null) {
            throw new RuntimeException("Failed to download {$checksumsUrl} to verify the mockly binary: {$error}");
        }
        $want = self::parseChecksum($listing, $asset);
        if ($want === null) {
            throw new RuntimeException("{$checksumsUrl} has no sha256 for {$asset}");
        }

        fwrite(STDERR, "Downloading mockly {$version} from {$url} …\n");

        // A temporary file beside the binary, renamed into place once verified, so a failed or
        // corrupt download never leaves a binary at $destPath.
        $tmpPath = $destDir . '/.mockly-download-' . bin2hex(random_bytes(6));
        $out = fopen($tmpPath, 'wb');
        if ($out === false) {
            throw new RuntimeException("Failed to open {$tmpPath} for writing");
        }
        try {
            $ok = self::download($url, $out, $insecure, $error);
            fclose($out);
            if ($ok === null) {
                throw new RuntimeException("Failed to download mockly binary from {$url}: {$error}");
            }
            $got = hash_file('sha256', $tmpPath);
            if ($got !== $want) {
                throw new RuntimeException(
                    "checksum mismatch for {$url}: " . self::CHECKSUMS_ASSET . " lists sha256 {$want}, the download has {$got}"
                );
            }
            if (PHP_OS_FAMILY !== 'Windows') {
                chmod($tmpPath, 0o755);
            }
            if (!rename($tmpPath, $destPath)) {
                throw new RuntimeException("Failed to move the mockly binary to {$destPath}");
            }
        } finally {
            if (is_resource($out)) {
                fclose($out);
            }
            @unlink($tmpPath);
        }

        return $destPath;
    }

    /**
     * Downloads $url, following redirects: into $out (a file; curl can't write to a
     * php://memory stream everywhere), or with $out null into the returned string. Returns
     * null on failure, with curl's error in $error (an HTTP status of 400 or more, or a body cut
     * off before its Content-Length, is one).
     *
     * @param resource|null $out
     */
    private static function download(string $url, $out, bool $insecure, ?string &$error): ?string
    {
        $ch = curl_init($url);
        curl_setopt_array($ch, self::curlOptions($insecure));
        curl_setopt($ch, ...($out === null ? [CURLOPT_RETURNTRANSFER, true] : [CURLOPT_FILE, $out]));

        $proxy = getenv('HTTPS_PROXY') ?: getenv('HTTP_PROXY');
        if ($proxy !== false && $proxy !== '') {
            curl_setopt($ch, CURLOPT_PROXY, $proxy);
        }

        $result = curl_exec($ch);
        $error = curl_error($ch);
        if ($result === false) {
            return null;
        }

        return $out === null ? (string) $result : '';
    }

    /** MOCKLY_ALLOW_INSECURE_DOWNLOAD=1 (exactly 1, as install.sh) allows http downloads. */
    public const ALLOW_INSECURE_ENV = 'MOCKLY_ALLOW_INSECURE_DOWNLOAD';

    private static function allowInsecure(): bool
    {
        return getenv(self::ALLOW_INSECURE_ENV) === '1';
    }

    /**
     * Refuses a URL that isn't https unless $insecure: checksums.txt comes from the same origin
     * as the binary, so over http it proves nothing.
     *
     * @internal
     */
    public static function requireSecure(string $url, bool $insecure): void
    {
        if (!$insecure && !str_starts_with($url, 'https://')) {
            throw new RuntimeException(
                "Refusing to download Mockly from {$url}: not https. Use an https mirror, or set "
                . self::ALLOW_INSECURE_ENV . '=1 to allow it (checksums.txt then comes over the same insecure connection).'
            );
        }
    }

    /**
     * curl follows at most 10 redirects, and (unless $insecure) every hop must be https.
     *
     * @internal
     * @return array<int, mixed>
     */
    public static function curlOptions(bool $insecure): array
    {
        $protocols = $insecure ? CURLPROTO_HTTP | CURLPROTO_HTTPS : CURLPROTO_HTTPS;

        return [
            CURLOPT_FOLLOWLOCATION => true,
            CURLOPT_MAXREDIRS => 10,
            CURLOPT_PROTOCOLS => $protocols,
            CURLOPT_REDIR_PROTOCOLS => $protocols,
            CURLOPT_FAILONERROR => true,
            CURLOPT_TIMEOUT => 120,
        ];
    }
}
