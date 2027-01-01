package io.mockly.driver;

import java.io.IOException;
import java.io.InputStream;
import java.net.ProxySelector;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.StandardCopyOption;
import java.nio.file.attribute.PosixFilePermission;
import java.security.DigestInputStream;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.time.Duration;
import java.util.EnumSet;
import java.util.Map;
import java.util.Set;

/**
 * Downloads and locates the Mockly binary.
 *
 * <h2>Proxy support</h2>
 * {@code HttpClient} uses {@link ProxySelector#getDefault()}, which on most JVMs picks up
 * the {@code https.proxyHost} / {@code https.proxyPort} system properties.
 * Set them via {@code -Dhttps.proxyHost=proxy.example.com -Dhttps.proxyPort=8080},
 * or export {@code HTTPS_PROXY} before starting the JVM on systems where the JVM
 * inherits the environment-based proxy selector.
 */
public class MocklyInstaller {

    public static final String DEFAULT_VERSION = "v0.18.0"; // x-release-please-version

    private static final String DEFAULT_DOWNLOAD_BASE =
            "https://github.com/dever-labs/mockly/releases/download";

    // -------------------------------------------------------------------------
    // Public API
    // -------------------------------------------------------------------------

    /**
     * Returns the path to an installed binary, or {@code null} if none is found.
     * Search order:
     * <ol>
     *   <li>{@code MOCKLY_BINARY_PATH} environment variable</li>
     *   <li>{@code <binDir>/mockly[.exe]}</li>
     *   <li>{@code ./bin/mockly[.exe]}</li>
     * </ol>
     * @param binDir directory to search for the binary; may be {@code null}
     * @return absolute path to the binary, or {@code null} if not found
     */
    public static String getBinaryPath(String binDir) {
        return getBinaryPath(binDir, System.getenv());
    }

    /** Package-private overload for testing (accepts an explicit env map). */
    static String getBinaryPath(String binDir, Map<String, String> env) {
        String fromEnv = env.get("MOCKLY_BINARY_PATH");
        if (fromEnv != null && Files.isExecutable(Paths.get(fromEnv))) {
            return fromEnv;
        }

        String exeName = isWindows() ? "mockly.exe" : "mockly";

        if (binDir != null) {
            Path candidate = Paths.get(binDir, exeName);
            if (Files.isExecutable(candidate)) {
                return candidate.toAbsolutePath().toString();
            }
        }

        Path fallback = Paths.get("bin", exeName);
        if (Files.isExecutable(fallback)) {
            return fallback.toAbsolutePath().toString();
        }

        return null;
    }

    /**
     * Ensures the binary is available. Returns its path.
     * Throws if {@code MOCKLY_NO_INSTALL} is set and the binary is not already staged.
     * A download is checked against the SHA-256 the release's {@code checksums.txt} lists
     * for it, and installed only when it matches.
     * @param opts installation options (binary directory, version)
     * @return absolute path to the installed binary
     * @throws IOException if the binary is not found, {@code MOCKLY_NO_INSTALL} is set, or the download fails or doesn't match its checksum
     */
    public static String install(InstallOptions opts) throws IOException {
        return install(opts, System.getenv());
    }

    /** Package-private overload for testing. */
    static String install(InstallOptions opts, Map<String, String> env) throws IOException {
        // 1. Honour an explicit staged binary.
        String fromEnv = env.get("MOCKLY_BINARY_PATH");
        if (fromEnv != null) {
            Path p = Paths.get(fromEnv);
            if (Files.exists(p)) {
                return p.toAbsolutePath().toString();
            }
            throw new IOException("MOCKLY_BINARY_PATH is set to '" + fromEnv
                    + "' but the file does not exist.");
        }

        // 2. Already installed?
        String existing = getBinaryPath(opts.getBinDir(), env);
        if (existing != null) {
            return existing;
        }

        // 3. MOCKLY_NO_INSTALL guard.
        if (env.containsKey("MOCKLY_NO_INSTALL")) {
            throw new IOException(
                    "Mockly binary not found and MOCKLY_NO_INSTALL is set. "
                    + "Pre-stage the binary or set MOCKLY_BINARY_PATH.");
        }

        // 4. Determine version and download URL.
        String version = env.getOrDefault("MOCKLY_VERSION",
                opts.getVersion() != null ? opts.getVersion() : DEFAULT_VERSION);
        String baseUrl = env.getOrDefault("MOCKLY_DOWNLOAD_BASE_URL", DEFAULT_DOWNLOAD_BASE);
        boolean allowInsecure = "1".equals(env.get(ALLOW_INSECURE_ENV));
        requireSecure(URI.create(baseUrl), allowInsecure);

        String asset = getAssetName();
        String releaseUrl = baseUrl.replaceAll("/+$", "") + "/" + version;

        // 5. Download to a temporary file next to the destination, check it against the
        //    release's checksums.txt, and only then move it into place: a truncated or
        //    tampered download must never be left where getBinaryPath would find it.
        Path binDir = Paths.get(opts.getBinDir());
        Files.createDirectories(binDir);

        String exeName = isWindows() ? "mockly.exe" : "mockly";
        Path dest = binDir.resolve(exeName);

        HttpClient client = newHttpClient();
        String checksums = new String(download(client, releaseUrl + "/" + CHECKSUMS_FILE, CHECKSUMS_FILE, allowInsecure),
                StandardCharsets.UTF_8);
        String expected = expectedChecksum(checksums, asset);
        if (expected == null) {
            throw new IOException(CHECKSUMS_FILE + " at " + releaseUrl + " has no entry for " + asset);
        }

        Path tmp = Files.createTempFile(binDir, ".mockly-download-", ".tmp");
        try {
            String actual = downloadTo(client, releaseUrl + "/" + asset, tmp, allowInsecure);
            if (!actual.equalsIgnoreCase(expected)) {
                throw new IOException("Checksum mismatch for " + releaseUrl + "/" + asset
                        + ": expected sha256 " + expected + ", got " + actual
                        + " (truncated or corrupt download?)");
            }
            // 6. Make executable on POSIX systems.
            makeExecutable(tmp);
            Files.move(tmp, dest, StandardCopyOption.REPLACE_EXISTING);
        } finally {
            Files.deleteIfExists(tmp);
        }

        return dest.toAbsolutePath().toString();
    }

    // -------------------------------------------------------------------------
    // Internal helpers
    // -------------------------------------------------------------------------

    /** The name goreleaser gives every release's checksum file (.goreleaser.yaml {@code checksum}). */
    static final String CHECKSUMS_FILE = "checksums.txt";

    static String getAssetName() {
        return getAssetName(System.getProperty("os.name", ""), System.getProperty("os.arch", ""));
    }

    /**
     * The release asset for an {@code os.name}/{@code os.arch} pair, named as .goreleaser.yaml's
     * {@code mockly-{{ .Os }}-{{ .Arch }}} binary archives are (with {@code .exe} on Windows).
     * There is no windows/arm64 build, so Windows always gets the amd64 binary.
     */
    static String getAssetName(String osName, String osArch) {
        String os = osName.toLowerCase(java.util.Locale.ROOT);
        String arch = osArch.toLowerCase(java.util.Locale.ROOT);

        boolean isWindows = os.contains("win");
        boolean isMac = os.contains("mac") || os.contains("darwin");
        boolean isArm = arch.contains("aarch64") || arch.contains("arm");

        if (isWindows) {
            return "mockly-windows-amd64.exe";
        } else if (isMac) {
            return isArm ? "mockly-darwin-arm64" : "mockly-darwin-amd64";
        } else {
            // Linux or unknown — default to Linux.
            return isArm ? "mockly-linux-arm64" : "mockly-linux-amd64";
        }
    }

    /**
     * The sha256 that a goreleaser {@code checksums.txt} ({@code <hex>  <name>} per line) lists
     * for {@code asset}, or {@code null} when it lists none.
     */
    static String expectedChecksum(String checksums, String asset) {
        for (String line : checksums.split("\\r?\\n")) {
            String[] parts = line.trim().split("\\s+");
            if (parts.length == 2 && parts[1].replaceFirst("^\\*", "").equals(asset)) {
                return parts[0];
            }
        }
        return null;
    }

    private static void makeExecutable(Path file) throws IOException {
        if (isWindows()) {
            return;
        }
        try {
            Set<PosixFilePermission> perms = EnumSet.of(
                    PosixFilePermission.OWNER_READ,
                    PosixFilePermission.OWNER_WRITE,
                    PosixFilePermission.OWNER_EXECUTE,
                    PosixFilePermission.GROUP_READ,
                    PosixFilePermission.GROUP_EXECUTE,
                    PosixFilePermission.OTHERS_READ,
                    PosixFilePermission.OTHERS_EXECUTE
            );
            Files.setPosixFilePermissions(file, perms);
        } catch (UnsupportedOperationException ignored) {
            // Non-POSIX filesystem; skip.
        }
    }

    private static HttpClient newHttpClient() {
        return HttpClient.newBuilder()
                .proxy(ProxySelector.getDefault())
                // Followed by get(), which checks each hop's scheme.
                .followRedirects(HttpClient.Redirect.NEVER)
                .connectTimeout(Duration.ofSeconds(30))
                .build();
    }

    /** Set to {@code 1} to download over plain http (a mirror without TLS). */
    static final String ALLOW_INSECURE_ENV = "MOCKLY_ALLOW_INSECURE_DOWNLOAD";

    private static final int MAX_REDIRECTS = 10;

    /**
     * Refuses a URL that isn't https unless {@code MOCKLY_ALLOW_INSECURE_DOWNLOAD=1}: checksums.txt
     * comes from the same origin as the binary, so over http it proves nothing.
     */
    static void requireSecure(URI url, boolean allowInsecure) throws IOException {
        if (!"https".equalsIgnoreCase(url.getScheme()) && !allowInsecure) {
            throw new IOException("Refusing to download Mockly from " + url
                    + ": not https. Use an https mirror, or set " + ALLOW_INSECURE_ENV
                    + "=1 to allow it (checksums.txt then comes over the same insecure connection).");
        }
    }

    /** GETs {@code url}, following redirects itself so that an https→http hop is refused too. */
    private static HttpResponse<InputStream> get(HttpClient client, String url, String what, boolean allowInsecure)
            throws IOException {
        URI uri = URI.create(url);
        for (int hop = 0; ; hop++) {
            requireSecure(uri, allowInsecure);
            HttpRequest request = HttpRequest.newBuilder()
                    .uri(uri)
                    .GET()
                    .timeout(Duration.ofMinutes(5))
                    .build();
            HttpResponse<InputStream> response;
            try {
                response = client.send(request, HttpResponse.BodyHandlers.ofInputStream());
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new IOException("Download interrupted", e);
            }
            int status = response.statusCode();
            java.util.Optional<String> location = response.headers().firstValue("Location");
            if (status >= 300 && status < 400 && location.isPresent()) {
                response.body().close();
                if (hop == MAX_REDIRECTS) {
                    throw new IOException("Too many redirects downloading " + what + " from " + url);
                }
                uri = uri.resolve(location.get());
                continue;
            }
            if (status < 200 || status >= 300) {
                response.body().close();
                throw new IOException("Failed to download " + what + " from " + uri
                        + " — HTTP " + status
                        + (status == 404
                                ? " (a MOCKLY_DOWNLOAD_BASE_URL mirror must serve " + CHECKSUMS_FILE
                                        + " alongside the binaries)"
                                : ""));
            }
            return response;
        }
    }

    private static byte[] download(HttpClient client, String url, String what, boolean allowInsecure)
            throws IOException {
        try (InputStream in = get(client, url, what, allowInsecure).body()) {
            return in.readAllBytes();
        }
    }

    /** Streams {@code url} to {@code dest} and returns the sha256 (hex) of what it wrote. */
    private static String downloadTo(HttpClient client, String url, Path dest, boolean allowInsecure)
            throws IOException {
        MessageDigest sha256;
        try {
            sha256 = MessageDigest.getInstance("SHA-256");
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 is not available", e); // every JVM has it
        }
        try (InputStream in = new DigestInputStream(get(client, url, "Mockly binary", allowInsecure).body(), sha256)) {
            Files.copy(in, dest, StandardCopyOption.REPLACE_EXISTING);
        }
        StringBuilder hex = new StringBuilder();
        for (byte b : sha256.digest()) {
            hex.append(String.format("%02x", b));
        }
        return hex.toString();
    }

    static boolean isWindows() {
        return System.getProperty("os.name", "").toLowerCase().contains("win");
    }

    // -------------------------------------------------------------------------
    // InstallOptions
    // -------------------------------------------------------------------------

    public static class InstallOptions {
        private final String binDir;
        private final String version;

        private InstallOptions(Builder builder) {
            this.binDir = builder.binDir;
            this.version = builder.version;
        }

        public String getBinDir() { return binDir; }
        public String getVersion() { return version; }

        public static Builder builder() { return new Builder(); }

        public static class Builder {
            private String binDir = "bin";
            private String version = DEFAULT_VERSION;

            public Builder binDir(String binDir) { this.binDir = binDir; return this; }
            public Builder version(String version) { this.version = version; return this; }

            public InstallOptions build() { return new InstallOptions(this); }
        }
    }
}
