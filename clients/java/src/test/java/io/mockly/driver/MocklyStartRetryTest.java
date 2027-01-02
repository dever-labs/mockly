package io.mockly.driver;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.io.TempDir;

import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.Path;
import java.util.List;

import static org.junit.jupiter.api.Assertions.*;

/**
 * The port-conflict retry, against the fake mockly (clients/fake-mockly, see {@link FakeMockly}): with
 * its port-conflicts file holding N, the first N starts exit with mockly's "address already in
 * use" error; every start appends its api port to attempts.
 */
class MocklyStartRetryTest {

    @TempDir
    Path dir;
    Path fake;

    @BeforeEach
    void installFake() throws Exception {
        fake = FakeMockly.installIn(dir);
    }

    private List<String> starts() throws IOException {
        return Files.readAllLines(dir.resolve("attempts"));
    }

    @Test
    void aPortConflictIsRetriedOnNewPorts() throws Exception {
        Files.writeString(dir.resolve("port-conflicts"), "1");
        MocklyServer server = MocklyServer.create(MocklyConfig.builder().binaryPath(fake.toString()).build());
        try {
            List<String> starts = starts();
            assertEquals(2, starts.size(), starts.toString());
            assertNotEquals(starts.get(0), starts.get(1), "the retry should pick new ports");
            assertEquals(String.valueOf(server.apiPort), starts.get(1));
        } finally {
            server.stop();
        }
    }

    @Test
    void givesUpAfterThreePortConflicts() throws Exception {
        Files.writeString(dir.resolve("port-conflicts"), "5");
        IOException e = assertThrows(IOException.class,
                () -> MocklyServer.create(MocklyConfig.builder().binaryPath(fake.toString()).build()));
        assertEquals(3, starts().size());
        assertTrue(e.getMessage().contains("after 3 attempts"), e.getMessage());
        assertTrue(e.getCause().getMessage().contains("address already in use"), e.getCause().getMessage());
    }

    @Test
    void anotherStartupErrorIsNotRetried() throws Exception {
        Files.writeString(dir.resolve("fail"), "Error: invalid config: boom");
        IOException e = assertThrows(IOException.class,
                () -> MocklyServer.create(MocklyConfig.builder().binaryPath(fake.toString()).build()));
        assertEquals(1, starts().size());
        assertTrue(e.getMessage().contains("invalid config: boom"), e.getMessage());
    }

    @Test
    void configuredPortsAreNotRetried() throws Exception {
        Files.writeString(dir.resolve("port-conflicts"), "1");
        IOException e = assertThrows(IOException.class, () -> MocklyServer.create(MocklyConfig.builder()
                .binaryPath(fake.toString()).httpPort(freePort()).apiPort(freePort()).build()));
        assertEquals(1, starts().size());
        assertTrue(e.getMessage().contains("address already in use"), e.getMessage());
    }

    private static int freePort() throws IOException {
        try (java.net.ServerSocket s = new java.net.ServerSocket(0)) {
            return s.getLocalPort();
        }
    }
}
