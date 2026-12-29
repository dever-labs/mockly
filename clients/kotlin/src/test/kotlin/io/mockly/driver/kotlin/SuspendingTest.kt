package io.mockly.driver.kotlin

import io.mockly.driver.MocklyServer
import io.mockly.driver.model.ActiveScenariosResponse
import io.mockly.driver.model.CallSummary
import io.mockly.driver.model.MockResponsePatch
import kotlinx.coroutines.test.runTest
import org.junit.jupiter.api.Test
import org.mockito.Mockito
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when`
import java.time.Duration
import kotlin.test.assertEquals
import kotlin.test.assertTrue

/** Local alias so Mockito's `mock(Class)` doesn't collide with this package's own [mock] DSL function. */
private fun <T> mockitoMock(type: Class<T>): T = Mockito.mock(type)

/**
 * Verifies that every suspend wrapper actually delegates to the matching blocking
 * [MocklyServer] method (rather than, say, silently calling the wrong one or not
 * calling through at all), and that [io] runs its block off the calling dispatcher.
 * [MocklyServer] has a private constructor (only reachable via the real, binary-backed
 * [MocklyServer.ensure]), so a Mockito mock stands in for it here instead of a live server.
 */
class SuspendingTest {

    @Test
    fun `io runs the block on the IO dispatcher`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val callingThread = Thread.currentThread().name

        val result = server.io { Thread.currentThread().name }

        // Dispatchers.IO always uses a dedicated worker thread pool, so the block must
        // not run on the test's own thread.
        assertTrue(result.isNotEmpty())
        assertTrue(result != callingThread)
    }

    @Test
    fun `addMockSuspending delegates to addMock`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val mockDef = mock("get-user") {
            request("GET", "/users/1")
            response(200)
        }

        server.addMockSuspending(mockDef)

        verify(server).addMock(mockDef)
    }

    @Test
    fun `resetSuspending delegates to reset`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)

        server.resetSuspending()

        verify(server).reset()
    }

    @Test
    fun `createScenarioSuspending delegates to createScenario and returns its result`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val input = scenario("maintenance", "Maintenance mode")
        val stored = scenario("maintenance", "Maintenance mode") { description = "stored" }
        `when`(server.createScenario(input)).thenReturn(stored)

        val result = server.createScenarioSuspending(input)

        verify(server).createScenario(input)
        assertEquals(stored, result)
    }

    @Test
    fun `activateScenarioSuspending delegates with the given id`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)

        server.activateScenarioSuspending("maintenance")

        verify(server).activateScenario("maintenance")
    }

    @Test
    fun `deactivateScenarioSuspending delegates with the given id`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)

        server.deactivateScenarioSuspending("maintenance")

        verify(server).deactivateScenario("maintenance")
    }

    @Test
    fun `setFaultSuspending delegates to setFault`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val config = faultConfig(enabled = true) { status = 500 }

        server.setFaultSuspending(config)

        verify(server).setFault(config)
    }

    @Test
    fun `clearFaultSuspending delegates to clearFault`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)

        server.clearFaultSuspending()

        verify(server).clearFault()
    }

    @Test
    fun `waitForCallsSuspending delegates with all arguments and returns the summary`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val timeout = Duration.ofSeconds(5)
        val summary = CallSummary("get-user", 2, emptyList())
        `when`(server.waitForCalls("get-user", 2, timeout)).thenReturn(summary)

        val result = server.waitForCallsSuspending("get-user", 2, timeout)

        verify(server).waitForCalls("get-user", 2, timeout)
        assertEquals(summary, result)
    }

    @Test
    fun `waitForCallsSuspending with a pack delegates to the pack overload`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val summary = CallSummary("m1", 1, emptyList())
        val timeout = Duration.ofSeconds(1)
        `when`(server.waitForCalls("m1", 1, timeout, "reg.example.com/acme/pay")).thenReturn(summary)

        val result = server.waitForCallsSuspending("m1", 1, timeout, "reg.example.com/acme/pay")

        assertEquals(summary, result)
        verify(server).waitForCalls("m1", 1, timeout, "reg.example.com/acme/pay")
    }

    private val pack = "reg.example.com/acme/pay"

    @Test
    fun `scenario wrappers delegate, with and without a pack`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val sc = scenario("maintenance", "Maintenance mode")
        val active = ActiveScenariosResponse(listOf("maintenance"), listOf(sc))
        `when`(server.listScenarios()).thenReturn(listOf(sc))
        `when`(server.getScenario("maintenance")).thenReturn(sc)
        `when`(server.getScenario("maintenance", pack)).thenReturn(sc)
        `when`(server.updateScenario("maintenance", sc)).thenReturn(sc)
        `when`(server.listActiveScenarios()).thenReturn(active)

        assertEquals(listOf(sc), server.listScenariosSuspending())
        assertEquals(sc, server.getScenarioSuspending("maintenance"))
        assertEquals(sc, server.getScenarioSuspending("maintenance", pack))
        assertEquals(sc, server.updateScenarioSuspending("maintenance", sc))
        server.deleteScenarioSuspending("maintenance")
        assertEquals(active, server.listActiveScenariosSuspending())
        server.activateScenarioSuspending("maintenance", pack)
        server.deactivateScenarioSuspending("maintenance", pack)

        verify(server).listScenarios()
        verify(server).getScenario("maintenance")
        verify(server).getScenario("maintenance", pack)
        verify(server).updateScenario("maintenance", sc)
        verify(server).deleteScenario("maintenance")
        verify(server).listActiveScenarios()
        verify(server).activateScenario("maintenance", pack)
        verify(server).deactivateScenario("maintenance", pack)
    }

    @Test
    fun `mock wrappers delegate and return the results`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val m = mock("get-user") {
            request("GET", "/users/1")
            response(200)
        }
        val patch = MockResponsePatch.builder().status(503).build()
        `when`(server.listMocks()).thenReturn(listOf(m))
        `when`(server.updateMock("get-user", m)).thenReturn(m)
        `when`(server.patchMock("get-user", patch)).thenReturn(m)

        assertEquals(listOf(m), server.listMocksSuspending())
        assertEquals(m, server.updateMockSuspending("get-user", m))
        assertEquals(m, server.patchMockSuspending("get-user", patch))
        server.deleteMockSuspending("get-user")

        verify(server).listMocks()
        verify(server).updateMock("get-user", m)
        verify(server).patchMock("get-user", patch)
        verify(server).deleteMock("get-user")
    }

    @Test
    fun `state wrappers delegate, with and without a pack`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val state = mapOf("k" to "v")
        `when`(server.getState()).thenReturn(state)
        `when`(server.getState(pack)).thenReturn(state)
        `when`(server.setState(state)).thenReturn(state)
        `when`(server.setState(state, pack)).thenReturn(state)

        assertEquals(state, server.getStateSuspending())
        assertEquals(state, server.getStateSuspending(pack))
        assertEquals(state, server.setStateSuspending(state))
        assertEquals(state, server.setStateSuspending(state, pack))
        server.deleteStateSuspending("k")
        server.deleteStateSuspending("k", pack)

        verify(server).getState()
        verify(server).getState(pack)
        verify(server).setState(state)
        verify(server).setState(state, pack)
        verify(server).deleteState("k")
        verify(server).deleteState("k", pack)
    }

    @Test
    fun `log and call wrappers delegate, with and without a pack`() = runTest {
        val server = mockitoMock(MocklyServer::class.java)
        val summary = CallSummary("m1", 0, emptyList())
        `when`(server.getLogs()).thenReturn(emptyList())
        `when`(server.getLogs("m1")).thenReturn(emptyList())
        `when`(server.getLogs("m1", pack)).thenReturn(emptyList())
        `when`(server.getLogsCount()).thenReturn(3)
        `when`(server.getLogsCount("m1")).thenReturn(2)
        `when`(server.getLogsCount("m1", pack)).thenReturn(1)
        `when`(server.getCalls("m1")).thenReturn(summary)
        `when`(server.getCalls("m1", pack)).thenReturn(summary)

        assertEquals(emptyList(), server.getLogsSuspending())
        assertEquals(emptyList(), server.getLogsSuspending("m1"))
        assertEquals(emptyList(), server.getLogsSuspending("m1", pack))
        assertEquals(3, server.getLogsCountSuspending())
        assertEquals(2, server.getLogsCountSuspending("m1"))
        assertEquals(1, server.getLogsCountSuspending("m1", pack))
        server.clearLogsSuspending()
        assertEquals(summary, server.getCallsSuspending("m1"))
        assertEquals(summary, server.getCallsSuspending("m1", pack))
        server.clearCallsSuspending("m1")
        server.clearCallsSuspending("m1", pack)
        server.clearAllCallsSuspending()
        server.stopSuspending()

        verify(server).getLogs()
        verify(server).getLogs("m1")
        verify(server).getLogs("m1", pack)
        verify(server).getLogsCount()
        verify(server).getLogsCount("m1")
        verify(server).getLogsCount("m1", pack)
        verify(server).clearLogs()
        verify(server).getCalls("m1")
        verify(server).getCalls("m1", pack)
        verify(server).clearCalls("m1")
        verify(server).clearCalls("m1", pack)
        verify(server).clearAllCalls()
        verify(server).stop()
    }
}
