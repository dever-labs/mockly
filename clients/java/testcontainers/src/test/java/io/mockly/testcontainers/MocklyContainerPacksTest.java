package io.mockly.testcontainers;

import org.junit.jupiter.api.Test;

import java.util.List;

import static org.junit.jupiter.api.Assertions.*;

class MocklyContainerPacksTest {

    @Test
    void packsAreAppendedToTheDefaultConfig() {
        MocklyContainer c = new MocklyContainer().withPacks("localhost:5000/acme/pay:^1.0.0", "team/o'neil");
        String cfg = c.getRenderedConfig();
        assertTrue(cfg.startsWith(c.getConfiguredYaml()));
        assertTrue(cfg.endsWith("packs:\n  - ref: 'localhost:5000/acme/pay:^1.0.0'\n  - ref: 'team/o''neil'\n"), cfg);
        assertEquals(List.of("start", "-c", "/config/mockly.yaml"), c.getStartCommand());
    }

    @Test
    void packsAreAppendedToAnInlineConfigInEitherOrder() {
        assertEquals("protocols: {}\npacks:\n  - ref: 'a/b:1.0.0'\n",
                new MocklyContainer().withPacks("a/b:1.0.0").withInlineConfig("protocols: {}").getRenderedConfig());
        assertEquals("protocols: {}\npacks:\n  - ref: 'a/b:1.0.0'\n",
                new MocklyContainer().withInlineConfig("protocols: {}").withPacks("a/b:1.0.0").getRenderedConfig());
    }

    @Test
    void packEntriesAreWrittenWithRemapsAndAllow() {
        MocklyContainer c = new MocklyContainer().withInlineConfig("protocols: {}")
                .withPacks("a/plain:1.0.0")
                .withPackEntries(io.mockly.driver.PackEntry.of("team/o'neil:1.0.0").withPortOffset(100)
                        .withPathPrefix("/hooks").withAllow("webhooks", "local-network"));
        assertEquals("protocols: {}\npacks:\n  - ref: 'a/plain:1.0.0'\n  - ref: 'team/o''neil:1.0.0'\n"
                + "    path_prefix: '/hooks'\n    port_offset: 100\n    allow: ['webhooks', 'local-network']\n",
                c.getRenderedConfig());
    }

    @Test
    void invalidPackEntriesAreRejected() {
        MocklyContainer c = new MocklyContainer();
        assertThrows(IllegalArgumentException.class,
                () -> c.withPackEntries(io.mockly.driver.PackEntry.of("a/b").withPortOffset(65535)));
        assertThrows(IllegalArgumentException.class,
                () -> c.withPackEntries(io.mockly.driver.PackEntry.of("a/b").withPathPrefix("/x/")));
        assertThrows(IllegalArgumentException.class,
                () -> c.withPackEntries(io.mockly.driver.PackEntry.of("a/b").withAllow("local-network")));
        assertThrows(IllegalArgumentException.class, () -> c.withPacks(" "));
    }

    @Test
    void packIdUsesTheBuiltInDefaultHost() {
        assertEquals("mockly-packs.dever.dk/acme/api", MocklyContainer.packId("acme/api:^1.0.0"));
        assertEquals("registry.example.com/acme/api", MocklyContainer.packId("registry.example.com/acme/api:1.2.0"));
        assertEquals("[::1]/ns/n", MocklyContainer.packId("[::1]/ns/n"));
    }

    @Test
    void packsWithAnInlineConfigThatHasPacksFailBeforeStarting() {
        MocklyContainer c = new MocklyContainer()
                .withInlineConfig("protocols: {}\npacks:\n  - ref: x/y:1.0.0\n")
                .withPacks("a/b:1.0.0");
        IllegalStateException e = assertThrows(IllegalStateException.class, c::start);
        assertTrue(e.getMessage().contains("already has a top-level packs: block"), e.getMessage());
        String alone = "packs:\n  - ref: x/y:1.0.0\n";
        assertEquals(alone, new MocklyContainer().withInlineConfig(alone).getRenderedConfig());
    }

    @Test
    void missingLockFileFailsBeforeStarting(@org.junit.jupiter.api.io.TempDir java.nio.file.Path dir) {
        java.nio.file.Path lock = dir.resolve("missing.lock");
        MocklyContainer c = new MocklyContainer().withPacks("a/b:1.0.0").withLockFile(lock);
        IllegalStateException e = assertThrows(IllegalStateException.class, c::start);
        assertEquals("lockFile " + lock + " does not exist", e.getMessage());
    }

    @Test
    void noPacksLeavesTheConfigAlone() {
        MocklyContainer c = new MocklyContainer();
        assertEquals(c.getConfiguredYaml(), c.getRenderedConfig());
    }

    @Test
    void flagsAreAdded() {
        MocklyContainer c = new MocklyContainer().withFrozenLockfile().withOffline();
        assertEquals(List.of("start", "-c", "/config/mockly.yaml", "--frozen-lockfile", "--offline"),
                c.getStartCommand());
        assertEquals(List.of("start", "-c", "/config/mockly.yaml", "--deny-yanked"),
                new MocklyContainer().withDenyYanked().getStartCommand());
    }

    @Test
    void denyYankedWithOfflineFailsBeforeStarting() {
        MocklyContainer c = new MocklyContainer().withOffline().withDenyYanked();
        IllegalStateException e = assertThrows(IllegalStateException.class, c::getStartCommand);
        assertTrue(e.getMessage().contains("can't be combined with withOffline()"), e.getMessage());
    }

    @Test
    void toStringLeavesOutTheTokens() {
        String s = new MocklyContainer().withPacks("a/b:1.0.0").withRegistryToken("localhost:5055", "s3cr3t").toString();
        assertTrue(s.contains("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055") && s.contains("a/b:1.0.0"), s);
        assertFalse(s.contains("s3cr3t"), s);
    }

    @Test
    void registryTokenAndCacheDirSetTheEnvironment() {
        MocklyContainer c = new MocklyContainer()
                .withRegistryToken("localhost:5055", "tok")
                .withCacheDir(java.nio.file.Path.of("/host/cache"));
        assertEquals("tok", c.getEnvMap().get("MOCKLY_REGISTRY_TOKEN_LOCALHOST___5055"));
        assertEquals(MocklyContainer.CONTAINER_CACHE_DIR, c.getEnvMap().get("MOCKLY_CACHE_DIR"));
        assertTrue(c.getBinds().stream().anyMatch(b ->
                b.getPath().equals("/host/cache") && b.getVolume().getPath().equals(MocklyContainer.CONTAINER_CACHE_DIR)));
    }

    @Test
    void invalidRegistryHostNamesHostNotToken() {
        IllegalArgumentException e = assertThrows(IllegalArgumentException.class,
                () -> new MocklyContainer().withRegistryToken("bad host", "s3cr3t"));
        assertTrue(e.getMessage().contains("bad host"));
        assertFalse(e.getMessage().contains("s3cr3t"));
    }
}
