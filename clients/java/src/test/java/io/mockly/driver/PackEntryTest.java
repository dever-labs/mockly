package io.mockly.driver;

import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;
import org.junit.jupiter.params.provider.ValueSource;

import java.util.List;

import static org.junit.jupiter.api.Assertions.*;

class PackEntryTest {

    // The cases of mockly's own reference tests (internal/pack/ref_test.go) that decide the id.
    @ParameterizedTest
    @CsvSource({
            "payments-team/payments-api, mockly-packs.dever.dk/payments-team/payments-api",
            "payments-team/payments-api:2.3.0, mockly-packs.dever.dk/payments-team/payments-api",
            "mockly-registry.acme.internal/payments-team/payments-api:^2.3.0, mockly-registry.acme.internal/payments-team/payments-api",
            "localhost:5000/ns/name:1.0.0, localhost:5000/ns/name",
            "localhost/ns/name, localhost/ns/name",
            "acme.example/a/b:~1.4.0, acme.example/a/b",
            "a.io/ns/name:latest, a.io/ns/name",
            "a.io/ns/name:1.2.3-rc.1, a.io/ns/name",
            "a.io/my.ns/my-name_v2, a.io/my.ns/my-name_v2",
            "[::1]:5000/ns/name:1.0.0, [::1]:5000/ns/name",
            "'  acme/api:^1.0.0  ', mockly-packs.dever.dk/acme/api",
            "[::1]/ns/n, [::1]/ns/n",
            "a/b#frag, mockly-packs.dever.dk/a/b",
            "A.Example.COM/ns/name:1.0.0, A.Example.COM/ns/name",
    })
    void packId(String ref, String want) {
        assertEquals(want, PackEntry.packId(ref, PackEntry.DEFAULT_REGISTRY_HOST));
    }

    @ParameterizedTest
    @ValueSource(strings = {"", "   ", "just-a-name", "a.io/too/many/segments", "a.io/ns/name:",
            "a.io/UPPER/name", "a.io/ns/Name", "a.io/ns/-bad", "a.io/ns/bad-", "acme/api\n:1.0.0"})
    void packIdRejects(String ref) {
        assertThrows(IllegalArgumentException.class, () -> PackEntry.packId(ref, PackEntry.DEFAULT_REGISTRY_HOST));
    }

    @Test
    void packIdDefaultHost() {
        assertEquals("packs.acme.internal/team/api", PackEntry.packId("team/api:1.0.0", "packs.acme.internal"));
        assertEquals("other.host/team/api", PackEntry.packId("other.host/team/api:1.0.0", "packs.acme.internal"));
        String env = System.getenv("MOCKLY_DEFAULT_REGISTRY_HOST");
        String host = env == null || env.trim().isEmpty() ? PackEntry.DEFAULT_REGISTRY_HOST : env.trim();
        assertEquals(host + "/team/api", PackEntry.packId("team/api"));
    }

    @Test
    void invalidEntries() {
        for (Object[] c : new Object[][]{
                {PackEntry.of(" "), "ref must not be empty"},
                {PackEntry.of("a/b").withPortOffset(-1), "port_offset -1 is out of range"},
                {PackEntry.of("a/b").withPortOffset(65535), "port_offset 65535 is out of range"},
                {PackEntry.of("a/b").withPathPrefix("orders"), "path_prefix"},
                {PackEntry.of("a/b").withPathPrefix("/orders/"), "path_prefix"},
                {PackEntry.of("a/b").withPathPrefix("/a//b"), "path_prefix"},
                {PackEntry.of("a/b").withPathPrefix("/a/.."), "path_prefix"},
                {PackEntry.of("a/b").withPathPrefix("/{id}"), "path_prefix"},
                {PackEntry.of("a/b").withPathPrefix("/orders\n"), "path_prefix"},
                {PackEntry.of("a/b").withAllow("webhook"), "unknown capability \"webhook\""},
                {PackEntry.of("a/b").withAllow(PackEntry.LOCAL_NETWORK), "needs"},
        }) {
            PackEntry e = (PackEntry) c[0];
            IllegalArgumentException ex = assertThrows(IllegalArgumentException.class, e::validate, e.toString());
            assertTrue(ex.getMessage().contains((String) c[1]), ex.getMessage());
            assertThrows(IllegalArgumentException.class, () -> MocklyConfig.builder().pack(e));
        }
    }

    @Test
    void validEdgesAndImmutability() {
        PackEntry base = PackEntry.of("a/b");
        PackEntry e = base.withPortOffset(65534).withPathPrefix("/api/v2.1~x_y-z")
                .withAllow(PackEntry.SNMP_TRAPS, PackEntry.LOCAL_NETWORK, PackEntry.GLOBAL_FAULTS);
        e.validate();
        PackEntry.of("a/b").withAllow(PackEntry.WEBHOOKS, PackEntry.WEBHOOKS).validate(); // duplicates are fine, as in mockly
        assertEquals(0, base.getPortOffset());
        assertEquals(List.of("snmp-traps", "local-network", "global-faults"), e.getAllow());
        assertEquals(e, PackEntry.of("a/b").withPortOffset(65534).withPathPrefix("/api/v2.1~x_y-z")
                .withAllow("snmp-traps", "local-network", "global-faults"));
    }
}
