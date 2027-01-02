package io.mockly.driver;

import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.condition.DisabledOnOs;
import org.junit.jupiter.api.condition.OS;
import org.junit.jupiter.api.io.TempDir;

import java.io.IOException;
import java.io.InputStream;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.List;

import static org.junit.jupiter.api.Assertions.*;

/**
 * The port-conflict retry, against the fake mockly (src/test/resources/fake_mockly.py): while
 * its conflict file holds a count above zero, a start exits with mockly's "address already in
 * use" error; every start logs its api port to starts.log.
 */
@DisabledOnOs(OS.WINDOWS)
class MocklyStartRetryTest {

    @TempDir
    Path dir;
    Path fake;

    @BeforeEach
    void installFake() throws Exception {
        fake = dir.resolve("mockly");
        try (InputStream in = getClass().getResourceAsStream("/fake_mockly.py")) {
            Files.copy(in, fake);
        }
        Files.setPosixFilePermissions(fake, PosixFilePermissions.fromString("rwxr-xr-x"));
    }

    private List<String> starts() throws IOException {
        return Files.readAllLines(dir.resolve("starts.log"));
    }

    @Test
    void aPortConflictIsRetriedOnNewPorts() throws Exception {
        Files.writeString(dir.resolve("conflict"), "1");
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
        Files.writeString(dir.resolve("conflict"), "5");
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
        Files.writeString(dir.resolve("conflict"), "1");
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
