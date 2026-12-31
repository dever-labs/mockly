package io.mockly.driver;

import org.junit.jupiter.api.AfterEach;
import org.junit.jupiter.api.BeforeEach;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.condition.DisabledOnOs;
import org.junit.jupiter.api.condition.OS;
import org.junit.jupiter.api.io.TempDir;

import java.io.InputStream;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.nio.file.Path;
import java.nio.file.attribute.PosixFilePermissions;
import java.util.Map;

import static org.junit.jupiter.api.Assertions.*;

/**
 * Starting with mock packs, against a fake mockly (src/test/resources/fake_mockly.py) that
 * records how it was started to record.json beside itself, writes the content of write-lock
 * (if any) as the new mockly.lock, and serves /api/protocols.
 */
@DisabledOnOs(OS.WINDOWS)
class MocklyPacksTest {

    @TempDir
    Path dir;
    Path fake;
    MocklyServer server;

    @BeforeEach
    void installFake() throws Exception {
        fake = dir.resolve("mockly");
        try (InputStream in = getClass().getResourceAsStream("/fake_mockly.py")) {
            Files.copy(in, fake);
        }
        Files.setPosixFilePermissions(fake, PosixFilePermissions.fromString("rwxr-xr-x"));
    }

    @AfterEach
    void stopServer() throws Exception {
        if (server != null) server.stop();
    }

    private MocklyServer start(MocklyConfig.Builder b) throws Exception {
        server = MocklyServer.create(b.binaryPath(fake.toString()).build());
        return server;
    }

    private String record() throws Exception {
        return Files.readString(dir.resolve("record.json"));
    }

    @Test
    void packsAreWrittenToTheConfig() throws Exception {
        start(MocklyConfig.builder().pack("localhost:5000/acme/pay:^1.0.0").pack("team/o'neil"));
        String rec = record();
        assertTrue(rec.contains("packs:\\n  - ref: 'localhost:5000/acme/pay:^1.0.0'\\n  - ref: 'team/o''neil'\\n"), rec);
        assertFalse(rec.contains("--frozen-lockfile"), rec);
        assertFalse(rec.contains("--offline"), rec);
        assertFalse(rec.contains("--deny-yanked"), rec);
    }

    @Test
    void packEntriesAreWrittenToTheConfig() throws Exception {
        MocklyConfig.Builder b = MocklyConfig.builder().pack("a/plain:1.0.0")
                .pack(PackEntry.of("localhost:5000/acme/hooks:1.0.0").withPortOffset(100).withPathPrefix("/hooks")
                        .withAllow(PackEntry.WEBHOOKS, PackEntry.LOCAL_NETWORK));
        assertEquals(java.util.List.of("a/plain:1.0.0", "localhost:5000/acme/hooks:1.0.0"), b.build().getPacks());
        start(b);
        String rec = record();
        assertTrue(rec.contains("packs:\\n  - ref: 'a/plain:1.0.0'\\n  - ref: 'localhost:5000/acme/hooks:1.0.0'\\n"
                + "    path_prefix: '/hooks'\\n    port_offset: 100\\n    allow: ['webhooks', 'local-network']\\n"), rec);
    }

    @Test
    void noPacksNoPacksBlock() throws Exception {
        start(MocklyConfig.builder());
        assertFalse(record().contains("packs:"));
    }

    @Test
    void frozenLockfileAndOfflineFlags() throws Exception {
        start(MocklyConfig.builder().pack("a/b:1.0.0").frozenLockfile(true).offline(true));
        String rec = record();
        assertTrue(rec.contains("\"--frozen-lockfile\"") && rec.contains("\"--offline\""), rec);
        assertFalse(rec.contains("--deny-yanked"), rec);
    }

    @Test
    void denyYankedFlag() throws Exception {
        start(MocklyConfig.builder().pack("a/b:1.0.0").denyYanked(true));
        assertTrue(record().contains("\"--deny-yanked\""));
    }

    @Test
    void denyYankedWithOfflineIsRejectedAtBuild() {
        IllegalStateException e = assertThrows(IllegalStateException.class,
                () -> MocklyConfig.builder().offline(true).denyYanked(true).build());
        assertTrue(e.getMessage().contains("can't be combined with offline"), e.getMessage());
    }

    @Test
    void nonPositiveStartupTimeoutIsRejectedAtBuild() {
        for (int ms : new int[] {0, -1}) {
            IllegalStateException e = assertThrows(IllegalStateException.class,
                    () -> MocklyConfig.builder().startupTimeoutMs(ms).build());
            assertTrue(e.getMessage().contains("startupTimeoutMs must be positive"), e.getMessage());
        }
    }

    @Test
    void updateLockWithoutLockFileIsRejectedAtBuild() {
        IllegalStateException e = assertThrows(IllegalStateException.class,
                () -> MocklyConfig.builder().updateLock(true).build());
        assertTrue(e.getMessage().contains("updateLock needs a lockFile"), e.getMessage());
    }

    @Test
    void missingLockFileFailsFastWithoutUpdateLock() {
        Path lock = dir.resolve("missing.lock");
        IllegalArgumentException e = assertThrows(IllegalArgumentException.class,
                () -> start(MocklyConfig.builder().pack("a/b:1.0.0").lockFile(lock)));
        assertEquals("lockFile " + lock + " does not exist", e.getMessage());
        assertFalse(Files.exists(dir.resolve("record.json")));
        assertThrows(IllegalArgumentException.class,
                () -> MocklyServer.ensure(MocklyConfig.builder().binaryPath(fake.toString()).lockFile(lock).build()));
    }

    @Test
    void lockIsCopiedInAndNotWrittenBackByDefault() throws Exception {
        Path lock = dir.resolve("project.lock");
        Files.writeString(lock, "version: 1\nend: true\n");
        Files.writeString(dir.resolve("write-lock"), "version: 1\nchanged\nend: true\n");
        start(MocklyConfig.builder().pack("a/b:1.0.0").lockFile(lock));
        assertTrue(record().contains("\"lock_before\": \"version: 1\\nend: true\\n\""), record());
        assertEquals("version: 1\nend: true\n", Files.readString(lock));
    }

    @Test
    void updateLockWritesTheNewLockBack() throws Exception {
        Path lock = dir.resolve("project.lock"); // does not exist yet
        Files.writeString(dir.resolve("write-lock"), "version: 1\nnew\nend: true\n");
        start(MocklyConfig.builder().pack("a/b:1.0.0").lockFile(lock.toString()).updateLock(true));
        assertTrue(record().contains("\"lock_before\": null"), record());
        assertEquals("version: 1\nnew\nend: true\n", Files.readString(lock, StandardCharsets.UTF_8));
    }

    @Test
    void configDirIsRemovedOnStop() throws Exception {
        start(MocklyConfig.builder());
        String rec = record();
        int i = rec.indexOf("\"--config\", \"") + "\"--config\", \"".length();
        Path cfg = Path.of(rec.substring(i, rec.indexOf('"', i)));
        assertEquals("mockly.yaml", cfg.getFileName().toString());
        assertTrue(Files.exists(cfg));
        server.stop();
        server = null;
        assertFalse(Files.exists(cfg.getParent()));
    }

    @Test
    void registryTokensReachTheProcessOnly() throws Exception {
        start(MocklyConfig.builder()
                .registryToken("localhost:5055", "tok-a")
                .registryTokens(Map.of("mockly-packs.dever.dk", "tok-b")));
        String rec = record();
        assertTrue(rec.contains("\"MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055\": \"tok-a\""), rec);
        assertTrue(rec.contains("\"MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK\": \"tok-b\""), rec);
        assertNull(System.getenv("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"));
        String argsAndConfig = rec.substring(0, rec.indexOf("\"lock_before\""));
        assertFalse(argsAndConfig.contains("tok-"), rec);
    }

    @Test
    void exitDuringStartupFailsWithoutTheToken() throws Exception {
        Files.writeString(dir.resolve("fail"), "Error: pack: mockly.lock is missing");
        Exception e = assertThrows(Exception.class, () -> start(MocklyConfig.builder()
                .pack("a/b:1.0.0").frozenLockfile(true).registryToken("localhost:5055", "s3cr3t")));
        for (Throwable t = e; t != null; t = t.getCause()) {
            assertFalse(String.valueOf(t.getMessage()).contains("s3cr3t"));
        }
    }

    @Test
    void invalidRegistryHostNamesHostNotToken() {
        IllegalArgumentException e = assertThrows(IllegalArgumentException.class, () ->
                MocklyServer.create(MocklyConfig.builder().binaryPath(fake.toString())
                        .registryToken("bad host", "s3cr3t").build()));
        assertTrue(e.getMessage().contains("bad host"));
        assertFalse(e.getMessage().contains("s3cr3t"));
    }

    @Test
    void registryTokenEnvVarNames() {
        Map<String, String> cases = Map.of(
                "mockly-packs.dever.dk", "MOCKLY_REGISTRY_TOKEN_MOCKLY__PACKS_DEVER_DK",
                "mockly-registry.acme.internal:5000", "MOCKLY_REGISTRY_TOKEN_MOCKLY__REGISTRY_ACME_INTERNAL___5000",
                "localhost:5055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055",
                "LocalHost.:05055", "MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055",
                "packs-acme.com", "MOCKLY_REGISTRY_TOKEN_PACKS__ACME_COM",
                "127.0.0.1:5000", "MOCKLY_REGISTRY_TOKEN_127_0_0_1___5000",
                "[::1]:5000", "MOCKLY_REGISTRY_TOKEN__00000000000000000000000000000001___5000",
                "[::ffff:1.2.3.4]", "MOCKLY_REGISTRY_TOKEN__00000000000000000000FFFF01020304");
        cases.forEach((host, want) -> assertEquals(want, RegistryTokens.envVarName(host), host));
        for (String bad : new String[]{"", "bad host", "-x.com", "x.com:", "x.com:0", "x.com:70000", "[::1", "[1.2.3.4]", "a_b.com"}) {
            assertThrows(IllegalArgumentException.class, () -> RegistryTokens.envVarName(bad), bad);
        }
    }
}
