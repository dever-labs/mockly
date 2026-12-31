package io.mockly.driver.kotlin

import org.junit.jupiter.api.Test
import kotlin.test.assertEquals
import kotlin.test.assertTrue

class MocklyConfigDslTest {

    @Test
    fun `mocklyConfig applies defaults when block is empty`() {
        val config = mocklyConfig()

        assertEquals(0, config.httpPort)
        assertEquals(0, config.apiPort)
        assertTrue(config.extraArgs.isEmpty())
        assertTrue(config.scenarios.isEmpty())
    }

    @Test
    fun `mocklyConfig applies overrides`() {
        val config = mocklyConfig {
            httpPort = 8080
            apiPort = 8081
            binDir = "custom-bin"
            startupTimeoutMs = 5_000
            extraArg("--verbose")
            scenario("maintenance", "Maintenance mode") {
                patch("get-user") { status = 503 }
            }
        }

        assertEquals(8080, config.httpPort)
        assertEquals(8081, config.apiPort)
        assertEquals("custom-bin", config.binDir)
        assertEquals(5_000, config.startupTimeoutMs)
        assertEquals(listOf("--verbose"), config.extraArgs)
        assertEquals(1, config.scenarios.size)
        assertEquals("maintenance", config.scenarios[0].id)
    }

    @Test
    fun `mocklyConfig accepts a pre-built scenario`() {
        val maintenance = scenario("maintenance", "Maintenance mode")

        val config = mocklyConfig {
            scenario(maintenance)
        }

        assertEquals(listOf(maintenance), config.scenarios)
    }

    @Test
    fun `mocklyConfig applies pack options`() {
        val config = mocklyConfig {
            pack("registry.example.com/acme/payments:^1.0.0")
            lockFile = java.nio.file.Path.of("test/mockly.lock")
            updateLock = true
            frozenLockfile = true
            offline = true
            denyYanked = true
            registryToken("registry.example.com", "tok")
        }

        assertEquals(listOf("registry.example.com/acme/payments:^1.0.0"), config.packs)
        assertEquals(java.nio.file.Path.of("test/mockly.lock"), config.lockFile)
        assertTrue(config.isUpdateLock)
        assertTrue(config.isFrozenLockfile)
        assertTrue(config.isOffline)
        assertTrue(config.isDenyYanked)
        assertEquals(mapOf("registry.example.com" to "tok"), config.registryTokens)
    }

    @Test
    fun `mocklyConfig leaves pack options off by default`() {
        val config = mocklyConfig()

        assertTrue(config.packs.isEmpty())
        assertEquals(null, config.lockFile)
        assertTrue(!config.isUpdateLock && !config.isFrozenLockfile && !config.isOffline)
        assertTrue(config.registryTokens.isEmpty())
    }
}
