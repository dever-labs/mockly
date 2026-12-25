package mocklydriver

import "net/url"

// CallOption narrows a helper that addresses a mock by id (GetCalls,
// ClearCalls, WaitForCalls, GetLogs, GetLogsCount) by adding to the
// management API request's query string.
type CallOption func(url.Values)

// InPack addresses the mock with that id in a loaded mock pack instead of
// the local config's, by sending "?pack=<host/namespace/name>" (a pack's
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
