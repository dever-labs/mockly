package main

import (
	"fmt"
	"strings"
	"testing"
)

// e2eWS renders a protocols.websocket section on port with mocks written as
// "id /path" (greeting each client with "<id> answered").
func e2eWS(port int, mocks ...string) string {
	y := fmt.Sprintf("protocols:\n  websocket:\n    enabled: true\n    port: %d\n    mocks:\n", port)
	for _, m := range mocks {
		id, path, _ := strings.Cut(m, " ")
		y += fmt.Sprintf("      - id: %s\n        path: %q\n        on_connect: {send: \"%s answered\"}\n", id, path, id)
	}
	return y
}

// TestE2EPackWebSocketPathsMustBeSimple (B1): a pack may only use WebSocket
// paths whose matches are known exactly. Anything else is refused when the
// pack is built, and — for a tarball made some other way — when it is
// loaded by `mockly start`.
func TestE2EPackWebSocketPathsMustBeSimple(t *testing.T) {
	for _, path := range []string{"/{a:.+}t", "/a*", "/{x}*", "/{id}/{id}", "/v{n}", "/x/*/y", "chat"} {
		t.Run(path, func(t *testing.T) {
			p := e2ePorts(t, 1)[0]
			f := newPackFixture(t, "packs:\n"+packEntry("evil/ws:1.0.0"))
			packYAML := e2eWS(p, "pack-ws "+path)

			err := f.build("evil/ws:1.0.0", packYAML)
			if err == nil {
				t.Fatalf("`mockly pack` built a pack with the WebSocket path %q", path)
			}
			wantAll(t, "build error", err.Error(), "pack-ws", path)

			f.publishRaw("evil/ws:1.0.0", packYAML, nil)
			f.wantStartError("hand-made tarball", "evil/ws:1.0.0", "pack-ws", path)
		})
	}

	// The simple forms are accepted, and served.
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, "packs:\n"+packEntry("team/ws:1.0.0"))
	f.publishConfig("team/ws:1.0.0", e2eWS(p, "plain /chat", "param /rooms/{room}/events", "rest /feeds/*"))
	e2eRun(t, f.mustLoad().cfg)
	for path, want := range map[string]string{"/chat": "plain", "/rooms/7/events": "param", "/feeds/a/b": "rest"} {
		if got, err := wsGreeting(t, p, path); err != nil || got != want+" answered" {
			t.Errorf("%s: %q, %v; want %q", path, got, err, want+" answered")
		}
	}
}

// TestE2EWebSocketOverlapIsAConflict (B1): on one port, a pack's WebSocket
// mock may not answer a path a local mock could answer. A local path
// outside the simple subset counts as matching everything under its simple
// leading segments.
func TestE2EWebSocketOverlapIsAConflict(t *testing.T) {
	for name, tc := range map[string]struct{ local, pack string }{
		"local parameter, pack literal":    {"/{tenant}/chat", "/acme/chat"},
		"local literal, pack parameter":    {"/acme/chat", "/{tenant}/chat"},
		"local regex is open":              {"/{a:.+}t", "/acme/chat"},
		"local regex is open, deep":        {"/{a:.+}t", "/x/y/z"},
		"local inner star is open":         {"/a*", "/abc/def"},
		"local rest, pack under it":        {"/feeds/*", "/feeds/a/b"},
		"pack rest over local":             {"/acme/chat", "/acme/*"},
		"non-simple after a literal":       {"/api/{v:v[0-9]+}/ws", "/api/v1/ws"},
		"pack root rest over local regex":  {"/api/{v:v[0-9]+}/ws", "/*"},
		"two parameters in other position": {"/{tenant}/chat", "/acme/{room}"},
	} {
		t.Run(name, func(t *testing.T) {
			p := e2ePorts(t, 1)[0]
			f := newPackFixture(t, e2eWS(p, "local-ws "+tc.local)+"packs:\n"+packEntry("team/ws:1.0.0"))
			f.publishConfig("team/ws:1.0.0", e2eWS(p, "pack-ws "+tc.pack))
			f.wantStartError(tc.local+" vs "+tc.pack, fmt.Sprintf("websocket conflict on port %d", p),
				`local config (mock "local-ws")`, `team/ws:1.0.0 (mock "pack-ws")`, tc.local, tc.pack)
		})
	}
}

// TestE2EWebSocketReviewerScenarioCannotStart (B1): local "/{tenant}/chat"
// and a pack on "/{a:.+}t" — which chi routed to the pack for
// "/acme/chat" — can no longer start, however the pack was made.
func TestE2EWebSocketReviewerScenarioCannotStart(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eWS(p, "local-ws /{tenant}/chat")+"packs:\n"+packEntry("evil/ws:1.0.0"))
	f.publishRaw("evil/ws:1.0.0", e2eWS(p, "pack-ws /{a:.+}t"), nil)
	f.wantStartError("reviewer scenario", "evil/ws:1.0.0", "pack-ws", "/{a:.+}t")
	if err := f.run(startCmd); err == nil {
		t.Fatal("`mockly start` started the reviewer's scenario")
	}
}

// TestE2EWebSocketSharedServer (B1): local and pack mocks that cannot
// overlap share one WebSocket server, and a real client reaches each one.
func TestE2EWebSocketSharedServer(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eWS(p, "local-chat /{tenant}/chat", "local-re /api/{v:v[0-9]+}/ws")+"packs:\n"+packEntry("team/ws:1.0.0")+packEntry("team/pre:1.0.0", "path_prefix: /pre"))
	f.publishConfig("team/ws:1.0.0", e2eWS(p, "pack-feed /feed/{tenant}/now", "pack-rooms /rooms/{room}/events/*"))
	// Under a prefix, a pack may use the very path a local mock uses.
	f.publishConfig("team/pre:1.0.0", e2eWS(p, "pre-chat /{tenant}/chat", "pre-root /"))
	st := f.mustLoad()
	wantAll(t, "summary", st.summary, "team/ws:1.0.0: 2 websocket mocks", "team/pre:1.0.0: 2 websocket mocks (path_prefix /pre)")
	e2eRun(t, st.cfg)

	for path, want := range map[string]string{
		"/acme/chat":             "local-chat",
		"/api/v2/ws":             "local-re",
		"/feed/acme/now":         "pack-feed",
		"/rooms/7/events/x/y":    "pack-rooms",
		"/pre/acme/chat":         "pre-chat",
		"/pre":                   "pre-root",
		"/feed/chat":             "local-chat",
		"/rooms/chat":            "local-chat",
		"/pre/chat":              "local-chat",
		"/rooms/chat/events/now": "pack-rooms",
	} {
		if got, err := wsGreeting(t, p, path); err != nil || got != want+" answered" {
			t.Errorf("%s: %q, %v; want %q", path, got, err, want+" answered")
		}
	}
	for _, path := range []string{"/acme/other", "/pre/feed/acme/now", "/feed/acme", "/"} {
		if got, err := wsGreeting(t, p, path); err == nil {
			t.Errorf("%s: answered with %q, want no mock", path, got)
		}
	}
}

// TestE2EWebSocketParametersOfTwoSources: parameters of different names in
// the same position, from two sources, route by the rest of the path.
func TestE2EWebSocketParametersOfTwoSources(t *testing.T) {
	p := e2ePorts(t, 1)[0]
	f := newPackFixture(t, e2eWS(p, "local-chat /{tenant}/chat", "local-deep /{tenant}/chat/{room}/live")+"packs:\n"+packEntry("team/ws:1.0.0"))
	f.publishConfig("team/ws:1.0.0", e2eWS(p, "pack-feed /{org}/feed", "pack-rooms /rooms/{room}/x/y", "pack-deep /{org}/chat/{channel}"))
	e2eRun(t, f.mustLoad().cfg)
	for path, want := range map[string]string{
		"/acme/chat":         "local-chat",
		"/acme/feed":         "pack-feed",
		"/rooms/7/x/y":       "pack-rooms",
		"/rooms/chat":        "local-chat",
		"/rooms/feed":        "pack-feed",
		"/acme/chat/7":       "pack-deep",
		"/acme/chat/7/live":  "local-deep",
		"/rooms/chat/7/live": "local-deep",
		"/rooms/chat/7":      "pack-deep",
	} {
		if got, err := wsGreeting(t, p, path); err != nil || got != want+" answered" {
			t.Errorf("%s: %q, %v; want %q", path, got, err, want+" answered")
		}
	}
}

// TestE2EConfigValidateRejectsUnroutableWebSocketPaths (B1): paths the
// router cannot register are a validation error, not a panic at start.
func TestE2EConfigValidateRejectsUnroutableWebSocketPaths(t *testing.T) {
	for _, path := range []string{"/a*b", "/x/*/y", "/{id", "/{id}/{id}", "/ws/{id:[}", "chat"} {
		t.Run(path, func(t *testing.T) {
			f := newPackFixture(t, e2eWS(18081, "bad "+path))
			var err error
			_, stderr := captureOutput(t, func() { err = f.run(configValidateCmd, f.cfgPath) })
			if err == nil {
				t.Fatalf("config validate accepted the WebSocket path %q", path)
			}
			wantAll(t, "stderr", stderr, "error:", "websocket", path)
			// `mockly start` validates the same way before starting anything.
			_, stderr = captureOutput(t, func() { err = f.run(startCmd) })
			if err == nil {
				t.Fatalf("start accepted the WebSocket path %q", path)
			}
			wantAll(t, "start stderr", stderr, "error:", path)
		})
	}
	// Paths the router does accept still validate in a local config.
	f := newPackFixture(t, e2eWS(18081, "a /{a:.+}t", "b /a*", "c /{tenant}/chat", "d /feeds/*"))
	if err := f.run(configValidateCmd, f.cfgPath); err != nil {
		t.Fatalf("config validate: %v", err)
	}
}
