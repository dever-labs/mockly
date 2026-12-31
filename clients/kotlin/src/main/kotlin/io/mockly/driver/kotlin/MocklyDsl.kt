package io.mockly.driver.kotlin

import io.mockly.driver.MocklyConfig
import io.mockly.driver.MocklyServer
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
    private val packs = mutableListOf<String>()
    private val registryTokens = linkedMapOf<String, String>()

    /**
     * Adds a mock pack: a reference as in a `packs:` entry's `ref`, e.g.
     * `registry.example.com/acme/payments:^1.0.0`.
     */
    fun pack(ref: String) {
        packs += ref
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
        builder.packs(packs)
        lockFile?.let { builder.lockFile(it) }
        builder.updateLock(updateLock)
        builder.frozenLockfile(frozenLockfile)
        builder.offline(offline)
        builder.denyYanked(denyYanked)
        builder.registryTokens(registryTokens)
        return builder.build()
    }
}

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
