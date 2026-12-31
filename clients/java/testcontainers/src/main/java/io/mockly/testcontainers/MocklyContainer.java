package io.mockly.testcontainers;

import com.fasterxml.jackson.annotation.JsonIgnoreProperties;
import com.fasterxml.jackson.annotation.JsonInclude;
import com.fasterxml.jackson.core.JsonProcessingException;
import com.fasterxml.jackson.core.type.TypeReference;
import com.fasterxml.jackson.databind.ObjectMapper;
import com.fasterxml.jackson.databind.PropertyNamingStrategies;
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
import io.mockly.driver.PackEntry;
import io.mockly.driver.RegistryTokens;
import org.testcontainers.containers.BindMode;
import org.testcontainers.containers.GenericContainer;
import org.testcontainers.containers.wait.strategy.Wait;
import org.testcontainers.images.builder.Transferable;
import org.testcontainers.utility.DockerImageName;
import org.testcontainers.utility.MountableFile;

import java.io.IOException;
import java.io.UncheckedIOException;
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
import java.util.Collections;
import java.util.List;
import java.util.Map;
import java.util.regex.Pattern;
import java.util.stream.Collectors;

public class MocklyContainer extends GenericContainer<MocklyContainer> {

    public static final String DEFAULT_IMAGE = "ghcr.io/dever-labs/mockly:latest";
    public static final int HTTP_PORT = 8090;
    public static final int API_PORT = 9091;

    private static final String DEFAULT_CONFIG_PATH = "/config/mockly.yaml";
    /** Where {@link #withLockFile(Path)} puts the project's mockly.lock, next to the config. */
    public static final String CONTAINER_LOCK_PATH = "/config/mockly.lock";
    /** Where {@link #withCacheDir(Path)} mounts the pack cache. */
    public static final String CONTAINER_CACHE_DIR = "/cache";
    private static final String DEFAULT_CONFIG = "mockly:\n"
            + "  api:\n"
            + "    port: " + API_PORT + "\n"
            + "protocols:\n"
            + "  http:\n"
            + "    enabled: true\n"
            + "    port: " + HTTP_PORT + "\n";
    /** A top-level packs: key. */
    private static final Pattern TOP_LEVEL_PACKS = Pattern.compile("^packs[ \t]*:", Pattern.MULTILINE);

    private static final ObjectMapper OBJECT_MAPPER = new ObjectMapper()
            .setPropertyNamingStrategy(PropertyNamingStrategies.SNAKE_CASE)
            .setSerializationInclusion(JsonInclude.Include.NON_EMPTY);

    private final HttpClient httpClient = HttpClient.newBuilder()
            .connectTimeout(Duration.ofSeconds(5))
            .build();

    private String configuredYaml = DEFAULT_CONFIG;
    private final List<PackEntry> packs = new ArrayList<>();
    private Path lockFile;
    private boolean frozenLockfile;
    private boolean offline;
    private boolean denyYanked;
    /** For toString(): getDockerImageName() resolves the image through Docker. */
    private final DockerImageName imageName;

    public MocklyContainer() {
        this(DEFAULT_IMAGE);
    }

    public MocklyContainer(String imageName) {
        this(DockerImageName.parse(imageName));
    }

    public MocklyContainer(DockerImageName imageName) {
        super(imageName);
        this.imageName = imageName;
        withExposedPorts(HTTP_PORT, API_PORT);
        waitingFor(Wait.forHttp("/api/protocols")
                .forPort(API_PORT)
                .forStatusCode(200)
                .withStartupTimeout(Duration.ofSeconds(60)));
        applyConfig(DEFAULT_CONFIG);
    }

    public MocklyContainer withInlineConfig(String yaml) {
        applyConfig(yaml);
        return this;
    }

    /**
     * Declares mock packs (references as in a {@code packs:} entry's {@code ref}), appended
     * to the config — the default one or {@link #withInlineConfig(String)}'s — as a top-level
     * {@code packs:} block. Starting fails when the inline config has a {@code packs:} block of
     * its own: list every pack in one place. A pack's mocks are served on the ports the pack
     * declares (plus its port offset, see {@link #withPackEntries(PackEntry...)}): expose them
     * with {@link #addExposedPort(Integer)}.
     *
     * @param refs pack references
     * @return this container
     * @throws IllegalArgumentException for an empty reference
     */
    public MocklyContainer withPacks(String... refs) {
        for (String ref : refs) {
            PackEntry entry = PackEntry.of(ref);
            entry.validate();
            packs.add(entry);
        }
        return this;
    }

    /**
     * Declares mock packs with remaps or capabilities, appended like {@link #withPacks(String...)}.
     * A pack's ports move by its port offset, so expose the moved port: a pack on 8080 with
     * {@code PackEntry.of(ref).withPortOffset(100)} is served on 8180 in the container
     * ({@code addExposedPort(8180)}, then {@code getMappedPort(8180)}).
     *
     * @param entries pack entries
     * @return this container
     * @throws IllegalArgumentException for an entry mockly would refuse (see {@link PackEntry#validate()})
     */
    public MocklyContainer withPackEntries(PackEntry... entries) {
        for (PackEntry entry : entries) {
            entry.validate();
            packs.add(entry);
        }
        return this;
    }

    /**
     * Returns the {@code host/namespace/name} id of a pack reference, for the {@code pack}
     * argument of the call, scenario and state helpers. A reference without a host resolves
     * against {@link PackEntry#DEFAULT_REGISTRY_HOST}: the container does not see this
     * process's {@code MOCKLY_DEFAULT_REGISTRY_HOST} (use
     * {@link PackEntry#packId(String, String)} if you set it in the container).
     *
     * @param ref pack reference
     * @return the pack id
     */
    public static String packId(String ref) {
        return PackEntry.packId(ref, PackEntry.DEFAULT_REGISTRY_HOST);
    }

    /**
     * Copies the project's {@code mockly.lock} (a host path) to {@value #CONTAINER_LOCK_PATH}
     * so the versions it pins are used. Starting fails when the file does not exist.
     *
     * @param hostPath lock file on the host
     * @return this container
     */
    public MocklyContainer withLockFile(Path hostPath) {
        this.lockFile = hostPath;
        return this;
    }

    /** Passes {@code --frozen-lockfile} to {@code mockly start}. @return this container */
    public MocklyContainer withFrozenLockfile() {
        this.frozenLockfile = true;
        return this;
    }

    /** Passes {@code --offline} to {@code mockly start}. @return this container */
    public MocklyContainer withOffline() {
        this.offline = true;
        return this;
    }

    /**
     * Passes {@code --deny-yanked} to {@code mockly start}. It needs the network, so starting
     * fails when it is combined with {@link #withOffline()}.
     * @return this container
     */
    public MocklyContainer withDenyYanked() {
        this.denyYanked = true;
        return this;
    }

    /**
     * Sets a registry's bearer token as {@code MOCKLY_REGISTRY_TOKEN_<HOST>} in the
     * container's environment (see {@link RegistryTokens#envVarName(String)}).
     *
     * @param host registry {@code host[:port]}
     * @param token bearer token
     * @return this container
     * @throws IllegalArgumentException for an invalid host (the message names the host only)
     */
    public MocklyContainer withRegistryToken(String host, String token) {
        return withEnv(RegistryTokens.envVarName(host), token);
    }

    /**
     * Bind-mounts a host directory as the pack cache ({@code MOCKLY_CACHE_DIR}), so packs are
     * not downloaded on every run. The container runs as UID 65532, which must be able to
     * write to it for downloads and {@code --frozen-lockfile}.
     *
     * @param hostDir cache directory on the host
     * @return this container
     */
    public MocklyContainer withCacheDir(Path hostDir) {
        withEnv("MOCKLY_CACHE_DIR", CONTAINER_CACHE_DIR);
        return withFileSystemBind(hostDir.toAbsolutePath().toString(), CONTAINER_CACHE_DIR, BindMode.READ_WRITE);
    }

    /**
     * Starts the container, first failing fast (with the message, not wrapped in a container
     * launch error) on options that can't work.
     */
    @Override
    public void start() {
        checkStartable();
        super.start();
    }

    /**
     * @throws IllegalStateException for options mockly refuses together, a lock file that does
     *     not exist, or packs with an inline config that has a packs: block of its own
     */
    void checkStartable() {
        getStartCommand();
        getRenderedConfig();
        if (lockFile != null && !Files.exists(lockFile)) {
            throw new IllegalStateException("lockFile " + lockFile + " does not exist");
        }
    }

    @Override
    protected void configure() {
        super.configure();
        checkStartable();
        withCopyToContainer(Transferable.of(getRenderedConfig().getBytes(StandardCharsets.UTF_8), 0644), DEFAULT_CONFIG_PATH);
        if (lockFile != null) {
            withCopyToContainer(MountableFile.forHostPath(lockFile, 0644), CONTAINER_LOCK_PATH);
        }
        withCommand(getStartCommand().toArray(new String[0]));
    }

    /** The config copied to the container: the configured YAML plus the packs: block. */
    String getRenderedConfig() {
        if (packs.isEmpty()) {
            return configuredYaml;
        }
        if (TOP_LEVEL_PACKS.matcher(configuredYaml).find()) {
            throw new IllegalStateException("the inline config already has a top-level packs: block; "
                    + "list every pack there or with withPacks(), not both");
        }
        StringBuilder sb = new StringBuilder(configuredYaml);
        if (!configuredYaml.isEmpty() && !configuredYaml.endsWith("\n")) {
            sb.append('\n');
        }
        sb.append("packs:\n");
        for (PackEntry p : packs) {
            sb.append("  - ref: ").append(yamlStr(p.getRef())).append('\n');
            if (p.getPathPrefix() != null && !p.getPathPrefix().isEmpty()) {
                sb.append("    path_prefix: ").append(yamlStr(p.getPathPrefix())).append('\n');
            }
            if (p.getPortOffset() != 0) {
                sb.append("    port_offset: ").append(p.getPortOffset()).append('\n');
            }
            if (!p.getAllow().isEmpty()) {
                List<String> quoted = new ArrayList<>();
                for (String a : p.getAllow()) {
                    quoted.add(yamlStr(a));
                }
                sb.append("    allow: [").append(String.join(", ", quoted)).append("]\n");
            }
        }
        return sb.toString();
    }

    private static String yamlStr(String s) {
        return "'" + s.replace("'", "''") + "'";
    }

    List<String> getStartCommand() {
        if (offline && denyYanked) {
            throw new IllegalStateException("withDenyYanked() can't be combined with withOffline(): "
                    + "--deny-yanked reads each pack's yank state from the registry");
        }
        List<String> cmd = new ArrayList<>(List.of("start", "-c", DEFAULT_CONFIG_PATH));
        if (frozenLockfile) cmd.add("--frozen-lockfile");
        if (offline) cmd.add("--offline");
        if (denyYanked) cmd.add("--deny-yanked");
        return cmd;
    }

    /** Leaves out the environment's values, which hold the registry tokens. */
    @Override
    public String toString() {
        return "MocklyContainer{image=" + imageName.asCanonicalNameString()
                + ", packs=" + packs
                + ", env=" + new java.util.TreeSet<>(getEnvMap().keySet())
                + "}";
    }

    public String getHttpBase() {
        return "http://" + getHost() + ":" + getMappedPort(HTTP_PORT);
    }

    public String getApiBase() {
        return "http://" + getHost() + ":" + getMappedPort(API_PORT);
    }

    public void addMock(Mock mock) throws IOException, InterruptedException {
        HttpResponse<String> response = post("/api/mocks/http", mock);
        requireStatus(response, 201, "addMock");
    }

    public List<Mock> listMocks() throws IOException, InterruptedException {
        return toMocks(getJsonList("/api/mocks/http", new TypeReference<List<MockDto>>() { }));
    }

    public Mock updateMock(String id, Mock mock) throws IOException, InterruptedException {
        return toMock(requestAndRead("PUT", "/api/mocks/http/" + encodeSegment(id), mock, 200, MockDto.class, "updateMock"));
    }

    public Mock patchMock(String id, MockResponsePatch patch) throws IOException, InterruptedException {
        return toMock(requestAndRead("PATCH", "/api/mocks/http/" + encodeSegment(id), patch, 200, MockDto.class, "patchMock"));
    }

    public void deleteMock(String id) throws IOException, InterruptedException {
        HttpResponse<String> response = delete("/api/mocks/http/" + encodeSegment(id));
        requireStatus(response, 200, "deleteMock");
    }

    public Map<String, String> getState() throws IOException, InterruptedException {
        return getState(null);
    }

    /**
     * Returns the state of mock pack {@code pack} ({@code host/namespace/name}, sent as
     * {@code ?pack=}): that pack's own namespace; a {@code null} pack means the local state.
     */
    public Map<String, String> getState(String pack) throws IOException, InterruptedException {
        return getJson(withQuery("/api/state", "pack", pack), new TypeReference<Map<String, String>>() { }, "getState");
    }

    public Map<String, String> setState(Map<String, String> kvMap) throws IOException, InterruptedException {
        return setState(kvMap, null);
    }

    /** Writes state keys to the namespace addressed as {@link #getState(String)} does. */
    public Map<String, String> setState(Map<String, String> kvMap, String pack) throws IOException, InterruptedException {
        return postAndRead(withQuery("/api/state", "pack", pack), kvMap, new TypeReference<Map<String, String>>() { }, 200, "setState");
    }

    public void deleteState(String key) throws IOException, InterruptedException {
        deleteState(key, null);
    }

    /** Deletes a state key from the namespace addressed as {@link #getState(String)} does. */
    public void deleteState(String key, String pack) throws IOException, InterruptedException {
        HttpResponse<String> response = delete(withQuery("/api/state/" + encodeSegment(key), "pack", pack));
        requireStatus(response, 200, "deleteState");
    }

    @Override
    public String getLogs() {
        try {
            HttpResponse<String> response = get("/api/logs");
            requireStatus(response, 200, "getLogs");
            return response.body();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            throw new IllegalStateException("getLogs interrupted", e);
        } catch (IOException e) {
            throw new UncheckedIOException("getLogs failed", e);
        }
    }

    public List<CallEntry> getApiLogs() throws IOException, InterruptedException {
        return getLogs((String) null);
    }

    public List<CallEntry> getLogs(String matchedId) throws IOException, InterruptedException {
        return getLogs(matchedId, null);
    }

    /**
     * Returns recorded logs that matched the mock with {@code matchedId} in mock pack {@code pack}
     * ({@code host/namespace/name}, sent as {@code ?pack=}); a {@code null} pack means the local mock.
     */
    public List<CallEntry> getLogs(String matchedId, String pack) throws IOException, InterruptedException {
        return toCallEntries(getJsonList(withQuery("/api/logs", "matched_id", matchedId, "pack", pack), new TypeReference<List<CallEntryDto>>() { }));
    }

    public void clearLogs() throws IOException, InterruptedException {
        HttpResponse<String> response = delete("/api/logs");
        requireStatus(response, 200, "clearLogs");
    }

    public int getLogsCount() throws IOException, InterruptedException {
        return getLogsCount(null);
    }

    public int getLogsCount(String matchedId) throws IOException, InterruptedException {
        return getLogsCount(matchedId, null);
    }

    /** As {@link #getLogs(String, String)}, the number of those logs. */
    public int getLogsCount(String matchedId, String pack) throws IOException, InterruptedException {
        return getJson(withQuery("/api/logs/count", "matched_id", matchedId, "pack", pack), CountResponse.class).count;
    }

    public List<Scenario> listScenarios() throws IOException, InterruptedException {
        return toScenarios(getJsonList("/api/scenarios", new TypeReference<List<ScenarioDto>>() { }));
    }

    public Scenario createScenario(Scenario scenario) throws IOException, InterruptedException {
        return toScenario(postAndRead("/api/scenarios", scenario, ScenarioDto.class, 201, "createScenario"));
    }

    public Scenario getScenario(String id) throws IOException, InterruptedException {
        return getScenario(id, null);
    }

    /**
     * Returns the scenario with {@code id} in mock pack {@code pack} ({@code host/namespace/name},
     * sent as {@code ?pack=}); a {@code null} pack means the local scenario.
     */
    public Scenario getScenario(String id, String pack) throws IOException, InterruptedException {
        return toScenario(getJson(withQuery("/api/scenarios/" + encodeSegment(id), "pack", pack), ScenarioDto.class));
    }

    public Scenario updateScenario(String id, Scenario scenario) throws IOException, InterruptedException {
        return toScenario(requestAndRead("PUT", "/api/scenarios/" + encodeSegment(id), scenario, 200, ScenarioDto.class, "updateScenario"));
    }

    public void deleteScenario(String id) throws IOException, InterruptedException {
        HttpResponse<String> response = delete("/api/scenarios/" + encodeSegment(id));
        requireStatus(response, 200, "deleteScenario");
    }

    public ActiveScenariosResponse listActiveScenarios() throws IOException, InterruptedException {
        return toActiveScenariosResponse(getJson("/api/scenarios/active", ActiveScenariosResponseDto.class));
    }

    public void reset() throws IOException, InterruptedException {
        HttpResponse<String> response = post("/api/reset", null);
        requireStatus(response, 200, "reset");
    }

    public void activateScenario(String id) throws IOException, InterruptedException {
        activateScenario(id, null);
    }

    /** Activates a scenario addressed as {@link #getScenario(String, String)} does. */
    public void activateScenario(String id, String pack) throws IOException, InterruptedException {
        HttpResponse<String> response = post(withQuery("/api/scenarios/" + encodeSegment(id) + "/activate", "pack", pack), null);
        requireStatus(response, 200, "activateScenario");
    }

    public void deactivateScenario(String id) throws IOException, InterruptedException {
        deactivateScenario(id, null);
    }

    /** Deactivates a scenario addressed as {@link #getScenario(String, String)} does. */
    public void deactivateScenario(String id, String pack) throws IOException, InterruptedException {
        HttpResponse<String> response = delete(withQuery("/api/scenarios/" + encodeSegment(id) + "/activate", "pack", pack));
        requireStatus(response, 200, "deactivateScenario");
    }

    public void setFault(FaultConfig config) throws IOException, InterruptedException {
        HttpResponse<String> response = post("/api/fault/http", config);
        requireStatus(response, 200, "setFault");
    }

    public void clearFault() throws IOException, InterruptedException {
        HttpResponse<String> response = delete("/api/fault");
        requireStatus(response, new int[]{200, 204}, "clearFault");
    }

    public CallSummary getCalls(String mockId) throws IOException, InterruptedException {
        return getCalls(mockId, null);
    }

    /**
     * Returns the recorded calls of the mock with {@code mockId} in mock pack {@code pack}
     * ({@code host/namespace/name}, sent as {@code ?pack=}); a {@code null} pack means the local mock.
     */
    public CallSummary getCalls(String mockId, String pack) throws IOException, InterruptedException {
        return toCallSummary(getJson(withQuery("/api/calls/http/" + encodeSegment(mockId), "pack", pack), CallSummaryDto.class));
    }

    public void clearCalls(String mockId) throws IOException, InterruptedException {
        clearCalls(mockId, null);
    }

    /** Clears the recorded calls of a mock, addressed as {@link #getCalls(String, String)} does. */
    public void clearCalls(String mockId, String pack) throws IOException, InterruptedException {
        HttpResponse<String> response = delete(withQuery("/api/calls/http/" + encodeSegment(mockId), "pack", pack));
        requireStatus(response, 200, "clearCalls");
    }

    public void clearAllCalls() throws IOException, InterruptedException {
        HttpResponse<String> response = delete("/api/calls/http");
        requireStatus(response, 200, "clearAllCalls");
    }

    public CallSummary waitForCalls(String mockId, int count, Duration timeout) throws IOException, InterruptedException {
        return waitForCalls(mockId, count, timeout, null);
    }

    /** Waits on a mock addressed as {@link #getCalls(String, String)} does. */
    public CallSummary waitForCalls(String mockId, int count, Duration timeout, String pack) throws IOException, InterruptedException {
        HttpResponse<String> response = post(
                withQuery("/api/calls/http/" + encodeSegment(mockId) + "/wait", "pack", pack),
                new WaitForCallsRequest(count, timeout.toMillis() + "ms"));
        if (response.statusCode() == 408) {
            throw new IOException("waitForCalls: timeout waiting for " + count + " call(s) on '" + mockId + "'");
        }
        requireStatus(response, 200, "waitForCalls");
        return toCallSummary(readJson(response.body(), CallSummaryDto.class));
    }

    String getConfiguredYaml() {
        return configuredYaml;
    }

    private void applyConfig(String yaml) {
        // Copied to the container, with the packs, by configure().
        this.configuredYaml = yaml;
    }

    private HttpResponse<String> get(String path) throws IOException, InterruptedException {
        return request("GET", path, null);
    }

    private HttpResponse<String> post(String path, Object body) throws IOException, InterruptedException {
        return request("POST", path, body);
    }

    private HttpResponse<String> put(String path, Object body) throws IOException, InterruptedException {
        return request("PUT", path, body);
    }

    private HttpResponse<String> patch(String path, Object body) throws IOException, InterruptedException {
        return request("PATCH", path, body);
    }

    private HttpResponse<String> delete(String path) throws IOException, InterruptedException {
        return request("DELETE", path, null);
    }

    private HttpResponse<String> request(String method, String path, Object body) throws IOException, InterruptedException {
        HttpRequest.BodyPublisher publisher = body == null
                ? HttpRequest.BodyPublishers.noBody()
                : HttpRequest.BodyPublishers.ofString(writeJson(body));

        HttpRequest.Builder builder = HttpRequest.newBuilder()
                .uri(URI.create(getApiBase() + path))
                .method(method, publisher)
                .timeout(Duration.ofSeconds(10));

        if (body != null) {
            builder.header("Content-Type", "application/json");
        }

        return httpClient.send(builder.build(), HttpResponse.BodyHandlers.ofString());
    }

    private <T> T getJson(String path, Class<T> type) throws IOException, InterruptedException {
        return getJson(path, type, "GET " + path);
    }

    private <T> T getJson(String path, Class<T> type, String action) throws IOException, InterruptedException {
        HttpResponse<String> response = get(path);
        requireStatus(response, 200, action);
        return readJson(response.body(), type);
    }

    private <T> T getJson(String path, TypeReference<T> type, String action) throws IOException, InterruptedException {
        HttpResponse<String> response = get(path);
        requireStatus(response, 200, action);
        return readJson(response.body(), type);
    }

    private <T> List<T> getJsonList(String path, TypeReference<List<T>> type) throws IOException, InterruptedException {
        HttpResponse<String> response = get(path);
        requireStatus(response, 200, "GET " + path);
        return readJson(response.body(), type);
    }

    private <T> T postAndRead(String path, Object body, Class<T> type, int expectedStatus, String action)
            throws IOException, InterruptedException {
        return requestAndRead("POST", path, body, expectedStatus, type, action);
    }

    private <T> T postAndRead(String path, Object body, TypeReference<T> type, int expectedStatus, String action)
            throws IOException, InterruptedException {
        HttpResponse<String> response = post(path, body);
        requireStatus(response, expectedStatus, action);
        return readJson(response.body(), type);
    }

    private <T> T requestAndRead(String method, String path, Object body, int expectedStatus, Class<T> type, String action)
            throws IOException, InterruptedException {
        HttpResponse<String> response = request(method, path, body);
        requireStatus(response, expectedStatus, action);
        return readJson(response.body(), type);
    }

    private static void requireStatus(HttpResponse<String> response, int status, String action) throws IOException {
        requireStatus(response, new int[]{status}, action);
    }

    private static void requireStatus(HttpResponse<String> response, int[] statuses, String action) throws IOException {
        for (int status : statuses) {
            if (response.statusCode() == status) {
                return;
            }
        }
        throw new IOException(action + " failed: HTTP " + response.statusCode() + " — " + response.body());
    }

    private static String encodeSegment(String value) {
        return urlEncode(value).replace("+", "%20").replace("%7E", "~");
    }

    private static String urlEncode(String value) {
        return URLEncoder.encode(value, StandardCharsets.UTF_8);
    }

    static String toJson(Mock mock) {
        return writeJson(mock);
    }

    static String toJson(FaultConfig fault) {
        return writeJson(fault);
    }

    private static String writeJson(Object value) {
        try {
            return OBJECT_MAPPER.writeValueAsString(value);
        } catch (JsonProcessingException e) {
            throw new IllegalArgumentException("Unable to serialize value as JSON", e);
        }
    }

    private static <T> T readJson(String json, Class<T> type) throws IOException {
        return OBJECT_MAPPER.readValue(json, type);
    }

    private static <T> T readJson(String json, TypeReference<T> type) throws IOException {
        return OBJECT_MAPPER.readValue(json, type);
    }

    private static List<Mock> toMocks(List<MockDto> dtos) {
        if (dtos == null || dtos.isEmpty()) {
            return Collections.emptyList();
        }
        return dtos.stream().map(MocklyContainer::toMock).collect(Collectors.toList());
    }

    private static Mock toMock(MockDto dto) {
        return Mock.builder(
                dto.id,
                toMockRequest(dto.request),
                toMockResponse(dto.response))
                .build();
    }

    private static MockRequest toMockRequest(MockRequestDto dto) {
        MockRequest.Builder builder = MockRequest.builder(dto.method, dto.path);
        builder.headers(safeMap(dto.headers));
        return builder.build();
    }

    private static MockResponse toMockResponse(MockResponseDto dto) {
        MockResponse.Builder builder = MockResponse.builder(dto.status);
        if (dto.body != null) {
            builder.body(dto.body);
        }
        builder.headers(safeMap(dto.headers));
        if (dto.delay != null) {
            builder.delay(dto.delay);
        }
        return builder.build();
    }

    /** Parses a {@code GET /api/mocks/http} response body. */
    static List<Mock> parseMocks(String json) throws IOException {
        return toMocks(readJson(json, new TypeReference<List<MockDto>>() { }));
    }

    /** Parses a {@code /api/logs} response body. */
    static List<CallEntry> parseCallEntries(String json) throws IOException {
        return toCallEntries(readJson(json, new TypeReference<List<CallEntryDto>>() { }));
    }

    private static List<CallEntry> toCallEntries(List<CallEntryDto> dtos) {
        if (dtos == null || dtos.isEmpty()) {
            return Collections.emptyList();
        }
        return dtos.stream().map(MocklyContainer::toCallEntry).collect(Collectors.toList());
    }

    private static CallEntry toCallEntry(CallEntryDto dto) {
        return new CallEntry(
                dto.id,
                dto.timestamp,
                dto.protocol,
                dto.method,
                dto.path,
                dto.status,
                dto.durationMs,
                safeMap(dto.headers),
                dto.body,
                dto.matchedId,
                safeMap(dto.pathParams),
                dto.matchedSource);
    }

    private static List<Scenario> toScenarios(List<ScenarioDto> dtos) {
        if (dtos == null || dtos.isEmpty()) {
            return Collections.emptyList();
        }
        return dtos.stream().map(MocklyContainer::toScenario).collect(Collectors.toList());
    }

    private static Scenario toScenario(ScenarioDto dto) {
        Scenario.Builder builder = Scenario.builder(dto.id, dto.name);
        if (dto.description != null) {
            builder.description(dto.description);
        }
        for (ScenarioPatchDto patch : safeList(dto.patches)) {
            builder.patch(toScenarioPatch(patch));
        }
        return builder.build();
    }

    private static ScenarioPatch toScenarioPatch(ScenarioPatchDto dto) {
        ScenarioPatch.Builder builder = ScenarioPatch.builder(dto.mockId);
        if (dto.status != null) {
            builder.status(dto.status);
        }
        if (dto.body != null) {
            builder.body(dto.body);
        }
        builder.headers(safeMap(dto.headers));
        if (dto.delay != null) {
            builder.delay(dto.delay);
        }
        if (dto.disabled != null) {
            builder.disabled(dto.disabled);
        }
        return builder.build();
    }

    private static ActiveScenariosResponse toActiveScenariosResponse(ActiveScenariosResponseDto dto) {
        return new ActiveScenariosResponse(safeList(dto.active), toScenarios(dto.scenarios));
    }

    private static CallSummary toCallSummary(CallSummaryDto dto) {
        return new CallSummary(dto.mockId, dto.count, toCallEntries(dto.calls));
    }

    private static Map<String, String> safeMap(Map<String, String> map) {
        return map == null ? Collections.emptyMap() : map;
    }

    private static <T> List<T> safeList(List<T> list) {
        return list == null ? Collections.emptyList() : list;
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
            sb.append(sep).append(namesAndValues[i]).append('=').append(urlEncode(value));
            sep = '&';
        }
        return sb.toString();
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class CountResponse {
        public int count;
    }

    private static final class WaitForCallsRequest {
        public final int count;
        public final String timeout;

        private WaitForCallsRequest(int count, String timeout) {
            this.count = count;
            this.timeout = timeout;
        }
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class MockDto {
        public String id;
        public MockRequestDto request;
        public MockResponseDto response;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class MockRequestDto {
        public String method;
        public String path;
        public Map<String, String> headers;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class MockResponseDto {
        public int status;
        public String body;
        public Map<String, String> headers;
        public String delay;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class ScenarioDto {
        public String id;
        public String name;
        public String description;
        public List<ScenarioPatchDto> patches;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class ScenarioPatchDto {
        public String mockId;
        public Integer status;
        public String body;
        public Map<String, String> headers;
        public String delay;
        public Boolean disabled;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class ActiveScenariosResponseDto {
        public List<String> active;
        public List<ScenarioDto> scenarios;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class CallSummaryDto {
        public String mockId;
        public long count;
        public List<CallEntryDto> calls;
    }

    // A newer server adds fields (effective_path, source, near_misses, ...):
    // ignore the ones this client does not model instead of failing.
    @JsonIgnoreProperties(ignoreUnknown = true)
    private static final class CallEntryDto {
        public String id;
        public String timestamp;
        public String protocol;
        public String method;
        public String path;
        public int status;
        public long durationMs;
        public Map<String, String> headers;
        public String body;
        public String matchedId;
        public Map<String, String> pathParams;
        public String matchedSource;
    }
}
