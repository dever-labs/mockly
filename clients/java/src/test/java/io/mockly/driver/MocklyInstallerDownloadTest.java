package io.mockly.driver;

import com.sun.net.httpserver.HttpServer;
import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import java.io.IOException;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.security.MessageDigest;
import java.util.ArrayList;
import java.util.Collections;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.stream.Stream;

import static org.junit.jupiter.api.Assertions.*;

/**
 * The download path of {@link MocklyInstaller#install}, against a local release server that
 * {@code MOCKLY_DOWNLOAD_BASE_URL} points at: {@code /<version>/checksums.txt} and
 * {@code /<version>/<asset>}, as goreleaser publishes them.
 */
class MocklyInstallerDownloadTest {

    private static final String VERSION = "v9.9.9";
    private static final byte[] BINARY = "#!/bin/sh\necho fake mockly\n".getBytes(StandardCharsets.UTF_8);

    @TempDir
    Path binDir;

    HttpServer server;
    /** Path to response: status and body. */
    final Map<String, Object[]> routes = new HashMap<>();
    final List<String> requested = Collections.synchronizedList(new ArrayList<>());
    /** Path to the Location a 302 sends it to. */
    final Map<String, String> redirects = new HashMap<>();

    @BeforeEach
    void startServer() throws IOException {
        server = HttpServer.create(new InetSocketAddress(InetAddress.getLoopbackAddress(), 0), 0);
        server.createContext("/", ex -> {
            requested.add(ex.getRequestURI().getPath());
            String to = redirects.get(ex.getRequestURI().getPath());
            if (to != null) {
                ex.getResponseHeaders().add("Location", to);
                ex.sendResponseHeaders(302, -1);
                ex.close();
                return;
            }
            Object[] r = routes.get(ex.getRequestURI().getPath());
            if (r == null) {
                ex.sendResponseHeaders(404, -1);
                ex.close();
                return;
            }
            byte[] body = (byte[]) r[1];
            ex.sendResponseHeaders((int) r[0], body.length);
            try (OutputStream out = ex.getResponseBody()) {
                out.write(body);
            }
        });
        server.start();
    }

    @AfterEach
    void stopServer() {
        server.stop(0);
    }

    private static String sha256(byte[] data) throws Exception {
        StringBuilder sb = new StringBuilder();
        for (byte b : MessageDigest.getInstance("SHA-256").digest(data)) sb.append(String.format("%02x", b));
        return sb.toString();
    }

    private String baseUrl() {
        return "http://127.0.0.1:" + server.getAddress().getPort();
    }

    private void serve(String name, byte[] body) {
        routes.put("/" + VERSION + "/" + name, new Object[]{200, body});
    }

    private void serveChecksumsFor(byte[] binary) throws Exception {
        String asset = MocklyInstaller.getAssetName();
        serve(MocklyInstaller.CHECKSUMS_FILE, (sha256("other") + "  mockly-other-os\n"
                + sha256(binary) + "  " + asset + "\n").getBytes(StandardCharsets.UTF_8));
    }

    private static String sha256(String s) throws Exception {
        return sha256(s.getBytes(StandardCharsets.UTF_8));
    }

    /** Installs from {@code base}: a plain-http test server, so with the insecure opt-in. */
    private String install(String base) throws IOException {
        Map<String, String> env = new HashMap<>();
        env.put(MocklyInstaller.ALLOW_INSECURE_ENV, "1");
        env.put("MOCKLY_DOWNLOAD_BASE_URL", base);
        env.put("MOCKLY_VERSION", VERSION);
        return MocklyInstaller.install(MocklyInstaller.InstallOptions.builder().binDir(binDir.toString()).build(), env);
    }

    private Path dest() {
        return binDir.resolve(MocklyInstaller.isWindows() ? "mockly.exe" : "mockly");
    }

    /** Nothing but what install should leave: no partial binary, no temp file. */
    private void assertNothingInstalled() throws IOException {
        try (Stream<Path> files = Files.list(binDir)) {
            assertEquals(List.of(), files.collect(java.util.stream.Collectors.toList()));
        }
    }

    @Test
    void downloadsVerifiesAndMakesTheBinaryExecutable() throws Exception {
        serve(MocklyInstaller.getAssetName(), BINARY);
        serveChecksumsFor(BINARY);

        String path = install(baseUrl() + "/"); // a trailing slash is tolerated

        assertEquals(dest().toAbsolutePath().toString(), path);
        assertArrayEquals(BINARY, Files.readAllBytes(dest()));
        if (!MocklyInstaller.isWindows()) {
            assertTrue(Files.isExecutable(dest()), "the binary should be made executable");
        }
        assertTrue(requested.contains("/" + VERSION + "/" + MocklyInstaller.getAssetName()), requested.toString());
        assertTrue(requested.contains("/" + VERSION + "/checksums.txt"), requested.toString());
        try (Stream<Path> files = Files.list(binDir)) {
            assertEquals(1, files.count(), "no temp file should be left behind");
        }
        // Installed: the next install finds it without downloading again.
        requested.clear();
        assertEquals(path, install(baseUrl()));
        assertEquals(List.of(), requested);
    }

    @Test
    void anHttpMirrorIsRefusedWithoutTheOptIn() throws Exception {
        serve(MocklyInstaller.getAssetName(), BINARY);
        serveChecksumsFor(BINARY);
        Map<String, String> env = new HashMap<>();
        env.put("MOCKLY_DOWNLOAD_BASE_URL", baseUrl());
        env.put("MOCKLY_VERSION", VERSION);
        IOException e = assertThrows(IOException.class, () -> MocklyInstaller.install(
                MocklyInstaller.InstallOptions.builder().binDir(binDir.toString()).build(), env));
        assertTrue(e.getMessage().contains("not https") && e.getMessage().contains("MOCKLY_ALLOW_INSECURE_DOWNLOAD=1"),
                e.getMessage());
        assertEquals(List.of(), requested, "nothing should be fetched over http");
        assertNothingInstalled();

        env.put(MocklyInstaller.ALLOW_INSECURE_ENV, "true"); // only 1 opts in
        assertThrows(IOException.class, () -> MocklyInstaller.install(
                MocklyInstaller.InstallOptions.builder().binDir(binDir.toString()).build(), env));
    }

    @Test
    void onlyHttpsPassesWithoutTheOptIn() throws Exception {
        MocklyInstaller.requireSecure(java.net.URI.create("https://github.com/x"), false);
        // What a redirect from an https mirror to http is checked with, hop by hop.
        IOException e = assertThrows(IOException.class,
                () -> MocklyInstaller.requireSecure(java.net.URI.create("http://mirror.example/x"), false));
        assertTrue(e.getMessage().contains("http://mirror.example/x"), e.getMessage());
        MocklyInstaller.requireSecure(java.net.URI.create("http://mirror.example/x"), true);
    }

    @Test
    void redirectsAreFollowed() throws Exception {
        String asset = MocklyInstaller.getAssetName();
        redirects.put("/" + VERSION + "/" + asset, "/storage/blob");
        routes.put("/storage/blob", new Object[]{200, BINARY});
        serveChecksumsFor(BINARY);
        install(baseUrl());
        assertArrayEquals(BINARY, Files.readAllBytes(dest()));
        assertTrue(requested.contains("/storage/blob"), requested.toString());
    }

    @Test
    void aMissingBinaryIsAClearError() throws Exception {
        serveChecksumsFor(BINARY);
        IOException e = assertThrows(IOException.class, () -> install(baseUrl()));
        String url = baseUrl() + "/" + VERSION + "/" + MocklyInstaller.getAssetName();
        assertTrue(e.getMessage().contains(url) && e.getMessage().contains("HTTP 404"), e.getMessage());
        assertNothingInstalled();
    }

    @Test
    void aMissingChecksumsFileIsAClearError() throws Exception {
        serve(MocklyInstaller.getAssetName(), BINARY);
        IOException e = assertThrows(IOException.class, () -> install(baseUrl()));
        assertTrue(e.getMessage().contains("checksums.txt") && e.getMessage().contains("HTTP 404"), e.getMessage());
        assertTrue(e.getMessage().contains("mirror must serve checksums.txt alongside the binaries"), e.getMessage());
        assertNothingInstalled();
    }

    @Test
    void aChecksumsFileWithoutTheAssetIsRejected() throws Exception {
        serve(MocklyInstaller.getAssetName(), BINARY);
        serve(MocklyInstaller.CHECKSUMS_FILE, (sha256(BINARY) + "  mockly-plan9-mips\n").getBytes(StandardCharsets.UTF_8));
        IOException e = assertThrows(IOException.class, () -> install(baseUrl()));
        assertTrue(e.getMessage().contains("no entry for " + MocklyInstaller.getAssetName()), e.getMessage());
        assertNothingInstalled();
    }

    @Test
    void aCorruptDownloadFailsTheChecksum() throws Exception {
        serve(MocklyInstaller.getAssetName(), "tampered".getBytes(StandardCharsets.UTF_8));
        serveChecksumsFor(BINARY);
        IOException e = assertThrows(IOException.class, () -> install(baseUrl()));
        assertTrue(e.getMessage().contains("Checksum mismatch") && e.getMessage().contains(sha256(BINARY)),
                e.getMessage());
        assertNothingInstalled();
    }

    @Test
    void aTruncatedDownloadIsNotInstalled() throws Exception {
        // A raw server: it announces the whole binary, sends half of it and hangs up, as a
        // download cut off mid-way does (com.sun's HttpServer keeps such a connection open).
        byte[] checksums = (sha256(BINARY) + "  " + MocklyInstaller.getAssetName() + "\n")
                .getBytes(StandardCharsets.UTF_8);
        try (java.net.ServerSocket raw = new java.net.ServerSocket(0, 50, InetAddress.getLoopbackAddress())) {
            Thread t = new Thread(() -> {
                try {
                    while (true) {
                        // The reader is closed (closing the socket) only after the response is written.
                        try (java.net.Socket s = raw.accept();
                             java.io.BufferedReader in = new java.io.BufferedReader(
                                     new java.io.InputStreamReader(s.getInputStream(), StandardCharsets.US_ASCII))) {
                            String requestLine = in.readLine();
                            for (String l = in.readLine(); l != null && !l.isEmpty(); l = in.readLine()) { }
                            boolean isChecksums = requestLine.contains(MocklyInstaller.CHECKSUMS_FILE);
                            byte[] body = isChecksums ? checksums : BINARY;
                            OutputStream out = s.getOutputStream();
                            out.write(("HTTP/1.1 200 OK\r\nContent-Length: " + body.length
                                    + "\r\nConnection: close\r\n\r\n").getBytes(StandardCharsets.US_ASCII));
                            out.write(body, 0, isChecksums ? body.length : body.length / 2);
                            out.flush();
                        }
                    }
                } catch (IOException closed) {
                    // The test is over.
                }
            });
            t.setDaemon(true);
            t.start();
            assertThrows(IOException.class, () -> install("http://127.0.0.1:" + raw.getLocalPort()));
        }
        assertNothingInstalled();
    }

    // -------------------------------------------------------------------------
    // Asset names
    // -------------------------------------------------------------------------

    @Test
    void assetNamesAreTheReleaseAssets() {
        assertEquals("mockly-linux-amd64", MocklyInstaller.getAssetName("Linux", "amd64"));
        assertEquals("mockly-linux-amd64", MocklyInstaller.getAssetName("Linux", "x86_64"));
        assertEquals("mockly-linux-arm64", MocklyInstaller.getAssetName("Linux", "aarch64"));
        assertEquals("mockly-darwin-amd64", MocklyInstaller.getAssetName("Mac OS X", "x86_64"));
        assertEquals("mockly-darwin-arm64", MocklyInstaller.getAssetName("Mac OS X", "aarch64"));
        assertEquals("mockly-windows-amd64.exe", MocklyInstaller.getAssetName("Windows 11", "amd64"));
        // No windows/arm64 build is released: the amd64 one runs under emulation.
        assertEquals("mockly-windows-amd64.exe", MocklyInstaller.getAssetName("Windows 11", "aarch64"));
    }

    @Test
    void assetNamingMatchesGoreleaser() throws IOException {
        // clients/java is two levels below the repository root, where .goreleaser.yaml is.
        Path goreleaser = Paths.get("..", "..", ".goreleaser.yaml");
        org.junit.jupiter.api.Assumptions.assumeTrue(Files.exists(goreleaser), "not in the mockly repository");
        String yaml = Files.readString(goreleaser).replace("\r\n", "\n");
        assertTrue(yaml.contains("formats: [binary]\n    name_template: \"mockly-{{ .Os }}-{{ .Arch }}\""),
                "the binary archives are no longer named mockly-<os>-<arch>: update getAssetName");
        assertTrue(yaml.contains("checksum:\n  name_template: " + MocklyInstaller.CHECKSUMS_FILE),
                "the checksum file is no longer " + MocklyInstaller.CHECKSUMS_FILE);
        assertTrue(yaml.contains("ignore:\n      - goos: windows\n        goarch: arm64"),
                "windows/arm64 is now built: getAssetName should pick it");
    }
}
