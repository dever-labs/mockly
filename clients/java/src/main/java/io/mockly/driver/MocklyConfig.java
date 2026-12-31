package io.mockly.driver;

import java.nio.file.Path;
import java.util.ArrayList;
import java.util.Collections;
import java.util.LinkedHashMap;
import java.util.List;
import java.util.Map;

import io.mockly.driver.model.Scenario;

/**
 * Configuration for starting a MocklyServer instance.
 */
public class MocklyConfig {
    private final String binaryPath;
    private final int httpPort;
    private final int apiPort;
    private final String version;
    private final String binDir;
    private final int startupTimeoutMs;
    private final List<String> extraArgs;
    private final List<Scenario> scenarios;
    private final List<PackEntry> packs;
    private final Path lockFile;
    private final boolean updateLock;
    private final boolean frozenLockfile;
    private final boolean offline;
    private final boolean denyYanked;
    private final Map<String, String> registryTokens;

    private MocklyConfig(Builder builder) {
        this.binaryPath = builder.binaryPath;
        this.httpPort = builder.httpPort;
        this.apiPort = builder.apiPort;
        this.version = builder.version;
        this.binDir = builder.binDir;
        this.startupTimeoutMs = builder.startupTimeoutMs;
        this.extraArgs = builder.extraArgs;
        this.scenarios = Collections.unmodifiableList(new ArrayList<>(builder.scenarios));
        this.packs = Collections.unmodifiableList(new ArrayList<>(builder.packs));
        this.lockFile = builder.lockFile;
        this.updateLock = builder.updateLock;
        this.frozenLockfile = builder.frozenLockfile;
        this.offline = builder.offline;
        this.denyYanked = builder.denyYanked;
        this.registryTokens = Collections.unmodifiableMap(new LinkedHashMap<>(builder.registryTokens));
    }

    /**
     * Explicit path to the mockly binary. If null, auto-resolved.
     * @return explicit binary path, or {@code null}
     */
    public String getBinaryPath() { return binaryPath; }

    /**
     * HTTP mock port. 0 = pick a free port.
     * @return HTTP mock port
     */
    public int getHttpPort() { return httpPort; }

    /**
     * Management API port. 0 = pick a free port.
     * @return management API port
     */
    public int getApiPort() { return apiPort; }

    /**
     * Mockly version to download if not present.
     * @return version string
     */
    public String getVersion() { return version; }

    /**
     * Directory to search for / install the binary. Defaults to {@code ./bin}.
     * @return binary directory path
     */
    public String getBinDir() { return binDir; }

    /**
     * How long to wait for the server to be ready, in milliseconds. Default 10000.
     * @return startup timeout in milliseconds
     */
    public int getStartupTimeoutMs() { return startupTimeoutMs; }

    /**
     * Additional CLI arguments passed to {@code mockly start}.
     * @return extra arguments list
     */
    public List<String> getExtraArgs() { return extraArgs; }

    /**
     * Scenarios to include in the startup config.
     * @return list of scenarios
     */
    public List<Scenario> getScenarios() { return scenarios; }

    /**
     * Mock pack references ({@code [host/]namespace/name[:tag]}, the {@code ref} of a
     * {@code packs:} entry) written to the generated config, of every pack added.
     * @return pack references
     */
    public List<String> getPacks() {
        List<String> refs = new ArrayList<>();
        for (PackEntry p : packs) {
            refs.add(p.getRef());
        }
        return Collections.unmodifiableList(refs);
    }

    /**
     * The {@code packs:} entries written to the generated config, with their remaps and
     * capabilities, in the order they were added.
     * @return pack entries
     */
    public List<PackEntry> getPackEntries() { return packs; }

    /**
     * The project's {@code mockly.lock}, copied next to the generated config before start.
     * @return lock file path, or {@code null}
     */
    public Path getLockFile() { return lockFile; }

    /**
     * Whether a changed lock is written back to {@link #getLockFile()} after start.
     * @return true to write the lock back
     */
    public boolean isUpdateLock() { return updateLock; }

    /**
     * Whether {@code --frozen-lockfile} is passed.
     * @return true for {@code --frozen-lockfile}
     */
    public boolean isFrozenLockfile() { return frozenLockfile; }

    /**
     * Whether {@code --offline} is passed.
     * @return true for {@code --offline}
     */
    public boolean isOffline() { return offline; }

    /**
     * Whether {@code --deny-yanked} is passed.
     * @return true for {@code --deny-yanked}
     */
    public boolean isDenyYanked() { return denyYanked; }

    /**
     * Registry host to bearer token, set as {@code MOCKLY_REGISTRY_TOKEN_<HOST>} on the
     * mockly process only.
     * @return registry tokens by host
     */
    public Map<String, String> getRegistryTokens() { return registryTokens; }

    public static Builder builder() {
        return new Builder();
    }

    public static class Builder {
        private String binaryPath;
        private int httpPort = 0;
        private int apiPort = 0;
        private String version = MocklyInstaller.DEFAULT_VERSION;
        private String binDir = "bin";
        private int startupTimeoutMs = 10_000;
        private final List<String> extraArgs = new ArrayList<>();
        private final List<Scenario> scenarios = new ArrayList<>();
        private final List<PackEntry> packs = new ArrayList<>();
        private Path lockFile;
        private boolean updateLock;
        private boolean frozenLockfile;
        private boolean offline;
        private boolean denyYanked;
        private final Map<String, String> registryTokens = new LinkedHashMap<>();

        public Builder binaryPath(String binaryPath) {
            this.binaryPath = binaryPath;
            return this;
        }

        /**
         * Fixed HTTP mock port. Omit (or set 0) to pick a free port automatically.
         * @param httpPort port number, or 0 for automatic
         * @return this builder
         */
        public Builder httpPort(int httpPort) {
            this.httpPort = httpPort;
            return this;
        }

        /**
         * Fixed management API port. Omit (or set 0) to pick a free port automatically.
         * @param apiPort port number, or 0 for automatic
         * @return this builder
         */
        public Builder apiPort(int apiPort) {
            this.apiPort = apiPort;
            return this;
        }

        public Builder version(String version) {
            this.version = version;
            return this;
        }

        public Builder binDir(String binDir) {
            this.binDir = binDir;
            return this;
        }

        /**
         * How long to wait for the server to be ready, in milliseconds (default 10000). It must
         * be positive: {@link #build()} fails otherwise.
         * @param startupTimeoutMs startup timeout in milliseconds
         * @return this builder
         */
        public Builder startupTimeoutMs(int startupTimeoutMs) {
            this.startupTimeoutMs = startupTimeoutMs;
            return this;
        }

        public Builder extraArg(String arg) {
            extraArgs.add(arg);
            return this;
        }

        public Builder scenario(Scenario scenario) {
            scenarios.add(scenario);
            return this;
        }

        public Builder scenarios(List<Scenario> scenarios) {
            this.scenarios.addAll(scenarios);
            return this;
        }

        /**
         * Adds a mock pack: a reference as in a {@code packs:} entry's {@code ref}. A pack's
         * mocks are served on the ports the pack declares.
         * @param ref pack reference, e.g. {@code registry.example.com/acme/payments:^1.0.0}
         * @return this builder
         */
        public Builder pack(String ref) {
            return pack(PackEntry.of(ref));
        }

        /**
         * Adds a mock pack with remaps or capabilities, e.g.
         * {@code PackEntry.of(ref).withPortOffset(100).withAllow(PackEntry.WEBHOOKS)}. A pack's
         * mocks are served on the ports the pack declares, plus its port offset.
         * @param entry pack entry
         * @return this builder
         * @throws IllegalArgumentException for an entry mockly would refuse (see {@link PackEntry#validate()})
         */
        public Builder pack(PackEntry entry) {
            entry.validate();
            packs.add(entry);
            return this;
        }

        public Builder packs(List<String> refs) {
            for (String ref : refs) {
                pack(ref);
            }
            return this;
        }

        /**
         * Adds mock packs with remaps or capabilities (see {@link #pack(PackEntry)}).
         * @param entries pack entries
         * @return this builder
         */
        public Builder packEntries(List<PackEntry> entries) {
            for (PackEntry entry : entries) {
                pack(entry);
            }
            return this;
        }

        /**
         * The project's {@code mockly.lock}: copied next to the generated config before
         * start, so the versions it pins are used. Starting fails when it does not exist,
         * unless {@link #updateLock(boolean)} is set (the write-back then creates it).
         * @param lockFile lock file path
         * @return this builder
         */
        public Builder lockFile(Path lockFile) {
            this.lockFile = lockFile;
            return this;
        }

        public Builder lockFile(String lockFile) {
            return lockFile(lockFile == null ? null : Path.of(lockFile));
        }

        /**
         * Write the lock Mockly ended up with back to the lock file (only when it changed),
         * which {@link #build()} requires. Off by default, so tests never rewrite a committed lock on their own.
         * @param updateLock true to write the lock back
         * @return this builder
         */
        public Builder updateLock(boolean updateLock) {
            this.updateLock = updateLock;
            return this;
        }

        /**
         * Pass {@code --frozen-lockfile}: fail unless the lock pins exactly the declared packs.
         * @param frozenLockfile true for {@code --frozen-lockfile}
         * @return this builder
         */
        public Builder frozenLockfile(boolean frozenLockfile) {
            this.frozenLockfile = frozenLockfile;
            return this;
        }

        /**
         * Pass {@code --offline}: packs come from the lock and the local cache only.
         * @param offline true for {@code --offline}
         * @return this builder
         */
        public Builder offline(boolean offline) {
            this.offline = offline;
            return this;
        }

        /**
         * Pass {@code --deny-yanked}: fail instead of warning when a pack version in use was
         * yanked. It needs the network, so {@link #build()} fails when it is combined with
         * {@link #offline(boolean)}.
         * @param denyYanked true for {@code --deny-yanked}
         * @return this builder
         */
        public Builder denyYanked(boolean denyYanked) {
            this.denyYanked = denyYanked;
            return this;
        }

        /**
         * A bearer token for a registry, set as {@code MOCKLY_REGISTRY_TOKEN_<HOST>} (see
         * {@link RegistryTokens#envVarName(String)}) on the mockly process only.
         * @param host registry {@code host[:port]}
         * @param token bearer token
         * @return this builder
         */
        public Builder registryToken(String host, String token) {
            registryTokens.put(host, token);
            return this;
        }

        public Builder registryTokens(Map<String, String> tokens) {
            registryTokens.putAll(tokens);
            return this;
        }

        /**
         * Builds the config.
         * @return the config
         * @throws IllegalStateException for {@code offline} with {@code denyYanked}, which mockly
         *     refuses, a non-positive {@code startupTimeoutMs}, or {@code updateLock} without a
         *     {@code lockFile}
         */
        public MocklyConfig build() {
            if (offline && denyYanked) {
                throw new IllegalStateException("denyYanked can't be combined with offline: "
                        + "--deny-yanked reads each pack's yank state from the registry");
            }
            if (startupTimeoutMs <= 0) {
                throw new IllegalStateException("startupTimeoutMs must be positive, got " + startupTimeoutMs);
            }
            if (updateLock && lockFile == null) {
                throw new IllegalStateException("updateLock needs a lockFile to write the lock back to");
            }
            return new MocklyConfig(this);
        }
    }
}
