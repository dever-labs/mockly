package io.mockly.driver.kotlin

import io.mockly.driver.MocklyServer
import io.mockly.driver.model.ActiveScenariosResponse
import io.mockly.driver.model.CallEntry
import io.mockly.driver.model.CallSummary
import io.mockly.driver.model.FaultConfig
import io.mockly.driver.model.Mock
import io.mockly.driver.model.MockResponsePatch
import io.mockly.driver.model.Scenario
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import java.time.Duration

/**
 * Runs a blocking [MocklyServer] call on [Dispatchers.IO] instead of the calling coroutine
 * dispatcher, since every [MocklyServer] method performs synchronous blocking I/O. All
 * other suspend wrappers in this file are built on top of this escape hatch, so it can
 * also be used directly for a call that has no named wrapper:
 * ```kotlin
 * val logs = server.io { getLogs() }
 * ```
 *
 * The overloads that take a `pack` address a [mock pack](https://github.com/dever-labs/mockly/blob/main/docs/packs/using-packs.md)'s
 * mock or scenario (its `host/namespace/name`, sent as `?pack=`) — or, for the state
 * wrappers, that pack's own state namespace; a `null` pack means the local config's.
 */
suspend fun <T> MocklyServer.io(block: MocklyServer.() -> T): T =
    withContext(Dispatchers.IO) { block() }

/** Suspending equivalent of [MocklyServer.addMock]. */
suspend fun MocklyServer.addMockSuspending(mock: Mock) = io { addMock(mock) }

/** Suspending equivalent of [MocklyServer.reset]. */
suspend fun MocklyServer.resetSuspending() = io { reset() }

/** Suspending equivalent of [MocklyServer.createScenario]. */
suspend fun MocklyServer.createScenarioSuspending(scenario: Scenario) =
    io { createScenario(scenario) }

/** Suspending equivalent of [MocklyServer.activateScenario]. */
suspend fun MocklyServer.activateScenarioSuspending(id: String) = io { activateScenario(id) }

/** Suspending equivalent of [MocklyServer.activateScenario] for a scenario in the mock pack [pack]. */
suspend fun MocklyServer.activateScenarioSuspending(id: String, pack: String?) = io { activateScenario(id, pack) }

/** Suspending equivalent of [MocklyServer.deactivateScenario]. */
suspend fun MocklyServer.deactivateScenarioSuspending(id: String) = io { deactivateScenario(id) }

/** Suspending equivalent of [MocklyServer.deactivateScenario] for a scenario in the mock pack [pack]. */
suspend fun MocklyServer.deactivateScenarioSuspending(id: String, pack: String?) = io { deactivateScenario(id, pack) }

/** Suspending equivalent of [MocklyServer.listScenarios]. */
suspend fun MocklyServer.listScenariosSuspending(): List<Scenario> = io { listScenarios() }

/** Suspending equivalent of [MocklyServer.getScenario]. */
suspend fun MocklyServer.getScenarioSuspending(id: String): Scenario = io { getScenario(id) }

/** Suspending equivalent of [MocklyServer.getScenario] for a scenario in the mock pack [pack]. */
suspend fun MocklyServer.getScenarioSuspending(id: String, pack: String?): Scenario = io { getScenario(id, pack) }

/** Suspending equivalent of [MocklyServer.updateScenario]. */
suspend fun MocklyServer.updateScenarioSuspending(id: String, scenario: Scenario): Scenario =
    io { updateScenario(id, scenario) }

/** Suspending equivalent of [MocklyServer.deleteScenario]. */
suspend fun MocklyServer.deleteScenarioSuspending(id: String) = io { deleteScenario(id) }

/** Suspending equivalent of [MocklyServer.listActiveScenarios]. */
suspend fun MocklyServer.listActiveScenariosSuspending(): ActiveScenariosResponse = io { listActiveScenarios() }

/** Suspending equivalent of [MocklyServer.listMocks]. */
suspend fun MocklyServer.listMocksSuspending(): List<Mock> = io { listMocks() }

/** Suspending equivalent of [MocklyServer.updateMock]. */
suspend fun MocklyServer.updateMockSuspending(id: String, mock: Mock): Mock = io { updateMock(id, mock) }

/** Suspending equivalent of [MocklyServer.patchMock]. */
suspend fun MocklyServer.patchMockSuspending(id: String, patch: MockResponsePatch): Mock = io { patchMock(id, patch) }

/** Suspending equivalent of [MocklyServer.deleteMock]. */
suspend fun MocklyServer.deleteMockSuspending(id: String) = io { deleteMock(id) }

/** Suspending equivalent of [MocklyServer.getState]. */
suspend fun MocklyServer.getStateSuspending(): Map<String, String> = io { getState() }

/** Suspending equivalent of [MocklyServer.getState] for the state namespace of the mock pack [pack]. */
suspend fun MocklyServer.getStateSuspending(pack: String?): Map<String, String> = io { getState(pack) }

/** Suspending equivalent of [MocklyServer.setState]. */
suspend fun MocklyServer.setStateSuspending(kvMap: Map<String, String>): Map<String, String> = io { setState(kvMap) }

/** Suspending equivalent of [MocklyServer.setState] for the state namespace of the mock pack [pack]. */
suspend fun MocklyServer.setStateSuspending(kvMap: Map<String, String>, pack: String?): Map<String, String> =
    io { setState(kvMap, pack) }

/** Suspending equivalent of [MocklyServer.deleteState]. */
suspend fun MocklyServer.deleteStateSuspending(key: String) = io { deleteState(key) }

/** Suspending equivalent of [MocklyServer.deleteState] for the state namespace of the mock pack [pack]. */
suspend fun MocklyServer.deleteStateSuspending(key: String, pack: String?) = io { deleteState(key, pack) }

/** Suspending equivalent of [MocklyServer.getLogs]. */
suspend fun MocklyServer.getLogsSuspending(): List<CallEntry> = io { getLogs() }

/** Suspending equivalent of [MocklyServer.getLogs] filtered by matched mock id. */
suspend fun MocklyServer.getLogsSuspending(matchedId: String?): List<CallEntry> = io { getLogs(matchedId) }

/** Suspending equivalent of [MocklyServer.getLogs] for the mock with [matchedId] in the mock pack [pack]. */
suspend fun MocklyServer.getLogsSuspending(matchedId: String?, pack: String?): List<CallEntry> =
    io { getLogs(matchedId, pack) }

/** Suspending equivalent of [MocklyServer.clearLogs]. */
suspend fun MocklyServer.clearLogsSuspending() = io { clearLogs() }

/** Suspending equivalent of [MocklyServer.getLogsCount]. */
suspend fun MocklyServer.getLogsCountSuspending(): Int = io { getLogsCount() }

/** Suspending equivalent of [MocklyServer.getLogsCount] filtered by matched mock id. */
suspend fun MocklyServer.getLogsCountSuspending(matchedId: String?): Int = io { getLogsCount(matchedId) }

/** Suspending equivalent of [MocklyServer.getLogsCount] for the mock with [matchedId] in the mock pack [pack]. */
suspend fun MocklyServer.getLogsCountSuspending(matchedId: String?, pack: String?): Int =
    io { getLogsCount(matchedId, pack) }

/** Suspending equivalent of [MocklyServer.getCalls]. */
suspend fun MocklyServer.getCallsSuspending(mockId: String): CallSummary = io { getCalls(mockId) }

/** Suspending equivalent of [MocklyServer.getCalls] for the mock with [mockId] in the mock pack [pack]. */
suspend fun MocklyServer.getCallsSuspending(mockId: String, pack: String?): CallSummary = io { getCalls(mockId, pack) }

/** Suspending equivalent of [MocklyServer.clearCalls]. */
suspend fun MocklyServer.clearCallsSuspending(mockId: String) = io { clearCalls(mockId) }

/** Suspending equivalent of [MocklyServer.clearCalls] for the mock with [mockId] in the mock pack [pack]. */
suspend fun MocklyServer.clearCallsSuspending(mockId: String, pack: String?) = io { clearCalls(mockId, pack) }

/** Suspending equivalent of [MocklyServer.clearAllCalls]. */
suspend fun MocklyServer.clearAllCallsSuspending() = io { clearAllCalls() }

/** Suspending equivalent of [MocklyServer.stop]. */
suspend fun MocklyServer.stopSuspending() = io { stop() }

/** Suspending equivalent of [MocklyServer.setFault]. */
suspend fun MocklyServer.setFaultSuspending(config: FaultConfig) = io { setFault(config) }

/** Suspending equivalent of [MocklyServer.clearFault]. */
suspend fun MocklyServer.clearFaultSuspending() = io { clearFault() }

/** Suspending equivalent of [MocklyServer.waitForCalls]. */
suspend fun MocklyServer.waitForCallsSuspending(mockId: String, count: Int, timeout: Duration): CallSummary =
    io { waitForCalls(mockId, count, timeout) }

/**
 * Suspending equivalent of [MocklyServer.waitForCalls] for the mock with [mockId] in the mock
 * pack [pack] (`host/namespace/name`, sent as `?pack=`); a `null` pack means the local mock.
 */
suspend fun MocklyServer.waitForCallsSuspending(mockId: String, count: Int, timeout: Duration, pack: String?): CallSummary =
    io { waitForCalls(mockId, count, timeout, pack) }

/**
 * Suspending equivalent of [mocklyServer]: starts (or reuses) a Mockly server off the
 * calling coroutine dispatcher.
 */
suspend fun mocklyServerSuspending(block: MocklyConfigDsl.() -> Unit = {}): MocklyServer =
    withContext(Dispatchers.IO) { mocklyServer(block) }
