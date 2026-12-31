package io.mockly.driver.kotlin

import io.mockly.driver.MocklyConfig
import io.mockly.driver.MocklyServer
import io.mockly.driver.PackEntry
import io.mockly.driver.model.Scenario
import java.nio.file.Path

/**
 * Kotlin builder backing the [mocklyConfig] DSL function. Mirrors [MocklyConfig.Builder]
 * with mutable properties instead of fluent setters, so unset values fall back to the
 * same defaults as the Java builder.
 */
class MocklyConfigDsl internal constructor() {
    /** Explicit path to the mockly binary. If null, auto-resolved. */
    var binaryPath: String? = null

    /** Fixed HTTP mock port. Leave at 0 to pick a free port automatically. */
    var httpPort: Int = 0

    /** Fixed management API port. Leave at 0 to pick a free port automatically. */
    var apiPort: Int = 0

    /** Mockly version to download if not already present. Defaults to [MocklyConfig.Builder]'s own default. */
    var version: String? = null

    /** Directory to search for / install the binary. Defaults to {@code ./bin}. */
    var binDir: String? = null

    /** How long to wait for the server to be ready, in milliseconds. */
    var startupTimeoutMs: Int? = null

    /**
     * The project's `mockly.lock`: copied next to the generated config before start (when it
     * exists), so the versions it pins are used.
     */
    var lockFile: Path? = null

    /** Write a changed lock back to [lockFile] after start. Off by default. */
    var updateLock: Boolean = false

    /** Pass `--frozen-lockfile`: fail unless the lock pins exactly the declared packs. */
    var frozenLockfile: Boolean = false

    /** Pass `--offline`: packs come from the lock and the local cache only. */
    var offline: Boolean = false

    /** Pass `--deny-yanked`: fail instead of warning when a pack version in use was yanked. */
    var denyYanked: Boolean = false

    private val extraArgs = mutableListOf<String>()
    private val scenarios = mutableListOf<Scenario>()
    private val packs = mutableListOf<PackEntry>()
    private val registryTokens = linkedMapOf<String, String>()

    /**
     * Adds a mock pack: a reference as in a `packs:` entry's `ref`, e.g.
     * `registry.example.com/acme/payments:^1.0.0`.
     */
    fun pack(ref: String) {
        pack(PackEntry.of(ref))
    }

    /**
     * Adds a mock pack with remaps or capabilities:
     * ```kotlin
     * pack("registry.example.com/acme/hooks:^1.0.0") {
     *     portOffset = 100
     *     pathPrefix = "/hooks"
     *     allow(PackEntry.WEBHOOKS)
     * }
     * ```
     * @throws IllegalArgumentException for an entry mockly would refuse (see [PackEntry.validate])
     */
    fun pack(ref: String, block: PackEntryDsl.() -> Unit) {
        pack(PackEntryDsl(ref).apply(block).build())
    }

    /** Adds a [PackEntry] built elsewhere. */
    fun pack(entry: PackEntry) {
        entry.validate()
        packs += entry
    }

    /** Sets a registry's bearer token as `MOCKLY_REGISTRY_TOKEN_<HOST>` on the mockly process only. */
    fun registryToken(host: String, token: String) {
        registryTokens[host] = token
    }

    /** Adds a single extra CLI argument passed to `mockly start`. */
    fun extraArg(arg: String) {
        extraArgs += arg
    }

    /** Adds a [Scenario] built elsewhere to the startup config. */
    fun scenario(scenario: Scenario) {
        scenarios += scenario
    }

    /** Builds and adds a [Scenario] using the [scenario] DSL function. */
    fun scenario(id: String, name: String, block: ScenarioDsl.() -> Unit = {}) {
        scenarios += ScenarioDsl(id, name).apply(block).build()
    }

    internal fun toConfig(): MocklyConfig {
        val builder = MocklyConfig.builder()
        binaryPath?.let { builder.binaryPath(it) }
        builder.httpPort(httpPort)
        builder.apiPort(apiPort)
        version?.let { builder.version(it) }
        binDir?.let { builder.binDir(it) }
        startupTimeoutMs?.let { builder.startupTimeoutMs(it) }
        extraArgs.forEach { builder.extraArg(it) }
        builder.scenarios(scenarios)
        builder.packEntries(packs)
        lockFile?.let { builder.lockFile(it) }
        builder.updateLock(updateLock)
        builder.frozenLockfile(frozenLockfile)
        builder.offline(offline)
        builder.denyYanked(denyYanked)
        builder.registryTokens(registryTokens)
        return builder.build()
    }
}

/** Builder for one `packs:` entry, used by [MocklyConfigDsl.pack]. */
class PackEntryDsl internal constructor(private val ref: String) {
    /** Added to every port the pack binds (0–65534). */
    var portOffset: Int = 0

    /** Confines the paths the pack serves to this prefix, such as `/orders`. */
    var pathPrefix: String? = null

    private val allow = mutableListOf<String>()

    /**
     * Grants the pack capabilities: [PackEntry.WEBHOOKS], [PackEntry.SNMP_TRAPS],
     * [PackEntry.LOCAL_NETWORK], [PackEntry.GLOBAL_FAULTS].
     */
    fun allow(vararg capabilities: String) {
        allow += capabilities
    }

    internal fun build(): PackEntry {
        var entry = PackEntry.of(ref).withPortOffset(portOffset).withAllow(*allow.toTypedArray())
        pathPrefix?.let { entry = entry.withPathPrefix(it) }
        return entry
    }
}

/**
 * The `host/namespace/name` id of a pack reference, for the `pack` argument of the call,
 * scenario and state helpers: [PackEntry.packId], which resolves a reference without a host
 * against `MOCKLY_DEFAULT_REGISTRY_HOST`, else `mockly-packs.dever.dk`.
 */
fun packId(ref: String): String = PackEntry.packId(ref)

/**
 * Builds a [MocklyConfig] using a Kotlin DSL, e.g.:
 * ```kotlin
 * val config = mocklyConfig {
 *     httpPort = 8080
 *     scenario("maintenance", "Maintenance mode") {
 *         patch("get-user") { status = 503 }
 *     }
 * }
 * ```
 */
fun mocklyConfig(block: MocklyConfigDsl.() -> Unit = {}): MocklyConfig =
    MocklyConfigDsl().apply(block).toConfig()

/**
 * Starts (or reuses, via [MocklyServer.ensure]) a Mockly server configured with the
 * [mocklyConfig] DSL. Equivalent to `MocklyServer.ensure(mocklyConfig(block))`.
 */
fun mocklyServer(block: MocklyConfigDsl.() -> Unit = {}): MocklyServer =
    MocklyServer.ensure(mocklyConfig(block))
