package io.mockly.driver.kotlin

import kotlinx.coroutines.runBlocking
import org.junit.jupiter.api.Tag
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable
import java.io.IOException
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.time.Duration
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertTrue

/**
 * The DSL and the suspending wrappers against a real mockly binary (the one `MOCKLY_BINARY`
 * names; CI builds it from this checkout): the config [mocklyServerSuspending] writes is parsed
 * by mockly itself, and every call goes to its real management API. Skipped when
 * `MOCKLY_BINARY` is not set; run only these with `mvn test -Dgroups=real-binary`.
 */
@Tag("real-binary")
@EnabledIfEnvironmentVariable(named = "MOCKLY_BINARY", matches = ".+")
class RealBinaryTest {

    private val http = HttpClient.newHttpClient()

    private fun get(url: String): HttpResponse<String> =
        http.send(HttpRequest.newBuilder(URI.create(url)).GET().build(), HttpResponse.BodyHandlers.ofString())

    @Test
    fun `DSL and suspending wrappers drive a real binary`() = runBlocking {
        val bootBody = "{\"error\": \"it's down \uD83C\uDF89\", \"path\": \"C:\\\\tmp\"}\nline two"
        val server = mocklyServerSuspending {
            binaryPath = System.getenv("MOCKLY_BINARY")
            scenario("boot", "Boot scenario") {
                description = "from the DSL"
                patch("ping") {
                    status = 503
                    body = bootBody
                    header("X-Reason", "maintenance")
                }
            }
        }
        try {
            val boot = server.listScenariosSuspending().single()
            assertEquals("boot", boot.id)
            assertEquals(bootBody, boot.patches.single().body)

            server.addMockSuspending(mock("ping") {
                request("GET", "/ping")
                response(200) {
                    body = "pong"
                    header("X-Mock", "yes")
                }
            })
            assertEquals("/ping", server.listMocksSuspending().single().request.path)

            val resp = get("${server.httpBase}/ping")
            assertEquals(200, resp.statusCode())
            assertEquals("pong", resp.body())

            assertEquals(1, server.waitForCallsSuspending("ping", 1, Duration.ofSeconds(5)).count)
            assertEquals(1, server.getCallsSuspending("ping").count)

            server.activateScenarioSuspending("boot")
            assertEquals(listOf("boot"), server.listActiveScenariosSuspending().active)
            val patched = get("${server.httpBase}/ping")
            assertEquals(503, patched.statusCode())
            assertEquals(bootBody, patched.body())
            server.deactivateScenarioSuspending("boot")

            server.createScenarioSuspending(scenario("teapot", "Teapot") { patch("ping") { status = 418 } })
            server.activateScenarioSuspending("teapot")
            assertEquals(418, get("${server.httpBase}/ping").statusCode())
            server.deactivateScenarioSuspending("teapot")

            server.setFaultSuspending(faultConfig { status = 502 })
            assertEquals(502, get("${server.httpBase}/ping").statusCode())
            server.clearFaultSuspending()
            assertEquals(200, get("${server.httpBase}/ping").statusCode())

            server.resetSuspending()
            assertTrue(server.listMocksSuspending().isEmpty())
        } finally {
            server.stopSuspending()
        }
        assertFailsWith<IOException> { get("${server.apiBase}/api/protocols") }
        Unit
    }
}
