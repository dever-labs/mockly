using Mockly.Driver.Models;

namespace Mockly.Driver;

/// <summary>Contract for interacting with a running Mockly server.</summary>
public interface IMocklyServer
{
    /// <summary>Registers a new HTTP mock.</summary>
    Task AddMockAsync(Mock mock);

    /// <summary>Returns all registered HTTP mocks.</summary>
    Task<IReadOnlyList<Mock>> ListMocksAsync();

    /// <summary>Replaces the mock with the specified <paramref name="id"/>.</summary>
    Task<Mock> UpdateMockAsync(string id, Mock mock);

    /// <summary>Partially updates the response of the mock with the specified <paramref name="id"/>.</summary>
    Task<Mock> PatchMockAsync(string id, MockResponsePatch patch);

    /// <summary>Removes the mock with the specified <paramref name="id"/>.</summary>
    Task DeleteMockAsync(string id);

    /// <summary>Returns all key-value entries in the state store.</summary>
    Task<Dictionary<string, string>> GetStateAsync();

    /// <summary>Merges <paramref name="kvMap"/> into the state store, adding or overwriting the given keys.</summary>
    Task<Dictionary<string, string>> SetStateAsync(Dictionary<string, string> kvMap);

    /// <summary>Removes the state entry with the specified <paramref name="key"/>.</summary>
    Task DeleteStateAsync(string key);

    /// <summary>Returns recent request log entries, optionally filtered by <paramref name="matchedId"/>.</summary>
    Task<IReadOnlyList<CallEntry>> GetLogsAsync(string? matchedId = null);

    /// <summary>Clears all stored request log entries.</summary>
    Task ClearLogsAsync();

    /// <summary>Returns the number of logged requests, optionally filtered by <paramref name="matchedId"/>.</summary>
    Task<int> GetLogsCountAsync(string? matchedId = null);

    /// <summary>Returns all registered scenarios.</summary>
    Task<IReadOnlyList<Scenario>> ListScenariosAsync();

    /// <summary>Creates a new scenario.</summary>
    Task<Scenario> CreateScenarioAsync(Scenario scenario);

    /// <summary>Returns the scenario with the specified <paramref name="scenarioId"/>.</summary>
    Task<Scenario> GetScenarioAsync(string scenarioId);

    /// <summary>Replaces the scenario with the specified <paramref name="scenarioId"/>.</summary>
    Task<Scenario> UpdateScenarioAsync(string scenarioId, Scenario scenario);

    /// <summary>Removes the scenario with the specified <paramref name="scenarioId"/>.</summary>
    Task DeleteScenarioAsync(string scenarioId);

    /// <summary>Returns all currently active scenarios.</summary>
    Task<ActiveScenariosResponse> ListActiveScenariosAsync();

    /// <summary>Clears all dynamic mocks, deactivates all scenarios, and removes any fault configuration.</summary>
    Task ResetAsync();

    /// <summary>Activates the scenario with the given <paramref name="scenarioId"/>.</summary>
    Task ActivateScenarioAsync(string scenarioId);

    /// <summary>Deactivates the scenario with the given <paramref name="scenarioId"/>.</summary>
    Task DeactivateScenarioAsync(string scenarioId);

    /// <summary>Applies a fault configuration to the HTTP mock server.</summary>
    Task SetFaultAsync(FaultConfig config);

    /// <summary>Removes any active fault configuration.</summary>
    Task ClearFaultAsync();

    /// <summary>Returns the call history for the mock with the specified <paramref name="mockId"/>.</summary>
    Task<CallSummary> GetCallsAsync(string mockId);

    /// <summary>Clears the call history for the mock with the specified <paramref name="mockId"/>.</summary>
    Task ClearCallsAsync(string mockId);

    /// <summary>Clears the call history for all mocks.</summary>
    Task ClearAllCallsAsync();

    /// <summary>Blocks until the mock with <paramref name="mockId"/> has been called at least <paramref name="count"/> times, or until <paramref name="timeout"/> expires.</summary>
    Task<CallSummary> WaitForCallsAsync(string mockId, int count = 1, TimeSpan? timeout = null);

    // -----------------------------------------------------------------------
    // Mock packs: the overloads below take the pack (host/namespace/name,
    // without a version) whose mock or scenario the id names — or, for the
    // state overloads, whose own state namespace is meant — sent as ?pack=.
    // A null or empty pack addresses the local config's. Their default implementations
    // serve only the local mock, so that an existing implementation of this
    // interface keeps compiling; MocklyServer and MocklyContainer override
    // them.
    // -----------------------------------------------------------------------

    /// <summary>Returns recent request log entries that matched the mock with <paramref name="matchedId"/> in <paramref name="pack"/>.</summary>
    Task<IReadOnlyList<CallEntry>> GetLogsAsync(string? matchedId, string? pack)
        => string.IsNullOrEmpty(pack) ? GetLogsAsync(matchedId) : throw PackNotSupported();

    /// <summary>Returns the number of logged requests that matched the mock with <paramref name="matchedId"/> in <paramref name="pack"/>.</summary>
    Task<int> GetLogsCountAsync(string? matchedId, string? pack)
        => string.IsNullOrEmpty(pack) ? GetLogsCountAsync(matchedId) : throw PackNotSupported();

    /// <summary>Returns the call history for the mock with <paramref name="mockId"/> in <paramref name="pack"/>.</summary>
    Task<CallSummary> GetCallsAsync(string mockId, string? pack)
        => string.IsNullOrEmpty(pack) ? GetCallsAsync(mockId) : throw PackNotSupported();

    /// <summary>Clears the call history for the mock with <paramref name="mockId"/> in <paramref name="pack"/>.</summary>
    Task ClearCallsAsync(string mockId, string? pack)
        => string.IsNullOrEmpty(pack) ? ClearCallsAsync(mockId) : throw PackNotSupported();

    /// <summary>Blocks until the mock with <paramref name="mockId"/> in <paramref name="pack"/> has been called at least <paramref name="count"/> times, or until <paramref name="timeout"/> expires.</summary>
    Task<CallSummary> WaitForCallsAsync(string mockId, int count, TimeSpan? timeout, string? pack)
        => string.IsNullOrEmpty(pack) ? WaitForCallsAsync(mockId, count, timeout) : throw PackNotSupported();

    /// <summary>Returns the scenario with <paramref name="scenarioId"/> in <paramref name="pack"/>.</summary>
    Task<Scenario> GetScenarioAsync(string scenarioId, string? pack)
        => string.IsNullOrEmpty(pack) ? GetScenarioAsync(scenarioId) : throw PackNotSupported();

    /// <summary>Activates the scenario with <paramref name="scenarioId"/> in <paramref name="pack"/>.</summary>
    Task ActivateScenarioAsync(string scenarioId, string? pack)
        => string.IsNullOrEmpty(pack) ? ActivateScenarioAsync(scenarioId) : throw PackNotSupported();

    /// <summary>Deactivates the scenario with <paramref name="scenarioId"/> in <paramref name="pack"/>.</summary>
    Task DeactivateScenarioAsync(string scenarioId, string? pack)
        => string.IsNullOrEmpty(pack) ? DeactivateScenarioAsync(scenarioId) : throw PackNotSupported();

    /// <summary>Returns all key-value entries in the state namespace of <paramref name="pack"/>.</summary>
    Task<Dictionary<string, string>> GetStateAsync(string? pack)
        => string.IsNullOrEmpty(pack) ? GetStateAsync() : throw PackNotSupported();

    /// <summary>Merges <paramref name="kvMap"/> into the state namespace of <paramref name="pack"/>.</summary>
    Task<Dictionary<string, string>> SetStateAsync(Dictionary<string, string> kvMap, string? pack)
        => string.IsNullOrEmpty(pack) ? SetStateAsync(kvMap) : throw PackNotSupported();

    /// <summary>Removes the state entry with <paramref name="key"/> from the state namespace of <paramref name="pack"/>.</summary>
    Task DeleteStateAsync(string key, string? pack)
        => string.IsNullOrEmpty(pack) ? DeleteStateAsync(key) : throw PackNotSupported();

    private static NotSupportedException PackNotSupported()
        => new("this IMocklyServer implementation does not address a mock pack's mocks, scenarios or state (?pack=)");
}
