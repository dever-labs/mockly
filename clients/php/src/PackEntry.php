<?php

declare(strict_types=1);

namespace Mockly\Driver;

/**
 * One `packs:` entry: a pack reference plus its remaps ($portOffset, $pathPrefix) and the
 * capabilities it is granted ($allow). A plain string in the $packs argument is an entry with
 * only the reference:
 *
 *     new PackEntry('registry.example.com/acme/hooks:^1.0.0', portOffset: 100,
 *         pathPrefix: '/hooks', allow: [PackEntry::WEBHOOKS]);
 */
final class PackEntry
{
    /** The registry a reference without a host resolves against, unless MOCKLY_DEFAULT_REGISTRY_HOST says otherwise. */
    public const DEFAULT_REGISTRY_HOST = 'mockly-packs.dever.dk';

    /** Lets the pack's webhooks fire, to public addresses only. */
    public const WEBHOOKS = 'webhooks';
    /** Lets the pack send its SNMP traps, to public addresses only. */
    public const SNMP_TRAPS = 'snmp-traps';
    /** Lets allowed webhooks and SNMP traps also reach this machine and private addresses; needs WEBHOOKS or SNMP_TRAPS. */
    public const LOCAL_NETWORK = 'local-network';
    /** Keeps protocol-wide faults in the pack's scenarios. */
    public const GLOBAL_FAULTS = 'global-faults';

    private const CAPABILITIES = [self::WEBHOOKS, self::LOCAL_NETWORK, self::GLOBAL_FAULTS, self::SNMP_TRAPS];

    /**
     * @param string $ref the pack reference, [host/]namespace/name[:tag]
     * @param int $portOffset added to every port the pack binds (0-65534)
     * @param string|null $pathPrefix confines the paths the pack serves, such as "/orders"
     * @param list<string> $allow the capabilities the pack is granted
     */
    public function __construct(
        public readonly string $ref,
        public readonly int $portOffset = 0,
        public readonly ?string $pathPrefix = null,
        public readonly array $allow = [],
    ) {
    }

    /** @internal */
    public static function of(string|self $pack): self
    {
        return is_string($pack) ? new self($pack) : $pack;
    }

    /**
     * Throws for what mockly would refuse in this entry, with mockly's own rules.
     *
     * @throws \InvalidArgumentException for an empty ref, a port offset outside 0-65534, a
     *     malformed path prefix, an unknown capability, or local-network alone
     */
    public function validate(): void
    {
        $r = $this->ref;
        if (trim($r) === '') {
            throw new \InvalidArgumentException('pack entry: ref must not be empty');
        }
        if ($this->portOffset < 0 || $this->portOffset > 65534) {
            throw new \InvalidArgumentException("pack {$r}: port_offset {$this->portOffset} is out of range: "
                . 'it is added to every port the pack binds, so it must be between 0 and 65534');
        }
        if ($this->pathPrefix !== null && $this->pathPrefix !== '' && !self::isPathPrefix($this->pathPrefix)) {
            throw new \InvalidArgumentException("pack {$r}: path_prefix \"{$this->pathPrefix}\": it must be one or more "
                . 'literal path segments such as "/payments" or "/api/v2" (letters, digits, "-", "_", "." and "~" only)');
        }
        foreach ($this->allow as $a) {
            if (!in_array($a, self::CAPABILITIES, true)) {
                throw new \InvalidArgumentException(sprintf('pack %s: allow: unknown capability "%s" (known: %s)',
                    $r, (string) $a, implode(', ', self::CAPABILITIES)));
            }
        }
        if (in_array(self::LOCAL_NETWORK, $this->allow, true) && !in_array(self::WEBHOOKS, $this->allow, true)
            && !in_array(self::SNMP_TRAPS, $this->allow, true)) {
            throw new \InvalidArgumentException("pack {$r}: allow: \"local-network\" only widens what the pack's "
                . 'webhooks and SNMP traps may reach, so it needs "webhooks" or "snmp-traps" as well');
        }
    }

    private static function isPathPrefix(string $prefix): bool
    {
        if (!str_starts_with($prefix, '/') || str_ends_with($prefix, '/')) {
            return false;
        }
        foreach (explode('/', substr($prefix, 1)) as $seg) {
            if ($seg === '.' || $seg === '..' || preg_match('/^[A-Za-z0-9._~-]+$/D', $seg) !== 1) {
                return false;
            }
        }

        return true;
    }

    /**
     * This entry as the lines of a `packs:` list item, every string quoted.
     *
     * @return list<string>
     */
    public function toYamlLines(): array
    {
        $lines = ['  - ref: ' . self::quote($this->ref)];
        if ($this->pathPrefix !== null && $this->pathPrefix !== '') {
            $lines[] = '    path_prefix: ' . self::quote($this->pathPrefix);
        }
        if ($this->portOffset !== 0) {
            $lines[] = "    port_offset: {$this->portOffset}";
        }
        if ($this->allow !== []) {
            $lines[] = '    allow: [' . implode(', ', array_map(self::quote(...), $this->allow)) . ']';
        }

        return $lines;
    }

    /** A JSON string is a valid YAML double-quoted scalar. */
    private static function quote(string $value): string
    {
        return json_encode($value, JSON_UNESCAPED_SLASHES | JSON_UNESCAPED_UNICODE | JSON_THROW_ON_ERROR);
    }

    /**
     * Returns the host/namespace/name id of a pack reference — what the $pack argument of the
     * call, scenario and state helpers (?pack=) takes — read as mockly reads it: a first
     * segment is the registry host only if it contains a "." or ":" or is "localhost";
     * otherwise $defaultHost, else MOCKLY_DEFAULT_REGISTRY_HOST, else DEFAULT_REGISTRY_HOST.
     * The tag is dropped: "acme/api:^1.0.0" is "mockly-packs.dever.dk/acme/api".
     *
     * @throws \InvalidArgumentException for a reference that is not [host/]namespace/name[:tag]
     */
    public static function packId(string $ref, ?string $defaultHost = null): string
    {
        if ($defaultHost === null) {
            $env = trim((string) getenv('MOCKLY_DEFAULT_REGISTRY_HOST'));
            $defaultHost = $env !== '' ? $env : self::DEFAULT_REGISTRY_HOST;
        }
        $raw = trim($ref);
        $hash = strpos($raw, '#');
        if ($hash !== false) {
            $raw = substr($raw, 0, $hash);
        }
        $segs = explode('/', $raw);
        $host = $defaultHost;
        if (str_contains($segs[0], '.') || str_contains($segs[0], ':') || $segs[0] === 'localhost') {
            $host = array_shift($segs);
        }
        if (count($segs) !== 2) {
            throw new \InvalidArgumentException("pack reference \"{$ref}\" must be [host/]namespace/name[:tag]");
        }
        [$namespace, $name] = $segs;
        $colon = strrpos($name, ':');
        if ($colon !== false) {
            if ($colon === strlen($name) - 1) {
                throw new \InvalidArgumentException("pack reference \"{$ref}\" has an empty tag");
            }
            $name = substr($name, 0, $colon);
        }
        foreach ([$namespace, $name] as $seg) {
            if (strlen($seg) > 128 || preg_match('/^[a-z0-9]+(?:[._-][a-z0-9]+)*$/D', $seg) !== 1) {
                throw new \InvalidArgumentException("pack reference \"{$ref}\": invalid namespace or name \"{$seg}\"");
            }
        }

        return "{$host}/{$namespace}/{$name}";
    }
}
