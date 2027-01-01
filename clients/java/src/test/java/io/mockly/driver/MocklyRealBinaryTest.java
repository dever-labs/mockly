package io.mockly.driver;

import io.mockly.driver.model.ActiveScenariosResponse;
import io.mockly.driver.model.CallSummary;
import io.mockly.driver.model.FaultConfig;
import io.mockly.driver.model.Mock;
import io.mockly.driver.model.MockRequest;
import io.mockly.driver.model.MockResponse;
import io.mockly.driver.model.Scenario;
import io.mockly.driver.model.ScenarioPatch;
import org.junit.jupiter.api.Tag;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.condition.EnabledIfEnvironmentVariable;

import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.time.Duration;
import java.util.List;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.*;

/**
 * Drives a real mockly binary (the one {@code MOCKLY_BINARY} names; CI builds it from this
 * checkout), so the config the driver writes is parsed by mockly itself and every call goes
 * to its real management API. Skipped when {@code MOCKLY_BINARY} is not set; run only these
 * with {@code mvn test -Dgroups=real-binary}.
 */
@Tag("real-binary")
@EnabledIfEnvironmentVariable(named = "MOCKLY_BINARY", matches = ".+")
class MocklyRealBinaryTest {

    /** A JSON body that needs quoting in YAML: quotes, a backslash, a line break, a tab, emoji. */
    private static final String BOOT_BODY = "{\"error\": \"it's down \uD83C\uDF89\", \"path\": \"C:\\\\tmp\"}\nline two\tend \uD834\uDD1E";

    private final HttpClient http = HttpClient.newHttpClient();

    private HttpResponse<String> hit(MocklyServer server, String path) throws Exception {
        return http.send(HttpRequest.newBuilder(URI.create(server.httpBase + path)).GET().build(),
                HttpResponse.BodyHandlers.ofString());
    }

    @Test
    void fullLifecycleAgainstARealBinary() throws Exception {
        MocklyConfig config = MocklyConfig.builder()
                .binaryPath(System.getenv("MOCKLY_BINARY"))
                .scenario(Scenario.builder("boot", "Boot 'scenario' \uD83D\uDE80")
                        .description("from the generated config")
                        .patch(ScenarioPatch.builder("ping")
                                .status(503)
                                .body(BOOT_BODY)
                                .header("X-Reason", "maintenance: planned")
                                .build())
                        .build())
                .build();

        MocklyServer server = MocklyServer.create(config);
        try {
            // The startup scenario came through the generated YAML intact.
            List<Scenario> scenarios = server.listScenarios();
            assertEquals(1, scenarios.size(), scenarios.toString());
            Scenario boot = scenarios.get(0);
            assertEquals("boot", boot.getId());
            assertEquals("Boot 'scenario' \uD83D\uDE80", boot.getName());
            assertEquals("from the generated config", boot.getDescription());
            assertEquals(BOOT_BODY, boot.getPatches().get(0).getBody());
            assertEquals("maintenance: planned", boot.getPatches().get(0).getHeaders().get("X-Reason"));

            // A mock added through the API serves on the HTTP port.
            server.addMock(Mock.builder("ping",
                    MockRequest.builder("GET", "/ping").build(),
                    MockResponse.builder(200).body("pong").header("X-Mock", "yes").build()).build());
            List<Mock> mocks = server.listMocks();
            assertEquals(1, mocks.size());
            assertEquals("/ping", mocks.get(0).getRequest().getPath());

            HttpResponse<String> resp = hit(server, "/ping");
            assertEquals(200, resp.statusCode());
            assertEquals("pong", resp.body());
            assertEquals("yes", resp.headers().firstValue("X-Mock").orElse(null));

            CallSummary waited = server.waitForCalls("ping", 1, Duration.ofSeconds(5));
            assertEquals(1, waited.getCount());
            CallSummary calls = server.getCalls("ping");
            assertEquals("ping", calls.getMockId());
            assertEquals(1, calls.getCount());
            assertEquals("/ping", calls.getCalls().get(0).getPath());
            assertEquals(1, server.getLogsCount("ping"));

            // The startup scenario patches the mock once activated.
            server.activateScenario("boot");
            ActiveScenariosResponse active = server.listActiveScenarios();
            assertEquals(List.of("boot"), active.getActive());
            resp = hit(server, "/ping");
            assertEquals(503, resp.statusCode());
            assertEquals(BOOT_BODY, resp.body());
            assertEquals("maintenance: planned", resp.headers().firstValue("X-Reason").orElse(null));
            server.deactivateScenario("boot");
            assertEquals(200, hit(server, "/ping").statusCode());

            // A scenario created at runtime.
            Scenario created = server.createScenario(Scenario.builder("teapot", "Teapot")
                    .patch(ScenarioPatch.builder("ping").status(418).build()).build());
            assertEquals("teapot", created.getId());
            server.activateScenario("teapot");
            assertEquals(418, hit(server, "/ping").statusCode());
            server.deactivateScenario("teapot");

            // A fault, then clearing it.
            server.setFault(FaultConfig.builder(true).status(502).build());
            assertEquals(502, hit(server, "/ping").statusCode());
            server.clearFault();
            assertEquals(200, hit(server, "/ping").statusCode());

            // State.
            assertEquals("v1", server.setState(Map.of("k1", "v1")).get("k1"));
            assertEquals("v1", server.getState().get("k1"));
            server.deleteState("k1");
            assertFalse(server.getState().containsKey("k1"));

            // Reset drops the runtime mock and the recorded calls.
            server.reset();
            assertTrue(server.listMocks().isEmpty(), "reset should remove the runtime mocks");
            assertEquals(0, server.getLogsCount());
        } finally {
            server.stop();
        }

        // Stopped: the management API no longer answers.
        assertThrows(IOException.class, () -> http.send(
                HttpRequest.newBuilder(URI.create(server.apiBase + "/api/protocols")).GET().build(),
                HttpResponse.BodyHandlers.ofString()));
    }

    @Test
    void aConfigMocklyRejectsFailsFastWithItsError() {
        // An extra argument mockly doesn't know: it exits at once, and that is not retried.
        MocklyConfig config = MocklyConfig.builder()
                .binaryPath(System.getenv("MOCKLY_BINARY"))
                .extraArg("--no-such-flag")
                .build();
        IOException e = assertThrows(IOException.class, () -> MocklyServer.create(config).stop());
        assertTrue(e.getMessage().contains("no-such-flag"), e.getMessage());
    }
}
