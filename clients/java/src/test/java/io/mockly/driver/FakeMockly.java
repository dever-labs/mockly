package io.mockly.driver;

import org.junit.jupiter.api.Assumptions;

import java.io.File;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.Paths;
import java.nio.file.StandardCopyOption;

import static org.junit.jupiter.api.Assertions.fail;

/**
 * The fake mockly the unit tests start instead of the real binary: the Go program in
 * clients/fake-mockly, shared by every SDK. It is MOCKLY_FAKE_BINARY when that is set, else built
 * with {@code go build} once per test run. Without Go the tests using it are skipped, or fail on
 * CI ({@code CI=true}).
 */
final class FakeMockly {
    private static final boolean WINDOWS = System.getProperty("os.name").toLowerCase().contains("win");
    private static Path built;
    private static String unavailable;

    private FakeMockly() {
    }

    /** Copies the fake into {@code dir} (it reads its control files from beside itself) and returns the copy. */
    static Path installIn(Path dir) throws IOException {
        Path fake = dir.resolve(WINDOWS ? "mockly.exe" : "mockly");
        Files.copy(binary(), fake, StandardCopyOption.REPLACE_EXISTING);
        fake.toFile().setExecutable(true);
        return fake;
    }

    private static synchronized Path binary() {
        if (built == null && unavailable == null) {
            String env = System.getenv("MOCKLY_FAKE_BINARY");
            if (env != null && !env.isEmpty()) {
                built = Paths.get(env);
            } else {
                try {
                    built = build();
                } catch (IOException | InterruptedException e) {
                    unavailable = e.getMessage();
                }
            }
        }
        if (built == null) {
            if ("true".equalsIgnoreCase(System.getenv("CI"))) {
                fail("the fake mockly is not available on CI: " + unavailable);
            }
            Assumptions.assumeTrue(false, "the fake mockly is not available: " + unavailable);
        }
        return built;
    }

    private static Path build() throws IOException, InterruptedException {
        // The tests run from clients/java.
        Path src = Paths.get("..", "fake-mockly").toAbsolutePath().normalize();
        Path out = Files.createTempDirectory("mockly-fake-").resolve(WINDOWS ? "fake-mockly.exe" : "fake-mockly");
        Process p;
        try {
            p = new ProcessBuilder("go", "build", "-o", out.toString(), ".")
                    .directory(src.toFile()).redirectErrorStream(true).start();
        } catch (IOException e) {
            throw new IOException("cannot run go (" + e.getMessage() + "); set MOCKLY_FAKE_BINARY to a built "
                    + src + File.separator + " instead");
        }
        String output = new String(p.getInputStream().readAllBytes());
        if (p.waitFor() != 0) {
            throw new IOException("go build in " + src + " failed: " + output);
        }
        return out;
    }
}
