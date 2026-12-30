package mocklydriver

import "net/url"

// CallOption narrows a helper that addresses a mock, scenario or state key
// (GetCalls, ClearCalls, WaitForCalls, GetLogs, GetLogsCount, GetScenario,
// ActivateScenario, DeactivateScenario, GetState, SetState, DeleteState) by
// adding to the management API request's query string.
type CallOption func(url.Values)

// InPack addresses the mock (or scenario) with that id in a loaded mock pack
// instead of the local config's — or, for the state helpers, that pack's own
// state namespace, which shares nothing with the local state — by sending "?pack=<host/namespace/name>" (a pack's
// reference without a version, e.g. "registry.example.com/acme/payments").
// An empty pack addresses the local mock, as if InPack were left out.
func InPack(pack string) CallOption {
	return func(q url.Values) {
		if pack != "" {
			q.Set("pack", pack)
		}
	}
}

func callQuery(opts []CallOption) url.Values {
	q := url.Values{}
	for _, o := range opts {
		if o != nil {
			o(q)
		}
	}
	return q
}

func withQuery(path string, q url.Values) string {
	if len(q) == 0 {
		return path
	}
	return path + "?" + q.Encode()
}
