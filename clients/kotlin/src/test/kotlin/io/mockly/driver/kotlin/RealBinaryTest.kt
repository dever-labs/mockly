package io.mockly.driver.kotlin

import io.mockly.driver.PackEntry
import io.mockly.driver.RegistryTokens
import kotlinx.coroutines.runBlocking
import org.junit.jupiter.api.Tag
import org.junit.jupiter.api.Test
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable
import org.junit.jupiter.api.io.TempDir
import java.io.IOException
import java.net.ServerSocket
import java.net.URI
import java.net.http.HttpClient
import java.net.http.HttpRequest
import java.net.http.HttpResponse
import java.nio.file.Files
import java.nio.file.Path
import java.time.Duration
import kotlin.test.assertEquals
import kotlin.test.assertFailsWith
import kotlin.test.assertFalse
import kotlin.test.assertTrue
import kotlin.test.fail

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

    /**
     * A pack published to a local `mockly registry serve`, pulled in through the DSL with a port
     * offset, a path prefix and allow, and its scenario and state driven through the suspending
     * pack overloads.
     */
    @Test
    fun `serves a pack and drives its scenario and state`(@TempDir dir: Path) = runBlocking {
        val bin = System.getenv("MOCKLY_BINARY")
        val regPort = freePort()
        val servedPort = freePort()
        val host = "localhost:$regPort"
        val token = "e2e-registry-token"

        Files.writeString(
            dir.resolve("registry.yaml"),
            "listen: \"127.0.0.1:$regPort\"\nstorage: '${dir.resolve("storage")}'\n" +
                "tokens:\n  - name: e2e\n    env: E2E_REGISTRY_TOKEN\n    publish: [\"*\"]\n",
        )
        val registryLog = dir.resolve("registry.log")
        val registry = ProcessBuilder(bin, "registry", "serve", "--config", dir.resolve("registry.yaml").toString())
            .redirectErrorStream(true).redirectOutput(registryLog.toFile())
            .apply { environment()["E2E_REGISTRY_TOKEN"] = token }
            .start()
        try {
            val deadline = System.nanoTime() + Duration.ofSeconds(15).toNanos()
            while (!ready("http://127.0.0.1:$regPort/readyz")) {
                if (System.nanoTime() > deadline || !registry.isAlive) fail("registry not ready: ${Files.readString(registryLog)}")
                Thread.sleep(100)
            }

            // The pack declares servedPort - 7; the entry's offset moves it to servedPort.
            val src = Files.createDirectories(dir.resolve("src"))
            Files.writeString(src.resolve("pack.yaml"), "description: kotlin driver e2e pack\n")
            Files.writeString(
                src.resolve("mockly.yaml"),
                """
                |protocols:
                |  http:
                |    enabled: true
                |    port: ${servedPort - 7}
                |    mocks:
                |      - id: hello
                |        request: {method: GET, path: /hello}
                |        response: {status: 200, body: 'from-pack{{state "mode"}}'}
                |scenarios:
                |  - id: down
                |    name: Down
                |    patches:
                |      - mock_id: hello
                |        status: 503
                |        body: pack-down
                |""".trimMargin(),
            )
            val pub = ProcessBuilder(bin, "publish", src.toString(), "-t", "$host/acme/hello:1.0.0")
                .redirectErrorStream(true)
                .apply { environment()[RegistryTokens.envVarName(host)] = token }
                .start()
            val pubOut = String(pub.inputStream.readAllBytes())
            assertEquals(0, pub.waitFor(), "mockly publish: $pubOut")

            val ref = "$host/acme/hello:^1.0.0"
            val server = mocklyServerSuspending {
                binaryPath = bin
                pack(ref) {
                    portOffset = 7
                    pathPrefix = "/p"
                    allow(PackEntry.WEBHOOKS)
                }
            }
            try {
                val hello = "http://127.0.0.1:$servedPort/p/hello"
                fun hit() = get(hello).let { "${it.statusCode()} ${it.body()}" }
                val pack = packId(ref)
                assertEquals("$host/acme/hello", pack)
                assertEquals("200 from-pack", hit())

                // The pack's own state namespace, not the local one.
                server.setStateSuspending(mapOf("mode" to "-on"), pack)
                assertEquals("200 from-pack-on", hit())
                assertEquals("-on", server.getStateSuspending(pack)["mode"])
                assertFalse(server.getStateSuspending(null).containsKey("mode"))

                // The pack's scenario.
                assertEquals("Down", server.getScenarioSuspending("down", pack).name)
                server.activateScenarioSuspending("down", pack)
                assertEquals("503 pack-down", hit())
                server.deactivateScenarioSuspending("down", pack)
                assertEquals("200 from-pack-on", hit())

                server.deleteStateSuspending("mode", pack)
                assertEquals("200 from-pack", hit())
            } finally {
                server.stopSuspending()
            }
        } finally {
            registry.destroy()
            registry.waitFor()
        }
        Unit
    }

    private fun ready(url: String): Boolean = try {
        http.send(HttpRequest.newBuilder(URI.create(url)).GET().build(), HttpResponse.BodyHandlers.discarding())
            .statusCode() == 200
    } catch (e: IOException) {
        false
    }

    private fun freePort(): Int = ServerSocket(0).use { it.localPort }
}
