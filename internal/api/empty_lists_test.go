package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/amqpserver"
	"github.com/dever-labs/mockly/internal/protocols/coapserver"
	"github.com/dever-labs/mockly/internal/protocols/dnsserver"
	"github.com/dever-labs/mockly/internal/protocols/ftpserver"
	"github.com/dever-labs/mockly/internal/protocols/graphqlserver"
	"github.com/dever-labs/mockly/internal/protocols/grpcserver"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/protocols/imapserver"
	"github.com/dever-labs/mockly/internal/protocols/kafkaserver"
	"github.com/dever-labs/mockly/internal/protocols/ldapserver"
	"github.com/dever-labs/mockly/internal/protocols/memcachedserver"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/protocols/redisserver"
	"github.com/dever-labs/mockly/internal/protocols/sipserver"
	"github.com/dever-labs/mockly/internal/protocols/smtpserver"
	"github.com/dever-labs/mockly/internal/protocols/snmpserver"
	"github.com/dever-labs/mockly/internal/protocols/stompserver"
	"github.com/dever-labs/mockly/internal/protocols/tcpserver"
	"github.com/dever-labs/mockly/internal/protocols/wsserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/webhook"
)

// emptyServers is the management API of a mockly with every protocol
// enabled and nothing in it: no mocks, messages, emails, traps, logs,
// scenarios or state.
func emptyServers() *Server {
	store, sc, log := state.New(), scenarios.New(nil), logger.New(10)
	return New(&config.Config{}, store, sc, log, webhook.New(10),
		httpserver.New(&config.HTTPConfig{Enabled: true}, store, sc, log, nil),
		wsserver.New(&config.WebSocketConfig{Enabled: true}, store, sc, log),
		grpcserver.New(&config.GRPCConfig{Enabled: true}, store, sc, log),
		graphqlserver.New(&config.GraphQLConfig{Enabled: true}, store, sc, log),
		tcpserver.New(&config.TCPConfig{Enabled: true}, store, sc, log),
		redisserver.New(&config.RedisConfig{Enabled: true}, store, sc, log),
		smtpserver.New(&config.SMTPConfig{Enabled: true}, sc, log),
		mqttserver.New(&config.MQTTConfig{Enabled: true}, store, sc, log),
		natsserver.New(&config.NATSConfig{Enabled: true}, store, sc, log),
		snmpserver.New(&config.SNMPConfig{Enabled: true}, store, sc, log),
		dnsserver.New(&config.DNSConfig{Enabled: true}, store, sc, log),
		amqpserver.New(&config.AMQPConfig{Enabled: true}, store, sc, log),
		kafkaserver.New(&config.KafkaConfig{Enabled: true}, store, sc, log),
		ldapserver.New(&config.LDAPConfig{Enabled: true}, store, sc, log),
		imapserver.New(&config.IMAPConfig{Enabled: true}, sc, log),
		ftpserver.New(&config.FTPConfig{Enabled: true}, sc, log),
		memcachedserver.New(&config.MemcachedConfig{Enabled: true}, store, sc, log),
		stompserver.New(&config.STOMPConfig{Enabled: true}, store, sc, log),
		coapserver.New(&config.CoAPConfig{Enabled: true}, store, sc, log),
		sipserver.New(&config.SIPConfig{Enabled: true}, store, sc, log),
	)
}

// nulls returns the JSON paths under path of every null in v.
func nulls(path string, v any) []string {
	switch v := v.(type) {
	case nil:
		return []string{path}
	case []any:
		var out []string
		for _, e := range v {
			out = append(out, nulls(path+"[]", e)...)
		}
		return out
	case map[string]any:
		var out []string
		for k, e := range v {
			out = append(out, nulls(path+"."+k, e)...)
		}
		return out
	}
	return nil
}

// emptyListParams fills in the path parameters of the GET endpoints that
// answer without anything configured.
var emptyListParams = strings.NewReplacer("{mockId}", "none")

// TestAPI_EmptyListsAreArrays: every GET endpoint of an empty mockly (and
// the wait for zero calls) answers an empty list as [], never null —
// at the top level or in a field — whether the protocol's server is
// running or not. A JSON null used to come back for, e.g., the mocks of a
// protocol that had none.
func TestAPI_EmptyListsAreArrays(t *testing.T) {
	for name, s := range map[string]*Server{
		"servers running": emptyServers(),
		"no servers": New(&config.Config{}, state.New(), scenarios.New(nil), logger.New(10), nil,
			nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil, nil),
	} {
		t.Run(name, func(t *testing.T) {
			router := s.buildRouter()
			var routes []string
			if err := chi.Walk(router.(chi.Routes), func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
				// A protocol's fault is null when none is set, as documented.
				if strings.HasPrefix(route, "/api/fault/{protocol}") {
					return nil
				}
				if route = emptyListParams.Replace(route); method == http.MethodGet && isAPIPath(route) && !strings.Contains(route, "{") && route != "/api/logs/stream" {
					routes = append(routes, route)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			sort.Strings(routes)
			if len(routes) < 30 {
				t.Fatalf("only %d GET routes found: %v", len(routes), routes)
			}
			type request struct{ method, route, body string }
			requests := []request{{http.MethodPost, "/api/calls/http/none/wait", `{"count":0}`}}
			for _, route := range routes {
				requests = append(requests, request{http.MethodGet, route, ""})
			}
			for _, req := range requests {
				route := req.route
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(req.method, route, strings.NewReader(req.body)))
				if rec.Code != http.StatusOK {
					continue // e.g. a protocol that isn't running
				}
				var body any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Errorf("%s %s: not JSON: %v: %s", req.method, route, err, rec.Body)
					continue
				}
				for _, p := range nulls("", body) {
					if p == "" {
						p = "the body"
					}
					t.Errorf("%s %s: %s is null, want [] (or a value): %s", req.method, route, p, strings.TrimSpace(rec.Body.String()))
				}
			}
		})
	}
}
