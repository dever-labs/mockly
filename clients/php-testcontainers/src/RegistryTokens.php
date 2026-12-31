<?php

declare(strict_types=1);

namespace Mockly\Testcontainers;

/**
 * The MOCKLY_REGISTRY_TOKEN_<HOST> environment variables mockly reads registry bearer tokens from.
 */
final class RegistryTokens
{
    private const HOSTNAME = '/^[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]*[A-Za-z0-9])?)*$/';

    private function __construct()
    {
    }

    /**
     * Returns the environment variable mockly reads $host's bearer token from:
     * MOCKLY_REGISTRY_TOKEN_ followed by the host upper-cased, with "." written as "_",
     * "-" as "__" and the ":" before a port as "___" (a bracketed IPv6 address becomes
     * "_" and its 32 hex digits). A trailing dot and leading zeros of the port are dropped
     * first, as mockly does: "localhost:5000" is MOCKLY_REGISTRY_TOKEN_LOCALHOST___5000.
     *
     * @throws \InvalidArgumentException for something that is not a host[:port] (naming the host only)
     */
    public static function envVarName(string $host): string
    {
        $h = trim($host);
        $invalid = new \InvalidArgumentException(sprintf('invalid registry host "%s" (want host[:port])', $host));
        $port = null;
        if (str_starts_with($h, '[')) {
            $end = strpos($h, ']');
            if ($end === false) {
                throw $invalid;
            }
            $addr = substr($h, 1, $end - 1);
            $packed = str_contains($addr, ':') && !str_contains($addr, '%') ? @inet_pton($addr) : false;
            if ($packed === false || strlen($packed) !== 16) {
                throw $invalid;
            }
            $name = '_' . strtoupper(bin2hex($packed));
            $rest = substr($h, $end + 1);
            if ($rest !== '') {
                if ($rest[0] !== ':') {
                    throw $invalid;
                }
                $port = substr($rest, 1);
            }
        } else {
            $hostname = $h;
            $i = strrpos($h, ':');
            if ($i !== false) {
                $hostname = substr($h, 0, $i);
                $port = substr($h, $i + 1);
            }
            if (str_ends_with($hostname, '.')) {
                $hostname = substr($hostname, 0, -1);
            }
            if (strlen($hostname) > 253 || preg_match(self::HOSTNAME, $hostname) !== 1) {
                throw $invalid;
            }
            $name = str_replace(['-', '.'], ['__', '_'], strtoupper($hostname));
        }
        $suffix = '';
        if ($port !== null) {
            if (preg_match('/^[0-9]{1,5}$/', $port) !== 1 || (int) $port < 1 || (int) $port > 65535) {
                throw $invalid;
            }
            $suffix = '___' . (int) $port;
        }

        return 'MOCKLY_REGISTRY_TOKEN_' . $name . $suffix;
    }

    /**
     * Maps registry host to token into environment variables. Errors name the host, never the token.
     *
     * @param array<string, string> $tokens
     * @return array<string, string>
     */
    public static function toEnv(#[\SensitiveParameter] array $tokens): array
    {
        $env = [];
        $seen = [];
        foreach ($tokens as $host => $token) {
            $name = self::envVarName((string) $host);
            if (isset($seen[$name])) {
                throw new \InvalidArgumentException(sprintf('registry hosts "%s" and "%s" are the same registry', $seen[$name], $host));
            }
            $seen[$name] = (string) $host;
            $env[$name] = $token;
        }

        return $env;
    }
}
