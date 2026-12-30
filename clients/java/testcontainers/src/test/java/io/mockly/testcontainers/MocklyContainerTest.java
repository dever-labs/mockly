package io.mockly.testcontainers;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import io.mockly.driver.model.CallEntry;
import io.mockly.driver.model.FaultConfig;
import io.mockly.driver.model.Mock;
import io.mockly.driver.model.MockRequest;
import io.mockly.driver.model.MockResponse;
import org.junit.jupiter.api.Test;

import com.sun.net.httpserver.HttpServer;

import java.io.IOException;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.util.ArrayList;
import java.util.List;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.assertEquals;
import static org.junit.jupiter.api.Assertions.assertSame;
import static org.junit.jupiter.api.Assertions.assertTrue;

class MocklyContainerTest {

    @Test
    void testDefaultImage() {
        MocklyContainer container = new MocklyContainer();

        assertEquals(MocklyContainer.DEFAULT_IMAGE, container.getDockerImageName());
    }

    @Test
    void testDefaultPorts() {
        assertEquals(8090, MocklyContainer.HTTP_PORT);
        assertEquals(9091, MocklyContainer.API_PORT);
    }

    @Test
    void testWithInlineConfig() {
        MocklyContainer container = new MocklyContainer();
        String yaml = "mockly:\n  api:\n    port: 9191\nprotocols:\n  http:\n    enabled: true\n    port: 8181\n";

        MocklyContainer returned = container.withInlineConfig(yaml);

        assertSame(container, returned);
        assertEquals(yaml, container.getConfiguredYaml());
    }

    @Test
    void testJsonSerializationMock() {
        Mock mock = Mock.builder(
                "hello",
                MockRequest.builder("GET", "/hello")
                        .header("Accept", "application/json")
                        .build(),
                MockResponse.builder(200)
                        .body("world")
                        .header("Content-Type", "text/plain")
                        .delay("50ms")
                        .build())
                .build();

        String json = MocklyContainer.toJson(mock);

        assertTrue(json.contains("\"id\":\"hello\""));
        assertTrue(json.contains("\"method\":\"GET\""));
        assertTrue(json.contains("\"path\":\"/hello\""));
        assertTrue(json.contains("\"status\":200"));
        assertTrue(json.contains("\"body\":\"world\""));
        assertTrue(json.contains("\"delay\":\"50ms\""));
    }

    @Test
    void testJsonSerializationFaultConfig() {
        FaultConfig faultConfig = FaultConfig.builder(true)
                .delay("200ms")
                .status(503)
                .errorRate(0.5)
                .build();

        String json = MocklyContainer.toJson(faultConfig);

        assertTrue(json.contains("\"enabled\":true"));
        assertTrue(json.contains("\"delay\":\"200ms\""));
        assertTrue(json.contains("\"status\":503"));
        assertTrue(json.contains("\"error_rate\":0.5"));
    }

    @Test
    void testWithQueryAddsPackOnlyWhenGiven() {
        assertEquals("/api/calls/http/m1?pack=reg.example.com%2Facme%2Fpay",
                MocklyContainer.withQuery("/api/calls/http/m1", "pack", "reg.example.com/acme/pay"));
        assertEquals("/api/calls/http/m1", MocklyContainer.withQuery("/api/calls/http/m1", "pack", null));
        assertEquals("/api/logs?matched_id=m1&pack=h%2Fn%2Fp",
                MocklyContainer.withQuery("/api/logs", "matched_id", "m1", "pack", "h/n/p"));
        assertEquals("/api/logs?pack=h%2Fn%2Fp",
                MocklyContainer.withQuery("/api/logs", "matched_id", null, "pack", "h/n/p"));
    }

    @Test
    void testCallEntriesParseMatchedSourceAndIgnoreUnknownFields() throws Exception {
        String json = "[{\"id\":\"c1\",\"timestamp\":\"t\",\"protocol\":\"http\",\"path\":\"/x\","
                + "\"duration_ms\":1,\"matched_id\":\"m1\",\"matched_source\":\"reg.example.com/acme/pay\","
                + "\"near_misses\":[{\"mock_id\":\"m2\",\"reason\":\"path\"}]}]";

        List<CallEntry> entries = MocklyContainer.parseCallEntries(json);

        assertEquals("m1", entries.get(0).getMatchedId());
        assertEquals("reg.example.com/acme/pay", entries.get(0).getMatchedSource());
    }

    @Test
    void testMocksParseWithFieldsThisClientDoesNotModel() throws Exception {
        // GET /api/mocks/http adds effective_path (and source, for a pack's
        // mock); a newer server may add more, nested ones included.
        String json = "[{\"id\":\"m1\",\"source\":\"reg.example.com/acme/pay\","
                + "\"request\":{\"method\":\"GET\",\"path\":\"/x\",\"new_request_field\":1},"
                + "\"response\":{\"status\":200,\"new_response_field\":{\"a\":1}},"
                + "\"effective_path\":\"/svc/x\",\"some_future_field\":true}]";

        List<Mock> mocks = MocklyContainer.parseMocks(json);

        assertEquals("m1", mocks.get(0).getId());
        assertEquals("/x", mocks.get(0).getRequest().getPath());
        assertEquals(200, mocks.get(0).getResponse().getStatus());
    }

    @Test
    void testEveryResponseDtoIgnoresUnknownFields() {
        int checked = 0;
        for (Class<?> nested : MocklyContainer.class.getDeclaredClasses()) {
            String name = nested.getSimpleName();
            if (name.endsWith("Dto") || name.endsWith("Response")) {
                JsonIgnoreProperties ann =
                        nested.getAnnotation(JsonIgnoreProperties.class);
                assertTrue(ann != null && ann.ignoreUnknown(), name + " must ignore unknown properties");
                checked++;
            }
        }
        assertTrue(checked >= 9, "checked " + checked + " DTOs");
    }

    /** A container whose API base is a local fake server, for request-line tests. */
    private static final class FakeApiContainer extends MocklyContainer {
        private final String base;

        FakeApiContainer(String base) {
            this.base = base;
        }

        @Override
        public String getApiBase() {
            return base;
        }
    }

    private static HttpServer startFakeServer(String body, List<String> seen) throws IOException {
        HttpServer server = HttpServer.create(new InetSocketAddress("127.0.0.1", 0), 0);
        server.createContext("/", exchange -> {
            String query = exchange.getRequestURI().getRawQuery();
            seen.add(exchange.getRequestMethod() + " " + exchange.getRequestURI().getRawPath()
                    + (query == null ? "" : "?" + query));
            byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
            exchange.getResponseHeaders().add("Content-Type", "application/json");
            exchange.sendResponseHeaders(200, bytes.length);
            exchange.getResponseBody().write(bytes);
            exchange.close();
        });
        server.start();
        return server;
    }

    @Test
    void testScenarioAndStateHelpersSendPackOnlyWhenGiven() throws Exception {
        String packQ = "pack=reg.example.com%2Facme%2Fpay";
        String pack = "reg.example.com/acme/pay";
        List<String> seen = new ArrayList<>();
        HttpServer fake = startFakeServer("{\"id\":\"sc1\",\"name\":\"sc1\",\"patches\":[]}", seen);
        try {
            MocklyContainer c = new FakeApiContainer("http://127.0.0.1:" + fake.getAddress().getPort());
            c.getScenario("sc1", pack);
            c.getScenario("sc1");
            c.activateScenario("sc1", pack);
            c.activateScenario("sc1");
            c.deactivateScenario("sc1", pack);
            c.deactivateScenario("sc1", null);
        } finally {
            fake.stop(0);
        }
        HttpServer fakeState = startFakeServer("{\"k\":\"v\"}", seen);
        try {
            MocklyContainer c = new FakeApiContainer("http://127.0.0.1:" + fakeState.getAddress().getPort());
            assertEquals(Map.of("k", "v"), c.getState(pack));
            c.getState();
            c.setState(Map.of("k", "v"), pack);
            c.deleteState("k", pack);
            c.deleteState("a/b?c%d");
        } finally {
            fakeState.stop(0);
        }
        assertEquals(List.of(
                "GET /api/scenarios/sc1?" + packQ,
                "GET /api/scenarios/sc1",
                "POST /api/scenarios/sc1/activate?" + packQ,
                "POST /api/scenarios/sc1/activate",
                "DELETE /api/scenarios/sc1/activate?" + packQ,
                "DELETE /api/scenarios/sc1/activate",
                "GET /api/state?" + packQ,
                "GET /api/state",
                "POST /api/state?" + packQ,
                "DELETE /api/state/k?" + packQ,
                "DELETE /api/state/a%2Fb%3Fc%25d"), seen);
    }
}
