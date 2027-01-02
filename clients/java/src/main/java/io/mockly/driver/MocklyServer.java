package io.mockly.driver;

import io.mockly.driver.model.ActiveScenariosResponse;
import io.mockly.driver.model.CallEntry;
import io.mockly.driver.model.CallSummary;
import io.mockly.driver.model.FaultConfig;
import io.mockly.driver.model.Mock;
import io.mockly.driver.model.MockRequest;
import io.mockly.driver.model.MockResponse;
import io.mockly.driver.model.MockResponsePatch;
import io.mockly.driver.model.Scenario;
import io.mockly.driver.model.ScenarioPatch;

import java.io.IOException;
import java.net.ServerSocket;
import java.net.URI;
import java.net.URLEncoder;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.time.Duration;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.StringJoiner;

/**
 * Manages a Mockly server process lifecycle and exposes the Management REST API.
 */
public class MocklyServer implements AutoCloseable {

    public final int httpPort;
    public final int apiPort;
    /** Base URL of the HTTP mock server, e.g. {@code http://127.0.0.1:9000}. */
    public final String httpBase;
    /** Base URL of the management API, e.g. {@code http://127.0.0.1:9001}. */
    public final String apiBase;

    private final Process process;
    private final Path configFile;
    /** The temp directory doStart created for the config, removed on stop. */
    private Path configDir;
    private final HttpClient httpClient;
    /** The end of mockly's output, which is also copied to this JVM's stdout. */
    private OutputTail output;

    private MocklyServer(Process process, Path configFile, int httpPort, int apiPort) {
        this.process = process;
        this.configFile = configFile;
        this.httpPort = httpPort;
        this.apiPort = apiPort;
        this.httpBase = "http://127.0.0.1:" + httpPort;
        this.apiBase = "http://127.0.0.1:" + apiPort;
        this.httpClient = HttpClient.newBuilder()
                .connectTimeout(Duration.ofSeconds(5))
                .build();
    }

    // -------------------------------------------------------------------------
    // Factory methods
    // -------------------------------------------------------------------------

    /**
     * Starts Mockly using an already-installed binary.
     * @param config the config
     * @return the running server
     * @throws IllegalArgumentException for an invalid registry host, or a lock file that does not
     *     exist without {@code updateLock}
     * @throws IOException if Mockly can't be started
     * @throws InterruptedException if interrupted while waiting for Mockly
     */
    public static MocklyServer create(MocklyConfig config) throws IOException, InterruptedException {
        checkConfig(config);
        String binaryPath = resolveBinaryPath(config);
        return startWithRetry(binaryPath, config, 3);
    }

    public static MocklyServer ensure(MocklyConfig config) throws IOException, InterruptedException {
        checkConfig(config);
        String binaryPath = config.getBinaryPath();
        if (binaryPath == null) {
            MocklyInstaller.InstallOptions opts = MocklyInstaller.InstallOptions.builder()
                    .binDir(config.getBinDir())
                    .version(config.getVersion())
                    .build();
            binaryPath = MocklyInstaller.install(opts);
        }
        return startWithRetry(binaryPath, config, 3);
    }

    /** Rejects a config that can't start, before anything is installed or started. */
    private static void checkConfig(MocklyConfig config) {
        RegistryTokens.toEnv(config.getRegistryTokens()); // fail fast on an invalid host
        Path lock = config.getLockFile();
        if (lock != null && !config.isUpdateLock() && !Files.exists(lock)) {
            throw new IllegalArgumentException("lockFile " + lock + " does not exist");
        }
    }

    // -------------------------------------------------------------------------
    // Lifecycle
    // -------------------------------------------------------------------------

    public void stop() throws InterruptedException {
        if (process.isAlive()) {
            process.destroy();
            process.waitFor();
        }
        if (configDir != null) {
            deleteDir(configDir);
        } else if (configFile != null) {
            try { Files.deleteIfExists(configFile); } catch (IOException ignored) { }
        }
    }

    @Override
    public void close() throws Exception {
        stop();
    }

    // -------------------------------------------------------------------------
    // Management API
    // -------------------------------------------------------------------------

    public void addMock(Mock mock) throws IOException, InterruptedException {
        HttpResponse<String> resp = post("/api/mocks/http", toJson(mock));
        if (resp.statusCode() != 201) {
            throw new IOException("addMock failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public List<Mock> listMocks() throws IOException, InterruptedException {
        HttpResponse<String> resp = get("/api/mocks/http");
        if (resp.statusCode() != 200) {
            throw new IOException("listMocks failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseMocks(resp.body());
    }

    public Mock updateMock(String id, Mock mock) throws IOException, InterruptedException {
        HttpResponse<String> resp = put("/api/mocks/http/" + pathSegment(id), toJson(mock));
        if (resp.statusCode() != 200) {
            throw new IOException("updateMock failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseMock(resp.body());
    }

    public Mock patchMock(String id, MockResponsePatch patch) throws IOException, InterruptedException {
        HttpResponse<String> resp = patch("/api/mocks/http/" + pathSegment(id), toJson(patch));
        if (resp.statusCode() != 200) {
            throw new IOException("patchMock failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseMock(resp.body());
    }

    public void deleteMock(String id) throws IOException, InterruptedException {
        HttpResponse<String> resp = delete("/api/mocks/http/" + pathSegment(id));
        if (resp.statusCode() != 200) {
            throw new IOException("deleteMock failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public Map<String, String> getState() throws IOException, InterruptedException {
        return getState(null);
    }

    /**
     * Returns the state of mock pack {@code pack} ({@code host/namespace/name}, sent as
     * {@code ?pack=}): that pack's own namespace; a {@code null} pack means the local state.
     */
    public Map<String, String> getState(String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = get(withQuery("/api/state", "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("getState failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseStringMapBody(resp.body());
    }

    public Map<String, String> setState(Map<String, String> kvMap) throws IOException, InterruptedException {
        return setState(kvMap, null);
    }

    /** Writes state keys to the namespace addressed as {@link #getState(String)} does. */
    public Map<String, String> setState(Map<String, String> kvMap, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = post(withQuery("/api/state", "pack", pack), jsonMap(kvMap));
        if (resp.statusCode() != 200) {
            throw new IOException("setState failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseStringMapBody(resp.body());
    }

    public void deleteState(String key) throws IOException, InterruptedException {
        deleteState(key, null);
    }

    /** Deletes a state key from the namespace addressed as {@link #getState(String)} does. */
    public void deleteState(String key, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = delete(withQuery("/api/state/" + pathSegment(key), "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("deleteState failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public List<CallEntry> getLogs() throws IOException, InterruptedException {
        return getLogs(null);
    }

    public List<CallEntry> getLogs(String matchedId) throws IOException, InterruptedException {
        return getLogs(matchedId, null);
    }

    /**
     * Returns recorded logs that matched the mock with {@code matchedId} in mock pack {@code pack}
     * ({@code host/namespace/name}, sent as {@code ?pack=}); a {@code null} pack means the local mock.
     */
    public List<CallEntry> getLogs(String matchedId, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = get(withQuery("/api/logs", "matched_id", matchedId, "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("getLogs failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseCallEntriesArray(resp.body());
    }

    public void clearLogs() throws IOException, InterruptedException {
        HttpResponse<String> resp = delete("/api/logs");
        if (resp.statusCode() != 200) {
            throw new IOException("clearLogs failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public int getLogsCount() throws IOException, InterruptedException {
        return getLogsCount(null);
    }

    public int getLogsCount(String matchedId) throws IOException, InterruptedException {
        return getLogsCount(matchedId, null);
    }

    /** As {@link #getLogs(String, String)}, the number of those logs. */
    public int getLogsCount(String matchedId, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = get(withQuery("/api/logs/count", "matched_id", matchedId, "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("getLogsCount failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return (int) extractLong(resp.body(), "count");
    }

    public List<Scenario> listScenarios() throws IOException, InterruptedException {
        HttpResponse<String> resp = get("/api/scenarios");
        if (resp.statusCode() != 200) {
            throw new IOException("listScenarios failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseScenarios(resp.body());
    }

    public Scenario createScenario(Scenario scenario) throws IOException, InterruptedException {
        HttpResponse<String> resp = post("/api/scenarios", toJson(scenario));
        if (resp.statusCode() != 201) {
            throw new IOException("createScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseScenario(resp.body());
    }

    public Scenario getScenario(String id) throws IOException, InterruptedException {
        return getScenario(id, null);
    }

    /**
     * Returns the scenario with {@code id} in mock pack {@code pack} ({@code host/namespace/name},
     * sent as {@code ?pack=}); a {@code null} pack means the local scenario.
     */
    public Scenario getScenario(String id, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = get(withQuery("/api/scenarios/" + pathSegment(id), "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("getScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseScenario(resp.body());
    }

    public Scenario updateScenario(String id, Scenario scenario) throws IOException, InterruptedException {
        HttpResponse<String> resp = put("/api/scenarios/" + pathSegment(id), toJson(scenario));
        if (resp.statusCode() != 200) {
            throw new IOException("updateScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseScenario(resp.body());
    }

    public void deleteScenario(String id) throws IOException, InterruptedException {
        HttpResponse<String> resp = delete("/api/scenarios/" + pathSegment(id));
        if (resp.statusCode() != 200) {
            throw new IOException("deleteScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public ActiveScenariosResponse listActiveScenarios() throws IOException, InterruptedException {
        HttpResponse<String> resp = get("/api/scenarios/active");
        if (resp.statusCode() != 200) {
            throw new IOException("listActiveScenarios failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseActiveScenariosResponse(resp.body());
    }

    public void reset() throws IOException, InterruptedException {
        HttpResponse<String> resp = post("/api/reset", "");
        if (resp.statusCode() != 200) {
            throw new IOException("reset failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public void activateScenario(String id) throws IOException, InterruptedException {
        activateScenario(id, null);
    }

    /** Activates a scenario addressed as {@link #getScenario(String, String)} does. */
    public void activateScenario(String id, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = post(withQuery("/api/scenarios/" + pathSegment(id) + "/activate", "pack", pack), "");
        if (resp.statusCode() != 200) {
            throw new IOException("activateScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public void deactivateScenario(String id) throws IOException, InterruptedException {
        deactivateScenario(id, null);
    }

    /** Deactivates a scenario addressed as {@link #getScenario(String, String)} does. */
    public void deactivateScenario(String id, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = delete(withQuery("/api/scenarios/" + pathSegment(id) + "/activate", "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("deactivateScenario failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public void setFault(FaultConfig config) throws IOException, InterruptedException {
        HttpResponse<String> resp = post("/api/fault/http", toJson(config));
        if (resp.statusCode() != 200) {
            throw new IOException("setFault failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public void clearFault() throws IOException, InterruptedException {
        HttpResponse<String> resp = delete("/api/fault");
        if (resp.statusCode() != 200 && resp.statusCode() != 204) {
            throw new IOException("clearFault failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public CallSummary getCalls(String mockId) throws IOException, InterruptedException {
        return getCalls(mockId, null);
    }

    /**
     * Returns the recorded calls of the mock with {@code mockId} in mock pack {@code pack}
     * ({@code host/namespace/name}, sent as {@code ?pack=}); a {@code null} pack means the local mock.
     */
    public CallSummary getCalls(String mockId, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = get(withQuery("/api/calls/http/" + pathSegment(mockId), "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("getCalls failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseCallSummary(resp.body());
    }

    public void clearCalls(String mockId) throws IOException, InterruptedException {
        clearCalls(mockId, null);
    }

    /** Clears the recorded calls of a mock, addressed as {@link #getCalls(String, String)} does. */
    public void clearCalls(String mockId, String pack) throws IOException, InterruptedException {
        HttpResponse<String> resp = delete(withQuery("/api/calls/http/" + pathSegment(mockId), "pack", pack));
        if (resp.statusCode() != 200) {
            throw new IOException("clearCalls failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public void clearAllCalls() throws IOException, InterruptedException {
        HttpResponse<String> resp = delete("/api/calls/http");
        if (resp.statusCode() != 200) {
            throw new IOException("clearAllCalls failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
    }

    public CallSummary waitForCalls(String mockId, int count, Duration timeout)
            throws IOException, InterruptedException {
        return waitForCalls(mockId, count, timeout, null);
    }

    /** Waits on a mock addressed as {@link #getCalls(String, String)} does. */
    public CallSummary waitForCalls(String mockId, int count, Duration timeout, String pack)
            throws IOException, InterruptedException {
        String json = "{\"count\":" + count + ",\"timeout\":\"" + timeout.toMillis() + "ms\"}";
        HttpResponse<String> resp = post(withQuery("/api/calls/http/" + pathSegment(mockId) + "/wait", "pack", pack), json);
        if (resp.statusCode() == 408) {
            throw new IOException("waitForCalls: timeout waiting for " + count
                    + " call(s) on '" + mockId + "'");
        }
        if (resp.statusCode() != 200) {
            throw new IOException("waitForCalls failed: HTTP " + resp.statusCode() + " — " + resp.body());
        }
        return parseCallSummary(resp.body());
    }

    // -------------------------------------------------------------------------
    // Internal helpers — startup
    // -------------------------------------------------------------------------

    private static String resolveBinaryPath(MocklyConfig config) throws IOException {
        if (config.getBinaryPath() != null) {
            return config.getBinaryPath();
        }
        String found = MocklyInstaller.getBinaryPath(config.getBinDir());
        if (found == null) {
            throw new IOException(
                    "Mockly binary not found. Use MocklyServer.ensure() to install it first, "
                    + "or set MOCKLY_BINARY_PATH.");
        }
        return found;
    }

    private static MocklyServer startWithRetry(String binaryPath, MocklyConfig config, int maxAttempts)
            throws IOException, InterruptedException {

        IOException lastError = null;
        for (int attempt = 0; attempt < maxAttempts; attempt++) {
            int[] ports = (config.getHttpPort() > 0 && config.getApiPort() > 0)
                    ? new int[]{config.getHttpPort(), config.getApiPort()}
                    : getFreePorts(2);
            int httpPort = config.getHttpPort() > 0 ? config.getHttpPort() : ports[0];
            int apiPort  = config.getApiPort()  > 0 ? config.getApiPort()  : ports[1];

            try {
                return doStart(binaryPath, config, httpPort, apiPort);
            } catch (IOException e) {
                lastError = e;
                // Only a port taken between picking it and mockly binding it is worth another
                // try, on new ports; and only when the ports were picked here, not configured.
                if (!isPortConflict(e.getMessage()) || config.getHttpPort() > 0 || config.getApiPort() > 0) {
                    throw e;
                }
            }
        }
        throw new IOException("Failed to start Mockly server after " + maxAttempts
                + " attempts: every attempt hit a port conflict", lastError);
    }

    private static MocklyServer doStart(String binaryPath, MocklyConfig config, int httpPort, int apiPort)
            throws IOException, InterruptedException {

        // A directory of its own: `mockly start` reads and writes mockly.lock next to the config.
        Path dir = Files.createTempDirectory("mockly-");
        Path configFile;
        try {
            configFile = writeConfig(dir, httpPort, apiPort, config.getScenarios(), config.getPackEntries());
            if (config.getLockFile() != null && Files.exists(config.getLockFile())) {
                Files.copy(config.getLockFile(), dir.resolve("mockly.lock"));
            }
        } catch (IOException e) {
            deleteDir(dir);
            throw e;
        }

        List<String> cmd = new ArrayList<>();
        cmd.add(binaryPath);
        cmd.add("start");
        cmd.add("--config");
        cmd.add(configFile.toAbsolutePath().toString());
        cmd.add("--api-port");
        cmd.add(String.valueOf(apiPort));
        if (config.isFrozenLockfile()) cmd.add("--frozen-lockfile");
        if (config.isOffline()) cmd.add("--offline");
        if (config.isDenyYanked()) cmd.add("--deny-yanked");
        cmd.addAll(config.getExtraArgs());

        ProcessBuilder pb = new ProcessBuilder(cmd);
        pb.redirectInput(ProcessBuilder.Redirect.INHERIT);
        pb.redirectErrorStream(true);
        pb.environment().putAll(RegistryTokens.toEnv(config.getRegistryTokens()));

        Process process;
        try {
            process = pb.start();
        } catch (IOException e) {
            deleteDir(dir);
            throw e;
        }
        MocklyServer server = new MocklyServer(process, configFile, httpPort, apiPort);
        server.configDir = dir;
        server.output = OutputTail.pump(process);

        try {
            server.waitReady(config.getStartupTimeoutMs());
            if (config.isUpdateLock() && config.getLockFile() != null) {
                copyBackLock(dir.resolve("mockly.lock"), config.getLockFile());
            }
        } catch (IOException e) {
            server.stop();
            throw e;
        }

        return server;
    }

    /** Writes the lock mockly used back to the project's lock file when it differs. */
    private static void copyBackLock(Path src, Path dst) throws IOException {
        if (!Files.exists(src)) {
            return; // no packs: mockly never wrote one
        }
        byte[] data = Files.readAllBytes(src);
        if (Files.exists(dst) && java.util.Arrays.equals(Files.readAllBytes(dst), data)) {
            return;
        }
        Path parent = dst.toAbsolutePath().getParent();
        Path tmp = Files.createTempFile(parent, ".mockly.lock-", "");
        try {
            Files.write(tmp, data);
            Files.move(tmp, dst, java.nio.file.StandardCopyOption.REPLACE_EXISTING,
                    java.nio.file.StandardCopyOption.ATOMIC_MOVE);
        } finally {
            Files.deleteIfExists(tmp);
        }
    }

    /** Removes the temporary directory holding a generated config. */
    private static void deleteDir(Path dir) {
        try (java.util.stream.Stream<Path> paths = Files.walk(dir)) {
            paths.sorted(java.util.Comparator.reverseOrder()).forEach(p -> {
                try { Files.deleteIfExists(p); } catch (IOException ignored) { }
            });
        } catch (IOException ignored) { }
    }

    private static Path writeConfig(int httpPort, int apiPort, List<Scenario> scenarios) throws IOException {
        return writeConfig(Files.createTempDirectory("mockly-"), httpPort, apiPort, scenarios, List.of());
    }

    private static Path writeConfig(Path dir, int httpPort, int apiPort, List<Scenario> scenarios, List<PackEntry> packs)
            throws IOException {
        StringBuilder yaml = new StringBuilder();
        yaml.append("mockly:\n  api:\n    port: ").append(apiPort)
            .append("\nprotocols:\n  http:\n    enabled: true\n    port: ").append(httpPort).append("\n");

        if (scenarios != null && !scenarios.isEmpty()) {
            yaml.append("scenarios:\n");
            for (Scenario s : scenarios) {
                yaml.append("  - id: ").append(yamlStr(s.getId())).append("\n");
                yaml.append("    name: ").append(yamlStr(s.getName())).append("\n");
                if (s.getDescription() != null) {
                    yaml.append("    description: ").append(yamlStr(s.getDescription())).append("\n");
                }
                if (!s.getPatches().isEmpty()) {
                    yaml.append("    patches:\n");
                    for (ScenarioPatch p : s.getPatches()) {
                        yaml.append("      - mock_id: ").append(yamlStr(p.getMockId())).append("\n");
                        if (p.getStatus() != null) {
                            yaml.append("        status: ").append(p.getStatus()).append("\n");
                        }
                        if (p.getBody() != null) {
                            yaml.append("        body: ").append(yamlStr(p.getBody())).append("\n");
                        }
                        if (!p.getHeaders().isEmpty()) {
                            yaml.append("        headers:\n");
                            for (Map.Entry<String, String> header : p.getHeaders().entrySet()) {
                                yaml.append("          ")
                                        .append(yamlStr(header.getKey()))
                                        .append(": ")
                                        .append(yamlStr(header.getValue()))
                                        .append("\n");
                            }
                        }
                        if (p.getDelay() != null) {
                            yaml.append("        delay: ").append(yamlStr(p.getDelay())).append("\n");
                        }
                        if (p.getDisabled() != null) {
                            yaml.append("        disabled: ").append(p.getDisabled()).append("\n");
                        }
                    }
                }
            }
        }

        if (packs != null && !packs.isEmpty()) {
            yaml.append("packs:\n");
            for (PackEntry p : packs) {
                yaml.append("  - ref: ").append(yamlStr(p.getRef())).append("\n");
                if (p.getPathPrefix() != null && !p.getPathPrefix().isEmpty()) {
                    yaml.append("    path_prefix: ").append(yamlStr(p.getPathPrefix())).append("\n");
                }
                if (p.getPortOffset() != 0) {
                    yaml.append("    port_offset: ").append(p.getPortOffset()).append("\n");
                }
                if (!p.getAllow().isEmpty()) {
                    StringJoiner allow = new StringJoiner(", ", "[", "]");
                    for (String a : p.getAllow()) {
                        allow.add(yamlStr(a));
                    }
                    yaml.append("    allow: ").append(allow).append("\n");
                }
            }
        }

        Path file = dir.resolve("mockly.yaml");
        Files.writeString(file, yaml.toString());
        return file;
    }

    /**
     * A YAML scalar for {@code s}: single-quoted, unless it holds a character a single-quoted
     * scalar can't carry as is — a line break or other C0 control character, DEL or a C1 control
     * (mockly's YAML parser rejects those, and folds NEL into a space), the line and paragraph
     * separators, a BOM — then double-quoted with those written as escapes.
     */
    static String yamlStr(String s) {
        boolean plain = true;
        for (int i = 0; i < s.length() && plain; i++) {
            plain = !needsEscape(s.charAt(i));
        }
        if (plain) {
            return "'" + s.replace("'", "''") + "'";
        }
        StringBuilder sb = new StringBuilder("\"");
        for (int i = 0; i < s.length(); i++) {
            char c = s.charAt(i);
            switch (c) {
                case '\\': sb.append("\\\\"); break;
                case '"': sb.append("\\\""); break;
                case '\n': sb.append("\\n"); break;
                case '\r': sb.append("\\r"); break;
                case '\t': sb.append("\\t"); break;
                default:
                    if (needsEscape(c)) {
                        sb.append(String.format("\\u%04x", (int) c));
                    } else {
                        sb.append(c); // a surrogate pair (emoji) stays a pair: one UTF-8 character
                    }
            }
        }
        return sb.append('"').toString();
    }

    private static boolean needsEscape(char c) {
        return c < 0x20 || (c >= 0x7F && c <= 0x9F) || c == 0x2028 || c == 0x2029 || c == 0xFEFF;
    }

    private static int getFreePort() throws IOException {
        try (ServerSocket socket = new ServerSocket(0)) {
            socket.setReuseAddress(true);
            return socket.getLocalPort();
        }
    }

    private static int[] getFreePorts(int n) throws IOException {
        ServerSocket[] sockets = new ServerSocket[n];
        try {
            for (int i = 0; i < n; i++) {
                sockets[i] = new ServerSocket(0);
                sockets[i].setReuseAddress(true);
            }
            int[] ports = new int[n];
            for (int i = 0; i < n; i++) {
                ports[i] = sockets[i].getLocalPort();
            }
            return ports;
        } finally {
            for (ServerSocket s : sockets) {
                if (s != null) {
                    try { s.close(); } catch (IOException ignored) { }
                }
            }
        }
    }

    /** Whether mockly's output says a port it was given is taken (as Go reports it on each OS). */
    static boolean isPortConflict(String msg) {
        if (msg == null) return false;
        String lower = msg.toLowerCase(java.util.Locale.ROOT);
        return lower.contains("address already in use")
                || lower.contains("eaddrinuse")
                || lower.contains("bind: already in use")
                // Windows (WSAEADDRINUSE)
                || lower.contains("only one usage of each socket address");
    }

    private void waitReady(int maxMs) throws IOException, InterruptedException {
        long deadline = System.currentTimeMillis() + maxMs;
        IOException lastException = null;

        while (System.currentTimeMillis() < deadline) {
            if (!process.isAlive()) {
                String out = output == null ? "" : output.awaitText();
                throw new IOException("Mockly process exited unexpectedly with code " + process.exitValue()
                        + (out.isEmpty() ? "" : ":\n" + out));
            }
            try {
                HttpRequest req = HttpRequest.newBuilder()
                        .uri(URI.create(apiBase + "/api/protocols"))
                        .GET()
                        .timeout(Duration.ofMillis(1000))
                        .build();
                HttpResponse<String> resp = httpClient.send(req, HttpResponse.BodyHandlers.ofString());
                if (resp.statusCode() == 200) {
                    return;
                }
            } catch (IOException e) {
                lastException = e;
            }
            Thread.sleep(50);
        }

        throw new IOException("Mockly server did not become ready within " + maxMs + "ms", lastException);
    }

    // -------------------------------------------------------------------------
    // Internal helpers — HTTP
    // -------------------------------------------------------------------------

    private HttpResponse<String> get(String path) throws IOException, InterruptedException {
        HttpRequest req = HttpRequest.newBuilder()
                .uri(URI.create(apiBase + path))
                .GET()
                .timeout(Duration.ofSeconds(30))
                .build();
        return httpClient.send(req, HttpResponse.BodyHandlers.ofString());
    }

    private HttpResponse<String> post(String path, String jsonBody) throws IOException, InterruptedException {
        return sendWithBody("POST", path, jsonBody);
    }

    private HttpResponse<String> put(String path, String jsonBody) throws IOException, InterruptedException {
        return sendWithBody("PUT", path, jsonBody);
    }

    private HttpResponse<String> patch(String path, String jsonBody) throws IOException, InterruptedException {
        return sendWithBody("PATCH", path, jsonBody);
    }

    private HttpResponse<String> sendWithBody(String method, String path, String jsonBody)
            throws IOException, InterruptedException {
        HttpRequest.BodyPublisher publisher = jsonBody.isEmpty()
                ? HttpRequest.BodyPublishers.noBody()
                : HttpRequest.BodyPublishers.ofString(jsonBody);

        HttpRequest.Builder rb = HttpRequest.newBuilder()
                .uri(URI.create(apiBase + path))
                .method(method, publisher)
                .timeout(Duration.ofSeconds(10));

        if (!jsonBody.isEmpty()) {
            rb.header("Content-Type", "application/json");
        }

        return httpClient.send(rb.build(), HttpResponse.BodyHandlers.ofString());
    }

    private HttpResponse<String> delete(String path) throws IOException, InterruptedException {
        HttpRequest req = HttpRequest.newBuilder()
                .uri(URI.create(apiBase + path))
                .DELETE()
                .timeout(Duration.ofSeconds(10))
                .build();
        return httpClient.send(req, HttpResponse.BodyHandlers.ofString());
    }

    // -------------------------------------------------------------------------
    // JSON serialization (no external dependencies)
    // -------------------------------------------------------------------------

    static String toJson(Mock mock) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"id\":").append(jsonString(mock.getId())).append(",");
        sb.append("\"request\":").append(toJson(mock.getRequest())).append(",");
        sb.append("\"response\":").append(toJson(mock.getResponse()));
        sb.append("}");
        return sb.toString();
    }

    static String toJson(Scenario scenario) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"id\":").append(jsonString(scenario.getId())).append(",");
        sb.append("\"name\":").append(jsonString(scenario.getName()));
        if (scenario.getDescription() != null) {
            sb.append(",\"description\":").append(jsonString(scenario.getDescription()));
        }
        sb.append(",\"patches\":[");
        boolean first = true;
        for (ScenarioPatch patch : scenario.getPatches()) {
            if (!first) sb.append(",");
            sb.append(toJson(patch));
            first = false;
        }
        sb.append("]}");
        return sb.toString();
    }

    static String toJson(FaultConfig fault) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"enabled\":").append(fault.isEnabled());
        if (fault.getDelay() != null) {
            sb.append(",\"delay\":").append(jsonString(fault.getDelay()));
        }
        if (fault.getStatus() != null) {
            sb.append(",\"status\":").append(fault.getStatus());
        }
        if (fault.getErrorRate() != null) {
            sb.append(",\"error_rate\":").append(fault.getErrorRate());
        }
        sb.append("}");
        return sb.toString();
    }

    static String toJson(MockResponsePatch patch) {
        StringBuilder sb = new StringBuilder("{");
        boolean needsComma = false;
        if (patch.getStatus() != null) {
            sb.append("\"status\":").append(patch.getStatus());
            needsComma = true;
        }
        if (patch.getBody() != null) {
            if (needsComma) sb.append(",");
            sb.append("\"body\":").append(jsonString(patch.getBody()));
            needsComma = true;
        }
        if (!patch.getHeaders().isEmpty()) {
            if (needsComma) sb.append(",");
            sb.append("\"headers\":").append(jsonMap(patch.getHeaders()));
            needsComma = true;
        }
        if (patch.getDelay() != null) {
            if (needsComma) sb.append(",");
            sb.append("\"delay\":").append(jsonString(patch.getDelay()));
        }
        sb.append("}");
        return sb.toString();
    }

    private static String toJson(MockRequest req) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"method\":").append(jsonString(req.getMethod())).append(",");
        sb.append("\"path\":").append(jsonString(req.getPath()));
        if (!req.getHeaders().isEmpty()) {
            sb.append(",\"headers\":").append(jsonMap(req.getHeaders()));
        }
        sb.append("}");
        return sb.toString();
    }

    private static String toJson(MockResponse resp) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"status\":").append(resp.getStatus());
        if (resp.getBody() != null) {
            sb.append(",\"body\":").append(jsonString(resp.getBody()));
        }
        if (!resp.getHeaders().isEmpty()) {
            sb.append(",\"headers\":").append(jsonMap(resp.getHeaders()));
        }
        if (resp.getDelay() != null) {
            sb.append(",\"delay\":").append(jsonString(resp.getDelay()));
        }
        sb.append("}");
        return sb.toString();
    }

    private static String toJson(ScenarioPatch patch) {
        StringBuilder sb = new StringBuilder("{");
        sb.append("\"mock_id\":").append(jsonString(patch.getMockId()));
        if (patch.getStatus() != null) {
            sb.append(",\"status\":").append(patch.getStatus());
        }
        if (patch.getBody() != null) {
            sb.append(",\"body\":").append(jsonString(patch.getBody()));
        }
        if (!patch.getHeaders().isEmpty()) {
            sb.append(",\"headers\":").append(jsonMap(patch.getHeaders()));
        }
        if (patch.getDelay() != null) {
            sb.append(",\"delay\":").append(jsonString(patch.getDelay()));
        }
        if (patch.getDisabled() != null) {
            sb.append(",\"disabled\":").append(patch.getDisabled());
        }
        sb.append("}");
        return sb.toString();
    }

    static String jsonString(String s) {
        if (s == null) return "null";
        return "\"" + s
                .replace("\\", "\\\\")
                .replace("\"", "\\\"")
                .replace("\n", "\\n")
                .replace("\r", "\\r")
                .replace("\t", "\\t")
                + "\"";
    }

    static String jsonMap(Map<String, String> map) {
        StringBuilder sb = new StringBuilder("{");
        boolean first = true;
        for (Map.Entry<String, String> entry : map.entrySet()) {
            if (!first) sb.append(",");
            sb.append(jsonString(entry.getKey())).append(":").append(jsonString(entry.getValue()));
            first = false;
        }
        sb.append("}");
        return sb.toString();
    }

    // -------------------------------------------------------------------------
    // JSON response parsing (minimal — no external library dependency)
    // -------------------------------------------------------------------------

    static CallSummary parseCallSummary(String json) {
        String mockId = extractString(json, "mock_id");
        long count = extractLong(json, "count");
        List<CallEntry> calls = parseCallEntries(extractArrayJson(json, "calls"));
        return new CallSummary(mockId, count, calls);
    }

    static List<CallEntry> parseCallEntriesArray(String json) {
        return parseCallEntries(stripOuterBrackets(json));
    }

    static List<Mock> parseMocks(String json) {
        List<Mock> mocks = new ArrayList<>();
        for (String obj : splitTopLevelObjects(stripOuterBrackets(json))) {
            mocks.add(parseMock(obj));
        }
        return mocks;
    }

    static Mock parseMock(String json) {
        String requestJson = extractObjectJson(json, "request");
        String responseJson = extractObjectJson(json, "response");
        MockRequest request = parseMockRequest(requestJson == null ? "{}" : requestJson);
        MockResponse response = parseMockResponse(responseJson == null ? "{}" : responseJson);
        return Mock.builder(extractString(json, "id"), request, response).build();
    }

    static List<Scenario> parseScenarios(String json) {
        List<Scenario> scenarios = new ArrayList<>();
        for (String obj : splitTopLevelObjects(stripOuterBrackets(json))) {
            scenarios.add(parseScenario(obj));
        }
        return scenarios;
    }

    static Scenario parseScenario(String json) {
        Scenario.Builder builder = Scenario.builder(
                extractString(json, "id"),
                extractString(json, "name")
        );
        String description = extractString(json, "description");
        if (description != null) {
            builder.description(description);
        }
        for (ScenarioPatch patch : parseScenarioPatches(extractArrayJson(json, "patches"))) {
            builder.patch(patch);
        }
        return builder.build();
    }

    static ActiveScenariosResponse parseActiveScenariosResponse(String json) {
        return new ActiveScenariosResponse(
                parseStringArray(extractArrayJson(json, "active")),
                parseScenarios(arrayBodyToJson(extractArrayJson(json, "scenarios")))
        );
    }

    private static MockRequest parseMockRequest(String json) {
        MockRequest.Builder builder = MockRequest.builder(
                extractString(json, "method"),
                extractString(json, "path")
        );
        builder.headers(extractStringMap(json, "headers"));
        return builder.build();
    }

    private static MockResponse parseMockResponse(String json) {
        MockResponse.Builder builder = MockResponse.builder((int) extractLong(json, "status"));
        String body = extractString(json, "body");
        if (body != null) builder.body(body);
        builder.headers(extractStringMap(json, "headers"));
        String delay = extractString(json, "delay");
        if (delay != null) builder.delay(delay);
        return builder.build();
    }

    private static List<ScenarioPatch> parseScenarioPatches(String arrayBody) {
        List<ScenarioPatch> patches = new ArrayList<>();
        if (arrayBody == null || arrayBody.isBlank()) return patches;
        for (String obj : splitTopLevelObjects(arrayBody)) {
            ScenarioPatch.Builder builder = ScenarioPatch.builder(extractString(obj, "mock_id"));
            if (containsKey(obj, "status")) builder.status((int) extractLong(obj, "status"));
            String body = extractString(obj, "body");
            if (body != null) builder.body(body);
            builder.headers(extractStringMap(obj, "headers"));
            String delay = extractString(obj, "delay");
            if (delay != null) builder.delay(delay);
            Boolean disabled = extractBoolean(obj, "disabled");
            if (disabled != null) builder.disabled(disabled);
            patches.add(builder.build());
        }
        return patches;
    }

    private static List<CallEntry> parseCallEntries(String arrayBody) {
        List<CallEntry> result = new ArrayList<>();
        if (arrayBody == null || arrayBody.isBlank()) return result;
        for (String obj : splitTopLevelObjects(arrayBody)) {
            result.add(parseCallEntry(obj));
        }
        return result;
    }

    private static CallEntry parseCallEntry(String obj) {
        return new CallEntry(
                extractString(obj, "id"),
                extractString(obj, "timestamp"),
                extractString(obj, "protocol"),
                extractString(obj, "method"),
                extractString(obj, "path"),
                (int) extractLong(obj, "status"),
                extractLong(obj, "duration_ms"),
                extractStringMap(obj, "headers"),
                extractString(obj, "body"),
                extractString(obj, "matched_id"),
                extractStringMap(obj, "path_params"),
                extractString(obj, "matched_source")
        );
    }

    static String extractString(String json, String key) {
        int start = valueStart(json, key);
        if (start < 0) return null;
        if (start >= json.length()) return null;
        if (json.charAt(start) == '"') {
            StringBuilder sb = new StringBuilder();
            int i = start + 1;
            while (i < json.length()) {
                char c = json.charAt(i);
                if (c == '\\' && i + 1 < json.length()) {
                    char next = json.charAt(i + 1);
                    switch (next) {
                        case '"': sb.append('"'); i += 2; break;
                        case '\\': sb.append('\\'); i += 2; break;
                        case 'n': sb.append('\n'); i += 2; break;
                        case 'r': sb.append('\r'); i += 2; break;
                        case 't': sb.append('\t'); i += 2; break;
                        default: sb.append(next); i += 2; break;
                    }
                } else if (c == '"') {
                    break;
                } else {
                    sb.append(c);
                    i++;
                }
            }
            return sb.toString();
        }
        if (json.startsWith("null", start)) return null;
        return null;
    }

    static long extractLong(String json, String key) {
        int start = valueStart(json, key);
        if (start < 0) return 0;
        int end = start;
        while (end < json.length() && (Character.isDigit(json.charAt(end)) || json.charAt(end) == '-')) end++;
        if (end == start) return 0;
        try { return Long.parseLong(json.substring(start, end)); } catch (NumberFormatException e) { return 0; }
    }

    private static Boolean extractBoolean(String json, String key) {
        int start = valueStart(json, key);
        if (start < 0) return null;
        if (json.startsWith("true", start)) return true;
        if (json.startsWith("false", start)) return false;
        return null;
    }

    private static Map<String, String> extractStringMap(String json, String key) {
        String objectJson = extractObjectJson(json, key);
        if (objectJson == null) return new HashMap<>();
        return parseStringMapBody(objectJson);
    }

    private static Map<String, String> parseStringMapBody(String json) {
        Map<String, String> result = new HashMap<>();
        String inner = stripOuterBraces(json);
        int pos = 0;
        while (pos < inner.length()) {
            while (pos < inner.length() && inner.charAt(pos) != '"') pos++;
            if (pos >= inner.length()) break;
            int keyStart = pos + 1;
            StringBuilder key = new StringBuilder();
            int i = keyStart;
            while (i < inner.length()) {
                char ch = inner.charAt(i);
                if (ch == '\\' && i + 1 < inner.length()) {
                    key.append(inner.charAt(i + 1));
                    i += 2;
                } else if (ch == '"') {
                    break;
                } else {
                    key.append(ch);
                    i++;
                }
            }
            if (i >= inner.length()) break;
            int colon = inner.indexOf(':', i);
            if (colon < 0) break;
            int valueStart = colon + 1;
            while (valueStart < inner.length() && Character.isWhitespace(inner.charAt(valueStart))) valueStart++;
            if (valueStart >= inner.length() || inner.charAt(valueStart) != '"') {
                pos = colon + 1;
                continue;
            }
            StringBuilder value = new StringBuilder();
            i = valueStart + 1;
            while (i < inner.length()) {
                char ch = inner.charAt(i);
                if (ch == '\\' && i + 1 < inner.length()) {
                    value.append(inner.charAt(i + 1));
                    i += 2;
                } else if (ch == '"') {
                    pos = i + 1;
                    break;
                } else {
                    value.append(ch);
                    i++;
                }
            }
            result.put(key.toString(), value.toString());
        }
        return result;
    }

    private static String extractObjectJson(String json, String key) {
        int start = valueStart(json, key);
        if (start < 0) return null;
        if (start >= json.length() || json.charAt(start) != '{') return null;
        int end = matchingBracket(json, start, '{', '}');
        if (end < 0) return null;
        return json.substring(start, end + 1);
    }

    private static String extractArrayJson(String json, String key) {
        int start = valueStart(json, key);
        if (start < 0) return null;
        if (start >= json.length() || json.charAt(start) != '[') return null;
        int end = matchingBracket(json, start, '[', ']');
        if (end < 0) return null;
        return json.substring(start + 1, end);
    }

    private static boolean containsKey(String json, String key) {
        return valueStart(json, key) >= 0;
    }

    /**
     * Returns the index where the value of {@code key} starts, looking only at the
     * keys of the outermost object of {@code json} (or, for a fragment that does not
     * start with '{', at its own top level) — never at a key of a nested object or a
     * look-alike inside a string — or -1 when there is no such key. A newer server
     * adds fields, nested ones too, so a plain text search would find the wrong one.
     */
    static int valueStart(String json, String key) {
        int i = 0;
        int n = json.length();
        while (i < n && Character.isWhitespace(json.charAt(i))) i++;
        int keyDepth = i < n && json.charAt(i) == '{' ? 1 : 0;
        int depth = 0;
        while (i < n) {
            char c = json.charAt(i);
            if (c == '"') {
                int end = i + 1;
                StringBuilder token = new StringBuilder();
                while (end < n && json.charAt(end) != '"') {
                    if (json.charAt(end) == '\\' && end + 1 < n) {
                        end++;
                    }
                    token.append(json.charAt(end));
                    end++;
                }
                int after = end + 1;
                while (after < n && Character.isWhitespace(json.charAt(after))) after++;
                if (depth == keyDepth && after < n && json.charAt(after) == ':' && token.toString().equals(key)) {
                    int start = after + 1;
                    while (start < n && Character.isWhitespace(json.charAt(start))) start++;
                    return start < n ? start : -1;
                }
                i = end + 1;
                continue;
            }
            if (c == '{' || c == '[') depth++;
            else if (c == '}' || c == ']') depth--;
            i++;
        }
        return -1;
    }

    private static List<String> parseStringArray(String arrayBody) {
        List<String> result = new ArrayList<>();
        if (arrayBody == null || arrayBody.isBlank()) return result;
        int i = 0;
        while (i < arrayBody.length()) {
            while (i < arrayBody.length() && arrayBody.charAt(i) != '"') i++;
            if (i >= arrayBody.length()) break;
            StringBuilder sb = new StringBuilder();
            i++;
            while (i < arrayBody.length()) {
                char ch = arrayBody.charAt(i);
                if (ch == '\\' && i + 1 < arrayBody.length()) {
                    sb.append(arrayBody.charAt(i + 1));
                    i += 2;
                } else if (ch == '"') {
                    i++;
                    break;
                } else {
                    sb.append(ch);
                    i++;
                }
            }
            result.add(sb.toString());
        }
        return result;
    }

    private static int matchingBracket(String s, int openIdx, char open, char close) {
        int depth = 0;
        boolean inString = false;
        for (int i = openIdx; i < s.length(); i++) {
            char ch = s.charAt(i);
            if (ch == '"') {
                // Count consecutive preceding backslashes; an even count means the
                // quote is not escaped (the backslashes escape each other).
                int backslashes = 0;
                int j = i - 1;
                while (j >= openIdx && s.charAt(j) == '\\') { backslashes++; j--; }
                if (backslashes % 2 == 0) {
                    inString = !inString;
                }
            }
            if (inString) continue;
            if (ch == open) depth++;
            else if (ch == close) {
                depth--;
                if (depth == 0) return i;
            }
        }
        return -1;
    }

    private static List<String> splitTopLevelObjects(String arr) {
        List<String> objects = new ArrayList<>();
        if (arr == null || arr.isBlank()) return objects;
        int i = 0;
        while (i < arr.length()) {
            while (i < arr.length() && arr.charAt(i) != '{') i++;
            if (i >= arr.length()) break;
            int end = matchingBracket(arr, i, '{', '}');
            if (end < 0) break;
            objects.add(arr.substring(i, end + 1));
            i = end + 1;
        }
        return objects;
    }

    private static String stripOuterBrackets(String json) {
        String trimmed = json == null ? "" : json.trim();
        if (trimmed.startsWith("[") && trimmed.endsWith("]")) {
            return trimmed.substring(1, trimmed.length() - 1);
        }
        return trimmed;
    }

    private static String stripOuterBraces(String json) {
        String trimmed = json == null ? "" : json.trim();
        if (trimmed.startsWith("{") && trimmed.endsWith("}")) {
            return trimmed.substring(1, trimmed.length() - 1);
        }
        return trimmed;
    }

    private static String arrayBodyToJson(String arrayBody) {
        return arrayBody == null ? "[]" : "[" + arrayBody + "]";
    }

    /**
     * Encodes one path segment as JavaScript's {@code encodeURIComponent} does, so that an id
     * holding {@code /}, {@code ?} or {@code %} stays a single segment.
     */
    static String pathSegment(String value) {
        return URLEncoder.encode(value, StandardCharsets.UTF_8).replace("+", "%20").replace("%7E", "~");
    }

    /** Appends the non-empty name/value pairs to path as a URL-encoded query. */
    static String withQuery(String path, String... namesAndValues) {
        StringBuilder sb = new StringBuilder(path);
        char sep = '?';
        for (int i = 0; i + 1 < namesAndValues.length; i += 2) {
            String value = namesAndValues[i + 1];
            if (value == null || value.isEmpty()) {
                continue;
            }
            sb.append(sep).append(namesAndValues[i]).append('=').append(URLEncoder.encode(value, StandardCharsets.UTF_8));
            sep = '&';
        }
        return sb.toString();
    }

    /**
     * Copies a process's (merged) output to {@link System#out}, as {@code inheritIO} would,
     * keeping its last lines so a failed start can say why — a port conflict is retried.
     */
    static final class OutputTail {
        private static final int MAX_LINES = 50;
        private final java.util.ArrayDeque<String> lines = new java.util.ArrayDeque<>();
        private final Thread thread;

        private OutputTail(java.io.InputStream in) {
            thread = new Thread(() -> {
                try (java.io.BufferedReader r = new java.io.BufferedReader(
                        new java.io.InputStreamReader(in, StandardCharsets.UTF_8))) {
                    String line;
                    while ((line = r.readLine()) != null) {
                        System.out.println(line); // mockly writes UTF-8 on every OS
                        synchronized (lines) {
                            if (lines.size() == MAX_LINES) lines.removeFirst();
                            lines.addLast(line);
                        }
                    }
                } catch (IOException ignored) {
                    // The stream closed: the process is gone.
                }
            }, "mockly-output");
            thread.setDaemon(true);
            thread.start();
        }

        static OutputTail pump(Process process) {
            return new OutputTail(process.getInputStream());
        }

        /** The kept lines, once the process has exited and its output is read to the end. */
        String awaitText() throws InterruptedException {
            thread.join(2000);
            synchronized (lines) {
                return String.join("\n", lines);
            }
        }
    }
}
