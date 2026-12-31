package io.mockly.driver;

import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.Objects;
import java.util.regex.Pattern;

/**
 * One {@code packs:} entry: a pack reference plus its remaps ({@code port_offset},
 * {@code path_prefix}) and the capabilities it is granted ({@code allow}). Immutable; the
 * {@code with...} methods return a changed copy:
 *
 * <pre>{@code
 * PackEntry.of("registry.example.com/acme/hooks:^1.0.0")
 *         .withPortOffset(100)
 *         .withPathPrefix("/hooks")
 *         .withAllow(PackEntry.WEBHOOKS);
 * }</pre>
 *
 * A plain reference given to {@link MocklyConfig.Builder#pack(String)} is an entry with only
 * the reference.
 */
public final class PackEntry {
    /** The registry a pack reference without a host resolves against, unless {@code MOCKLY_DEFAULT_REGISTRY_HOST} says otherwise. */
    public static final String DEFAULT_REGISTRY_HOST = "mockly-packs.dever.dk";

    /** Lets the pack's webhooks fire, to public addresses only. */
    public static final String WEBHOOKS = "webhooks";
    /** Lets the pack send its SNMP traps, to public addresses only. */
    public static final String SNMP_TRAPS = "snmp-traps";
    /** Lets allowed webhooks and SNMP traps also reach this machine and private addresses; needs {@link #WEBHOOKS} or {@link #SNMP_TRAPS}. */
    public static final String LOCAL_NETWORK = "local-network";
    /** Keeps protocol-wide faults in the pack's scenarios. */
    public static final String GLOBAL_FAULTS = "global-faults";

    private static final List<String> CAPABILITIES = List.of(WEBHOOKS, LOCAL_NETWORK, GLOBAL_FAULTS, SNMP_TRAPS);
    private static final Pattern PREFIX_SEGMENT = Pattern.compile("[A-Za-z0-9._~-]+");
    private static final Pattern PACK_SEGMENT = Pattern.compile("[a-z0-9]+(?:[._-][a-z0-9]+)*");

    private final String ref;
    private final int portOffset;
    private final String pathPrefix;
    private final List<String> allow;

    private PackEntry(String ref, int portOffset, String pathPrefix, List<String> allow) {
        this.ref = Objects.requireNonNull(ref, "ref");
        this.portOffset = portOffset;
        this.pathPrefix = pathPrefix;
        this.allow = Collections.unmodifiableList(new ArrayList<>(allow));
    }

    /**
     * An entry for {@code ref} ({@code [host/]namespace/name[:tag]}) without remaps or capabilities.
     * @param ref pack reference
     * @return the entry
     */
    public static PackEntry of(String ref) {
        return new PackEntry(ref, 0, null, List.of());
    }

    /**
     * Adds {@code portOffset} (0–65534) to every port the pack binds.
     * @param portOffset port offset
     * @return a copy with the offset
     */
    public PackEntry withPortOffset(int portOffset) {
        return new PackEntry(ref, portOffset, pathPrefix, allow);
    }

    /**
     * Confines the paths the pack serves to {@code pathPrefix}, such as {@code /orders}.
     * @param pathPrefix path prefix
     * @return a copy with the prefix
     */
    public PackEntry withPathPrefix(String pathPrefix) {
        return new PackEntry(ref, portOffset, pathPrefix, allow);
    }

    /**
     * Grants the pack {@code capabilities} ({@link #WEBHOOKS}, {@link #SNMP_TRAPS},
     * {@link #LOCAL_NETWORK}, {@link #GLOBAL_FAULTS}), replacing any granted before.
     * @param capabilities capability names
     * @return a copy with the capabilities
     */
    public PackEntry withAllow(String... capabilities) {
        return new PackEntry(ref, portOffset, pathPrefix, Arrays.asList(capabilities));
    }

    /** @return the pack reference */
    public String getRef() { return ref; }

    /** @return the port offset (0 for none) */
    public int getPortOffset() { return portOffset; }

    /** @return the path prefix, or {@code null} */
    public String getPathPrefix() { return pathPrefix; }

    /** @return the granted capabilities */
    public List<String> getAllow() { return allow; }

    /**
     * Throws for what mockly would refuse in this entry, with mockly's own rules.
     * @throws IllegalArgumentException for an empty ref, a port offset outside 0–65534, a
     *     malformed path prefix, an unknown capability, or {@code local-network} alone
     */
    public void validate() {
        if (ref.trim().isEmpty()) {
            throw new IllegalArgumentException("pack entry: ref must not be empty");
        }
        if (portOffset < 0 || portOffset > 65534) {
            throw new IllegalArgumentException("pack " + ref + ": port_offset " + portOffset
                    + " is out of range: it is added to every port the pack binds, so it must be between 0 and 65534");
        }
        if (pathPrefix != null && !pathPrefix.isEmpty() && !isPathPrefix(pathPrefix)) {
            throw new IllegalArgumentException("pack " + ref + ": path_prefix \"" + pathPrefix
                    + "\": it must be one or more literal path segments such as \"/payments\" or \"/api/v2\""
                    + " (letters, digits, \"-\", \"_\", \".\" and \"~\" only)");
        }
        for (String a : allow) {
            if (!CAPABILITIES.contains(a)) {
                throw new IllegalArgumentException("pack " + ref + ": allow: unknown capability \"" + a
                        + "\" (known: " + String.join(", ", CAPABILITIES) + ")");
            }
        }
        if (allow.contains(LOCAL_NETWORK) && !allow.contains(WEBHOOKS) && !allow.contains(SNMP_TRAPS)) {
            throw new IllegalArgumentException("pack " + ref + ": allow: \"local-network\" only widens what the pack's"
                    + " webhooks and SNMP traps may reach, so it needs \"webhooks\" or \"snmp-traps\" as well");
        }
    }

    private static boolean isPathPrefix(String prefix) {
        if (!prefix.startsWith("/") || prefix.endsWith("/")) {
            return false;
        }
        for (String seg : prefix.substring(1).split("/", -1)) {
            if (seg.equals(".") || seg.equals("..") || !PREFIX_SEGMENT.matcher(seg).matches()) {
                return false;
            }
        }
        return true;
    }

    /**
     * Returns the {@code host/namespace/name} id of a pack reference — what the {@code pack}
     * argument of the call, scenario and state helpers ({@code ?pack=}) takes — read as mockly
     * reads it: a first segment is the registry host only if it contains a {@code .} or
     * {@code :} or is {@code localhost}; otherwise {@code MOCKLY_DEFAULT_REGISTRY_HOST}, else
     * {@link #DEFAULT_REGISTRY_HOST}. The tag is dropped: {@code acme/api:^1.0.0} is
     * {@code mockly-packs.dever.dk/acme/api}.
     *
     * @param ref pack reference
     * @return the pack id
     * @throws IllegalArgumentException for a reference that is not {@code [host/]namespace/name[:tag]}
     */
    public static String packId(String ref) {
        String env = System.getenv("MOCKLY_DEFAULT_REGISTRY_HOST");
        String host = env == null || env.trim().isEmpty() ? DEFAULT_REGISTRY_HOST : env.trim();
        return packId(ref, host);
    }

    /**
     * {@link #packId(String)} with the registry a reference without a host resolves against
     * given explicitly.
     *
     * @param ref pack reference
     * @param defaultHost registry host for a reference without one
     * @return the pack id
     */
    public static String packId(String ref, String defaultHost) {
        String raw = ref.trim();
        int hash = raw.indexOf('#');
        if (hash >= 0) {
            raw = raw.substring(0, hash);
        }
        List<String> segs = new ArrayList<>(Arrays.asList(raw.split("/", -1)));
        String host = defaultHost;
        String first = segs.get(0);
        if (first.contains(".") || first.contains(":") || first.equals("localhost")) {
            host = first;
            segs.remove(0);
        }
        if (segs.size() != 2) {
            throw new IllegalArgumentException("pack reference \"" + ref + "\" must be [host/]namespace/name[:tag]");
        }
        String namespace = segs.get(0);
        String name = segs.get(1);
        int colon = name.lastIndexOf(':');
        if (colon >= 0) {
            if (colon == name.length() - 1) {
                throw new IllegalArgumentException("pack reference \"" + ref + "\" has an empty tag");
            }
            name = name.substring(0, colon);
        }
        for (String seg : List.of(namespace, name)) {
            if (seg.length() > 128 || !PACK_SEGMENT.matcher(seg).matches()) {
                throw new IllegalArgumentException("pack reference \"" + ref + "\": invalid namespace or name \"" + seg + "\"");
            }
        }
        return host + "/" + namespace + "/" + name;
    }

    @Override
    public boolean equals(Object o) {
        if (this == o) return true;
        if (!(o instanceof PackEntry)) return false;
        PackEntry other = (PackEntry) o;
        return portOffset == other.portOffset && ref.equals(other.ref)
                && Objects.equals(pathPrefix, other.pathPrefix) && allow.equals(other.allow);
    }

    @Override
    public int hashCode() {
        return Objects.hash(ref, portOffset, pathPrefix, allow);
    }

    @Override
    public String toString() {
        return "PackEntry{ref=" + ref + ", portOffset=" + portOffset + ", pathPrefix=" + pathPrefix + ", allow=" + allow + "}";
    }
}
