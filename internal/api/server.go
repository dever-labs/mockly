// Package api implements the Mockly management REST API.
package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
	"github.com/go-chi/cors"

	"context"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/metrics"
	"github.com/dever-labs/mockly/internal/protocols/mqttserver"
	"github.com/dever-labs/mockly/internal/protocols/natsserver"
	"github.com/dever-labs/mockly/internal/protocols/smtpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/streamregistry"
	"github.com/dever-labs/mockly/internal/tlsutil"
	"github.com/dever-labs/mockly/internal/webhook"
)

// ProtocolServer is implemented by each protocol server so the API can read
// and write their mock lists.
type ProtocolServer interface {
	StatusInfo() map[string]interface{}
}

// StreamProtocol is implemented by each protocol server that supports
// long-lived (stream.keep_open: true / keep_open: true) streaming
// connections, letting the stream management API (GET /api/streams,
// POST /api/streams/push, POST /api/streams/close) list, push ad-hoc data
// into, and close them, in addition to whatever those connections'
// configured mock events already send.
type StreamProtocol interface {
	ListStreams() []streamregistry.Info
	// source is the pack of the mock addressed by mockID ("" for the
	// local config).
	PushStream(connID, source, mockID, data string) (int, error)
	CloseStream(connID, source, mockID, errMsg string) (int, error)
}

// HTTPProtocol is the subset of httpserver.Server used by the API.
type HTTPProtocol interface {
	ProtocolServer
	GetMocks() []config.HTTPMock
	SetMocks([]config.HTTPMock)
	CallCount(mockID string) int64
	CallCountOf(source, mockID string) int64
	ResetCallCount(source, mockID string)
	ResetCallCounts()
	StreamProtocol
}

// WSProtocol is the subset of wsserver.Server used by the API.
type WSProtocol interface {
	ProtocolServer
	GetMocks() []config.WebSocketMock
	SetMocks([]config.WebSocketMock)
}

// GRPCProtocol is the subset of grpcserver.Server used by the API.
type GRPCProtocol interface {
	ProtocolServer
	GetMocks() []config.GRPCMock
	SetMocks([]config.GRPCMock)
	StreamProtocol
}

// GraphQLProtocol is the subset of graphqlserver.Server used by the API.
type GraphQLProtocol interface {
	ProtocolServer
	GetMocks() []config.GraphQLMock
	SetMocks([]config.GraphQLMock)
	StreamProtocol
}

// TCPProtocol is the subset of tcpserver.Server used by the API.
type TCPProtocol interface {
	ProtocolServer
	GetMocks() []config.TCPMock
	SetMocks([]config.TCPMock)
}

// RedisProtocol is the subset of redisserver.Server used by the API.
type RedisProtocol interface {
	ProtocolServer
	GetMocks() []config.RedisMock
	SetMocks([]config.RedisMock)
	ResetData()
}

// SMTPProtocol is the subset of smtpserver.Server used by the API.
type SMTPProtocol interface {
	ProtocolServer
	GetRules() []config.SMTPRule
	SetRules([]config.SMTPRule)
	GetInbox() *smtpserver.Inbox
}

// MQTTProtocol is the subset of mqttserver.Server used by the API.
type MQTTProtocol interface {
	ProtocolServer
	GetMocks() []config.MQTTMock
	SetMocks([]config.MQTTMock)
	GetMessageStore() *mqttserver.MessageStore
}

// NATSProtocol is the subset of natsserver.Server used by the API.
type NATSProtocol interface {
	ProtocolServer
	GetMocks() []config.NATSMock
	SetMocks([]config.NATSMock)
	GetMessageStore() *natsserver.MessageStore
}

// SNMPProtocol is the subset of snmpserver.Server used by the API.
type SNMPProtocol interface {
	ProtocolServer
	GetMocks() []config.SNMPMock
	SetMocks([]config.SNMPMock)
	GetTraps() []config.SNMPTrap
	SetTraps([]config.SNMPTrap)
	SendTrap(id string) error
}

// Server is the management API HTTP server.
type Server struct {
	cfg *config.Config // as started: what the API itself listens with
	// current is the config the protocol servers serve: cfg, until a
	// --watch reload applies another (Reload). POST /api/reset restores
	// its mocks.
	currentMu sync.RWMutex
	current   *config.Config
	store     *state.Store
	scenarios *scenarios.Store
	log       *logger.Logger
	webhooks  *webhook.Sender
	http      HTTPProtocol
	ws        WSProtocol
	grpc      GRPCProtocol
	graphql   GraphQLProtocol
	tcp       TCPProtocol
	redis     RedisProtocol
	smtp      SMTPProtocol
	mqtt      MQTTProtocol
	nats      NATSProtocol
	snmp      SNMPProtocol
	dns       DNSProtocol
	amqp      AMQPProtocol
	kafka     KafkaProtocol
	ldap      LDAPProtocol
	imap      IMAPProtocol
	ftp       FTPProtocol
	memcached MemcachedProtocol
	stomp     STOMPProtocol
	coap      CoAPProtocol
	sip       SIPProtocol
	metrics   *metrics.Registry
	server    *http.Server
	uiFiles   http.FileSystem
}

// SetMetrics attaches a metrics.Registry, enabling the GET /metrics route
// (still gated by the api.metrics.enabled config flag). Optional — if never
// called (or cfg.Mockly.API.Metrics.Enabled is false), /metrics is never
// registered on the router.
func (s *Server) SetMetrics(m *metrics.Registry) {
	s.metrics = m
}

// Reload makes cfg the config the protocol servers serve: apply hands it
// to them. It runs under the lock POST /api/reset holds, so a reset
// restores the mocks of the config before or of the one after, never of
// one the servers no longer serve. Settings read only at startup (the
// API's port, TLS, CORS) stay as started; a reload that changes them is
// refused before it gets here.
func (s *Server) Reload(cfg *config.Config, apply func()) {
	s.currentMu.Lock()
	defer s.currentMu.Unlock()
	if apply != nil {
		apply()
	}
	s.current = cfg
}

// currentConfig is the config the protocol servers serve (see Reload).
func (s *Server) currentConfig() *config.Config {
	s.currentMu.RLock()
	defer s.currentMu.RUnlock()
	return s.current
}

// New creates a management API Server.
func New(
	cfg *config.Config,
	store *state.Store,
	sc *scenarios.Store,
	log *logger.Logger,
	wh *webhook.Sender,
	httpSrv HTTPProtocol,
	wsSrv WSProtocol,
	grpcSrv GRPCProtocol,
	graphqlSrv GraphQLProtocol,
	tcpSrv TCPProtocol,
	redisSrv RedisProtocol,
	smtpSrv SMTPProtocol,
	mqttSrv MQTTProtocol,
	natsSrv NATSProtocol,
	snmpSrv SNMPProtocol,
	dnsSrv DNSProtocol,
	amqpSrv AMQPProtocol,
	kafkaSrv KafkaProtocol,
	ldapSrv LDAPProtocol,
	imapSrv IMAPProtocol,
	ftpSrv FTPProtocol,
	memcachedSrv MemcachedProtocol,
	stompSrv STOMPProtocol,
	coapSrv CoAPProtocol,
	sipSrv SIPProtocol,
) *Server {
	return &Server{
		cfg:       cfg,
		current:   cfg,
		store:     store,
		scenarios: sc,
		log:       log,
		webhooks:  wh,
		http:      httpSrv,
		ws:        wsSrv,
		grpc:      grpcSrv,
		graphql:   graphqlSrv,
		tcp:       tcpSrv,
		redis:     redisSrv,
		smtp:      smtpSrv,
		mqtt:      mqttSrv,
		nats:      natsSrv,
		snmp:      snmpSrv,
		dns:       dnsSrv,
		amqp:      amqpSrv,
		kafka:     kafkaSrv,
		ldap:      ldapSrv,
		imap:      imapSrv,
		ftp:       ftpSrv,
		memcached: memcachedSrv,
		stomp:     stompSrv,
		coap:      coapSrv,
		sip:       sipSrv,
	}
}

// Start begins listening. Blocks until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	r := s.buildRouter()
	addr := fmt.Sprintf(":%d", s.cfg.Mockly.API.Port)
	s.server = &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 5 * time.Second}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("api server listen %s: %w", addr, err)
	}
	ln, err = tlsutil.WrapListener(ln, s.cfg.Mockly.API.TLS)
	if err != nil {
		return fmt.Errorf("api server tls: %w", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.server.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.server.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

func (s *Server) buildRouter() http.Handler {
	r := chi.NewRouter()
	r.Use(middleware.Recoverer)

	corsEnabled := true
	if s.cfg.Mockly.API.CORS != nil && s.cfg.Mockly.API.CORS.Enabled != nil {
		corsEnabled = *s.cfg.Mockly.API.CORS.Enabled
	}
	if corsEnabled {
		origins := []string{"*"}
		methods := []string{"GET", "POST", "PUT", "PATCH", "DELETE", "OPTIONS"}
		headers := []string{"*"}
		if c := s.cfg.Mockly.API.CORS; c != nil {
			if len(c.AllowedOrigins) > 0 {
				origins = c.AllowedOrigins
			}
			if len(c.AllowedMethods) > 0 {
				methods = c.AllowedMethods
			}
			if len(c.AllowedHeaders) > 0 {
				headers = c.AllowedHeaders
			}
		}
		r.Use(cors.Handler(cors.Options{
			AllowedOrigins: origins,
			AllowedMethods: methods,
			AllowedHeaders: headers,
		}))
	}
	// HEAD is answered by the GET route (a monitor's HEAD /api/health),
	// the body dropped by net/http.
	r.Use(middleware.GetHead)

	// Registered outside the JSON-content-type group below: Prometheus
	// scrapers expect the text exposition format's own content type. The
	// enabled/metrics-attached check happens per-request (not at router
	// build time) so SetMetrics can be called at any point relative to
	// Start.
	r.Get("/metrics", func(w http.ResponseWriter, req *http.Request) {
		if s.metrics == nil || s.cfg.Mockly.API.Metrics == nil || !s.cfg.Mockly.API.Metrics.Enabled {
			http.NotFound(w, req)
			return
		}
		s.metrics.Handler().ServeHTTP(w, req)
	})

	// Server-sent events, not JSON: also outside the group below. Its CORS
	// headers are the CORS middleware's above, as for every other route.
	r.Get("/api/logs/stream", s.streamLogs)

	r.Group(func(r chi.Router) {
		r.Use(middleware.SetHeader("Content-Type", "application/json"))

		r.Get("/api/health", s.health)
		r.Get("/api/protocols", s.listProtocols)
		r.Get("/api/mocks/http", s.listHTTPMocks)
		r.Post("/api/mocks/http", s.addHTTPMock)
		r.Put("/api/mocks/http/{id}", s.updateHTTPMock)
		r.Patch("/api/mocks/http/{id}", s.patchHTTPMock)
		r.Delete("/api/mocks/http/{id}", s.deleteHTTPMock)

		r.Get("/api/mocks/websocket", s.listWSMocks)
		r.Post("/api/mocks/websocket", s.addWSMock)
		r.Put("/api/mocks/websocket/{id}", s.updateWSMock)
		r.Patch("/api/mocks/websocket/{id}", s.patchWSMock)
		r.Delete("/api/mocks/websocket/{id}", s.deleteWSMock)

		r.Get("/api/mocks/grpc", s.listGRPCMocks)
		r.Post("/api/mocks/grpc", s.addGRPCMock)
		r.Put("/api/mocks/grpc/{id}", s.updateGRPCMock)
		r.Patch("/api/mocks/grpc/{id}", s.patchGRPCMock)
		r.Delete("/api/mocks/grpc/{id}", s.deleteGRPCMock)

		// GraphQL mocks
		r.Get("/api/mocks/graphql", s.listGraphQLMocks)
		r.Post("/api/mocks/graphql", s.addGraphQLMock)
		r.Put("/api/mocks/graphql/{id}", s.updateGraphQLMock)
		r.Delete("/api/mocks/graphql/{id}", s.deleteGraphQLMock)

		// TCP mocks
		r.Get("/api/mocks/tcp", s.listTCPMocks)
		r.Post("/api/mocks/tcp", s.addTCPMock)
		r.Put("/api/mocks/tcp/{id}", s.updateTCPMock)
		r.Delete("/api/mocks/tcp/{id}", s.deleteTCPMock)

		// Redis mocks
		r.Get("/api/mocks/redis", s.listRedisMocks)
		r.Post("/api/mocks/redis", s.addRedisMock)
		r.Put("/api/mocks/redis/{id}", s.updateRedisMock)
		r.Delete("/api/mocks/redis/{id}", s.deleteRedisMock)

		// SMTP rules + inbox
		r.Get("/api/mocks/smtp", s.listSMTPRules)
		r.Post("/api/mocks/smtp", s.addSMTPRule)
		r.Put("/api/mocks/smtp/{id}", s.updateSMTPRule)
		r.Delete("/api/mocks/smtp/{id}", s.deleteSMTPRule)
		r.Get("/api/emails", s.listEmails)
		r.Delete("/api/emails", s.clearEmails)
		// Outbound webhooks (attempt history + manual "send now")
		r.Get("/api/webhooks", s.listWebhooks)
		r.Delete("/api/webhooks", s.clearWebhooks)
		r.Post("/api/webhooks/send", s.sendWebhook)
		// MQTT mocks + captured messages
		r.Get("/api/mocks/mqtt", s.listMQTTMocks)
		r.Post("/api/mocks/mqtt", s.addMQTTMock)
		r.Put("/api/mocks/mqtt/{id}", s.updateMQTTMock)
		r.Delete("/api/mocks/mqtt/{id}", s.deleteMQTTMock)
		r.Get("/api/mqtt/messages", s.listMQTTMessages)
		r.Delete("/api/mqtt/messages", s.clearMQTTMessages)
		r.Get("/api/mocks/nats", s.listNATSMocks)
		r.Post("/api/mocks/nats", s.addNATSMock)
		r.Put("/api/mocks/nats/{id}", s.updateNATSMock)
		r.Delete("/api/mocks/nats/{id}", s.deleteNATSMock)
		r.Get("/api/nats/messages", s.listNATSMessages)
		r.Delete("/api/nats/messages", s.clearNATSMessages)

		// SNMP mocks + traps
		r.Get("/api/mocks/snmp", s.listSNMPMocks)
		r.Post("/api/mocks/snmp", s.addSNMPMock)
		r.Put("/api/mocks/snmp/{id}", s.updateSNMPMock)
		r.Delete("/api/mocks/snmp/{id}", s.deleteSNMPMock)
		r.Get("/api/snmp/traps", s.listSNMPTraps)
		r.Post("/api/snmp/traps", s.addSNMPTrap)
		r.Post("/api/snmp/traps/{id}/send", s.sendSNMPTrap)

		// Cross-protocol streaming connection management (HTTP SSE/chunked
		// with stream.keep_open: true, gRPC streaming with keep_open: true,
		// and GraphQL subscriptions — all of which stay open indefinitely
		// once their configured events run out, accepting further ad-hoc
		// data or an explicit close via this API).
		r.Get("/api/streams", s.listStreams)
		r.Post("/api/streams/push", s.pushStream)
		r.Post("/api/streams/close", s.closeStream)

		r.Get("/api/mocks/dns", s.listDNSMocks)
		r.Post("/api/mocks/dns", s.addDNSMock)
		r.Put("/api/mocks/dns/{id}", s.updateDNSMock)
		r.Delete("/api/mocks/dns/{id}", s.deleteDNSMock)

		r.Get("/api/mocks/amqp", s.listAMQPMocks)
		r.Post("/api/mocks/amqp", s.addAMQPMock)
		r.Put("/api/mocks/amqp/{id}", s.updateAMQPMock)
		r.Delete("/api/mocks/amqp/{id}", s.deleteAMQPMock)
		r.Get("/api/amqp/messages", s.listAMQPMessages)
		r.Delete("/api/amqp/messages", s.clearAMQPMessages)

		r.Get("/api/mocks/kafka", s.listKafkaMocks)
		r.Post("/api/mocks/kafka", s.addKafkaMock)
		r.Put("/api/mocks/kafka/{id}", s.updateKafkaMock)
		r.Delete("/api/mocks/kafka/{id}", s.deleteKafkaMock)
		r.Get("/api/kafka/messages", s.listKafkaMessages)
		r.Delete("/api/kafka/messages", s.clearKafkaMessages)

		r.Get("/api/mocks/ldap", s.listLDAPMocks)
		r.Post("/api/mocks/ldap", s.addLDAPMock)
		r.Put("/api/mocks/ldap/{id}", s.updateLDAPMock)
		r.Delete("/api/mocks/ldap/{id}", s.deleteLDAPMock)

		r.Get("/api/mocks/imap", s.listIMAPMailboxes)
		r.Post("/api/mocks/imap", s.addIMAPMailbox)
		r.Put("/api/mocks/imap/{id}", s.updateIMAPMailbox)
		r.Delete("/api/mocks/imap/{id}", s.deleteIMAPMailbox)

		r.Get("/api/mocks/ftp", s.listFTPFiles)
		r.Post("/api/mocks/ftp", s.addFTPFile)
		r.Put("/api/mocks/ftp/{id}", s.updateFTPFile)
		r.Delete("/api/mocks/ftp/{id}", s.deleteFTPFile)

		r.Get("/api/mocks/memcached", s.listMemcachedMocks)
		r.Post("/api/mocks/memcached", s.addMemcachedMock)
		r.Put("/api/mocks/memcached/{id}", s.updateMemcachedMock)
		r.Delete("/api/mocks/memcached/{id}", s.deleteMemcachedMock)

		r.Get("/api/mocks/stomp", s.listSTOMPMocks)
		r.Post("/api/mocks/stomp", s.addSTOMPMock)
		r.Put("/api/mocks/stomp/{id}", s.updateSTOMPMock)
		r.Delete("/api/mocks/stomp/{id}", s.deleteSTOMPMock)
		r.Get("/api/stomp/messages", s.listSTOMPMessages)
		r.Delete("/api/stomp/messages", s.clearSTOMPMessages)

		r.Get("/api/mocks/coap", s.listCoAPMocks)
		r.Post("/api/mocks/coap", s.addCoAPMock)
		r.Put("/api/mocks/coap/{id}", s.updateCoAPMock)
		r.Delete("/api/mocks/coap/{id}", s.deleteCoAPMock)

		r.Get("/api/mocks/sip", s.listSIPMocks)
		r.Post("/api/mocks/sip", s.addSIPMock)
		r.Put("/api/mocks/sip/{id}", s.updateSIPMock)
		r.Delete("/api/mocks/sip/{id}", s.deleteSIPMock)

		r.Get("/api/state", s.getState)
		// Registered as its own route: "namespaces" is not a state key here.
		r.Get("/api/state/namespaces", s.listStateNamespaces)
		r.Post("/api/state", s.setState)
		r.Delete("/api/state", s.resetStatePrefix)
		r.Delete("/api/state/{key}", s.deleteState)

		// Scenarios
		r.Get("/api/scenarios", s.listScenarios)
		r.Post("/api/scenarios", s.createScenario)
		r.Get("/api/scenarios/active", s.listActiveScenarios)
		r.Get("/api/scenarios/{id}", s.getScenario)
		r.Put("/api/scenarios/{id}", s.updateScenario)
		r.Delete("/api/scenarios/{id}", s.deleteScenario)
		r.Post("/api/scenarios/{id}/activate", s.activateScenario)
		r.Delete("/api/scenarios/{id}/activate", s.deactivateScenario)
		r.Post("/api/scenarios/{id}/deactivate", s.deactivateScenario)

		// Direct fault injection
		r.Get("/api/fault", s.getAllFaults)
		r.Delete("/api/fault", s.clearAllFaults)
		r.Get("/api/fault/{protocol}", s.getProtocolFault)
		r.Post("/api/fault/{protocol}", s.setProtocolFault)
		r.Delete("/api/fault/{protocol}", s.clearProtocolFault)
		r.Get("/api/fault/{protocol}/effective", s.getEffectiveProtocolFault)

		r.Get("/api/logs", s.getLogs)
		r.Delete("/api/logs", s.clearLogs)
		r.Get("/api/logs/count", s.getLogsCount)

		// Call verification
		r.Get("/api/calls/http/{mockId}", s.getHTTPCalls)
		r.Delete("/api/calls/http/{mockId}", s.clearHTTPMockCalls)
		r.Delete("/api/calls/http", s.clearAllHTTPCalls)
		r.Post("/api/calls/http/{mockId}/wait", s.waitHTTPCalls)

		r.Post("/api/reset", s.reset)
	})

	// Anything no route matches: a JSON error under /api, whether or not the
	// UI is attached (a mistyped API URL is not a page of the UI), else the
	// UI with its SPA fallback, if attached.
	var ui http.Handler
	if s.uiFiles != nil {
		ui = spaHandler(s.uiFiles)
	}
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		switch {
		case isAPIPath(req.URL.Path):
			w.Header().Set("Content-Type", "application/json")
			writeError(w, http.StatusNotFound, "no such endpoint: "+req.Method+" "+req.URL.Path)
		case ui != nil:
			ui.ServeHTTP(w, req)
		default:
			http.NotFound(w, req)
		}
	})
	r.MethodNotAllowed(func(w http.ResponseWriter, req *http.Request) {
		if allow := allowedMethods(r, req.URL.Path); allow != "" {
			w.Header().Set("Allow", allow)
		}
		if !isAPIPath(req.URL.Path) {
			http.Error(w, http.StatusText(http.StatusMethodNotAllowed), http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		writeError(w, http.StatusMethodNotAllowed, "method "+req.Method+" not allowed on "+req.URL.Path)
	})

	return r
}

// isAPIPath reports whether path is the management API's: /api or below.
func isAPIPath(path string) bool {
	return path == "/api" || strings.HasPrefix(path, "/api/")
}

// allowedMethods lists, for an Allow header, the methods r has a route for
// at path, and HEAD where it has GET.
func allowedMethods(r chi.Routes, path string) string {
	var allowed []string
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		if r.Match(chi.NewRouteContext(), m, path) {
			allowed = append(allowed, m)
			if m == http.MethodGet {
				allowed = append(allowed, http.MethodHead) // middleware.GetHead
			}
		}
	}
	return strings.Join(allowed, ", ")
}

// AttachUI registers an embedded file system to be served as the single-page app.
func (s *Server) AttachUI(files http.FileSystem) {
	s.uiFiles = files
}

// ---------------------------------------------------------------------------
// Health
// ---------------------------------------------------------------------------

func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---------------------------------------------------------------------------
// Protocols
// ---------------------------------------------------------------------------

func (s *Server) listProtocols(w http.ResponseWriter, r *http.Request) {
	var protocols []map[string]interface{}
	for _, p := range []ProtocolServer{s.http, s.ws, s.grpc, s.graphql, s.tcp, s.redis, s.smtp, s.mqtt, s.nats, s.snmp, s.dns, s.amqp, s.kafka, s.ldap, s.imap, s.ftp, s.memcached, s.stomp, s.coap, s.sip} {
		if p != nil {
			protocols = append(protocols, p.StatusInfo())
		}
	}
	writeJSON(w, http.StatusOK, protocols)
}

// ---------------------------------------------------------------------------
// HTTP mocks
// ---------------------------------------------------------------------------

// resolveAddedMockBody rejects both a body.dir and a body.file reference
// on an added/updated mock: this single-mock management endpoint is a
// network-reachable control plane and should never resolve a caller-
// supplied file path against the server's own filesystem — that would be
// a path-traversal (CWE-22) attack surface for any untrusted caller able
// to reach the API, even with escape validation in place. Path references
// (body.file/body.dir) remain supported, but only via mockly.yaml
// (config.Load), which resolves them in-process against the config file's
// own directory, never over the network.
//
// The CLI's "mockly add page --file/--dir" command reads file content
// client-side and POSTs it as a literal body instead of a path reference
// (see cmd/mockly/mocks.go's addPageCmd and config.ExpandDirToLiteralMocks),
// so this restriction doesn't affect it.
func resolveAddedMockBody(m *config.HTTPMock) error {
	if m.Response.Body.Dir != "" {
		return fmt.Errorf(`body.dir isn't supported via this endpoint — use "mockly add page --dir", which expands a folder into one mock per file and adds each individually`)
	}
	if m.Response.Body.File != "" {
		return fmt.Errorf(`body.file isn't supported via this endpoint (it would require resolving a caller-supplied path against the server's filesystem) — use "mockly add page --file", which reads the file client-side and sends its content instead`)
	}
	for i, seq := range m.Sequence {
		if seq.Body.File != "" {
			return fmt.Errorf(`sequence[%d].body.file isn't supported via this endpoint — provide literal body content instead`, i)
		}
	}
	return nil
}

// httpResponsePatch carries only the response fields that should change.
type httpResponsePatch struct {
	Status  *int              `json:"status,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
	Body    *string           `json:"body,omitempty"`
	Delay   *config.Duration  `json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// WebSocket mocks
// ---------------------------------------------------------------------------

// wsOnConnectPatch carries only the WS on_connect fields to change.
type wsOnConnectPatch struct {
	Send  *string          `json:"send,omitempty"`
	Delay *config.Duration `json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// gRPC mocks
// ---------------------------------------------------------------------------

// grpcResponsePatch carries only the gRPC response fields to change.
type grpcResponsePatch struct {
	Response map[string]interface{} `json:"response,omitempty"`
	Error    *config.GRPCError      `json:"error,omitempty"`
	Delay    *config.Duration       `json:"delay,omitempty"`
}

// ---------------------------------------------------------------------------
// Scenarios
// ---------------------------------------------------------------------------

// Scenarios are kept per source, like mocks: the local config's, and each
// pack's (config.Scenario.Source). The endpoints that take an id address the
// local scenario with that id unless "?pack=<host/namespace/name>" names the
// pack whose scenario is meant. A pack's scenario is read-only — it cannot
// be replaced or deleted, and none can be created in a pack — but it can be
// activated and deactivated.

func (s *Server) listScenarios(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.scenarios.All())
}

// decodeScenario reads a scenario from a request body. What a client sends
// is always a local scenario: a "source" is refused.
func decodeScenario(r *http.Request) (config.Scenario, error) {
	var sc config.Scenario
	if err := decodeBody(r, &sc); err != nil {
		return sc, err
	}
	if sc.Source != "" {
		return sc, errors.New(sourceNotSettable)
	}
	return sc, nil
}

// scenarioNotFound answers 404 for a scenario that does not exist where the
// request looked for it, saying where else it exists.
func (s *Server) scenarioNotFound(w http.ResponseWriter, pack, id string) {
	if pack != "" {
		writeError(w, http.StatusNotFound, fmt.Sprintf("scenario %q not found in pack %s", id, pack))
		return
	}
	var packs []string
	for _, sc := range s.scenarios.All() {
		if sc.ID == id && sc.Source != "" {
			packs = append(packs, sc.Source)
		}
	}
	if len(packs) == 0 {
		writeError(w, http.StatusNotFound, "scenario not found")
		return
	}
	writeError(w, http.StatusNotFound, fmt.Sprintf("scenario not found: no local scenario has the id %q, but pack %s has one; a pack's scenario is addressed with ?pack=, as in ?pack=%s", id, strings.Join(packs, ", "), url.QueryEscape(packs[0])))
}

func (s *Server) createScenario(w http.ResponseWriter, r *http.Request) {
	if pack := r.URL.Query().Get("pack"); pack != "" {
		writeError(w, http.StatusBadRequest, "a scenario cannot be created in a pack: pack scenarios are read-only (leave ?pack= out to create a local scenario)")
		return
	}
	sc, err := decodeScenario(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	created := s.scenarios.Set(sc)
	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) getScenario(w http.ResponseWriter, r *http.Request) {
	id := urlParam(r, "id")
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	sc, ok := s.scenarios.GetFrom(pack, id)
	if !ok {
		s.scenarioNotFound(w, pack, id)
		return
	}
	writeJSON(w, http.StatusOK, sc)
}

// localScenario finds the local scenario a PUT or DELETE is about. It
// answers 409 when the request addresses a pack's scenario, and 404 when
// there is no such scenario.
func (s *Server) localScenario(w http.ResponseWriter, r *http.Request) (id string, ok bool) {
	id = urlParam(r, "id")
	pack, ok := s.packParam(w, r)
	if !ok {
		return id, false
	}
	if _, found := s.scenarios.GetFrom(pack, id); !found {
		s.scenarioNotFound(w, pack, id)
		return id, false
	}
	if pack != "" {
		writeJSON(w, http.StatusConflict, map[string]string{
			"error": fmt.Sprintf("scenario %q comes from pack %s and is read-only (it can be activated and deactivated); change it in the pack, or define a scenario of your own in your config", id, pack),
			"pack":  pack,
		})
		return id, false
	}
	return id, true
}

func (s *Server) updateScenario(w http.ResponseWriter, r *http.Request) {
	id, ok := s.localScenario(w, r)
	if !ok {
		return
	}
	sc, err := decodeScenario(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	sc.ID = id
	updated := s.scenarios.Set(sc)
	writeJSON(w, http.StatusOK, updated)
}

func (s *Server) deleteScenario(w http.ResponseWriter, r *http.Request) {
	id, ok := s.localScenario(w, r)
	if !ok {
		return
	}
	if !s.scenarios.Delete(id) {
		writeError(w, http.StatusNotFound, "scenario not found")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

func (s *Server) listActiveScenarios(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]interface{}{
		"active":    s.scenarios.ActiveIDs(),
		"scenarios": s.scenarios.ActiveScenarios(),
	})
}

// activationResult is the response of the activate/deactivate endpoints:
// the id as addressed, the pack if one was, and the active list, in which a
// pack's scenario appears as "<pack>/<id>" (scenarios.QualifiedID).
func (s *Server) activationResult(verb, pack, id string) map[string]interface{} {
	out := map[string]interface{}{
		verb:     id,
		"active": s.scenarios.ActiveIDs(),
	}
	if pack != "" {
		out["pack"] = pack
	}
	return out
}

func (s *Server) activateScenario(w http.ResponseWriter, r *http.Request) {
	id := urlParam(r, "id")
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	if !s.scenarios.ActivateFrom(pack, id) {
		s.scenarioNotFound(w, pack, id)
		return
	}
	writeJSON(w, http.StatusOK, s.activationResult("activated", pack, id))
}

func (s *Server) deactivateScenario(w http.ResponseWriter, r *http.Request) {
	id := urlParam(r, "id")
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	if _, ok := s.scenarios.GetFrom(pack, id); !ok {
		s.scenarioNotFound(w, pack, id)
		return
	}
	s.scenarios.DeactivateFrom(pack, id)
	writeJSON(w, http.StatusOK, s.activationResult("deactivated", pack, id))
}

// ---------------------------------------------------------------------------
// Direct fault injection
// ---------------------------------------------------------------------------

func (s *Server) getAllFaults(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, s.scenarios.DirectFaults())
}

func (s *Server) clearAllFaults(w http.ResponseWriter, r *http.Request) {
	s.scenarios.ClearDirectFaults()
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getProtocolFault(w http.ResponseWriter, r *http.Request) {
	protocol := urlParam(r, "protocol")
	fault, ok := s.scenarios.GetDirectProtocolFault(protocol)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown protocol %q", protocol))
		return
	}
	writeJSON(w, http.StatusOK, fault)
}

func (s *Server) setProtocolFault(w http.ResponseWriter, r *http.Request) {
	protocol := urlParam(r, "protocol")
	body, err := io.ReadAll(r.Body)
	if err != nil {
		writeError(w, http.StatusBadRequest, "failed to read body")
		return
	}
	if err := s.scenarios.SetDirectProtocolFaultJSON(protocol, body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	stored, _ := s.scenarios.GetDirectProtocolFault(protocol)
	writeJSON(w, http.StatusOK, stored)
}

func (s *Server) clearProtocolFault(w http.ResponseWriter, r *http.Request) {
	protocol := urlParam(r, "protocol")
	if !s.scenarios.ClearDirectProtocolFault(protocol) {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown protocol %q", protocol))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) getEffectiveProtocolFault(w http.ResponseWriter, r *http.Request) {
	protocol := urlParam(r, "protocol")
	fault, ok := s.scenarios.GetEffectiveProtocolFault(protocol)
	if !ok {
		writeError(w, http.StatusNotFound, fmt.Sprintf("unknown protocol %q", protocol))
		return
	}
	writeJSON(w, http.StatusOK, fault)
}

// ---------------------------------------------------------------------------
// GraphQL mocks
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// TCP mocks
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// Redis mocks
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// SMTP rules + inbox
// ---------------------------------------------------------------------------

func (s *Server) listEmails(w http.ResponseWriter, r *http.Request) {
	if s.smtp == nil {
		writeJSON(w, http.StatusOK, []config.ReceivedEmail{})
		return
	}
	writeJSON(w, http.StatusOK, s.smtp.GetInbox().All())
}

func (s *Server) clearEmails(w http.ResponseWriter, r *http.Request) {
	if s.smtp != nil {
		s.smtp.GetInbox().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// ---------------------------------------------------------------------------
// Outbound webhooks (attempt history + manual "send now")
// ---------------------------------------------------------------------------

// listWebhooks returns the history of outbound webhook attempts, oldest first.
func (s *Server) listWebhooks(w http.ResponseWriter, r *http.Request) {
	if s.webhooks == nil {
		writeJSON(w, http.StatusOK, []webhook.Record{})
		return
	}
	writeJSON(w, http.StatusOK, s.webhooks.History().All())
}

// clearWebhooks clears the recorded webhook attempt history.
func (s *Server) clearWebhooks(w http.ResponseWriter, r *http.Request) {
	if s.webhooks != nil {
		s.webhooks.History().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// sendWebhook fires a one-off outbound webhook synchronously, independent of
// any mock — useful for simulating an out-of-band callback (e.g. a payment
// gateway notification) on demand.
//
//	POST /api/webhooks/send
//	Body: {"url": "...", "method": "POST", "headers": {...}, "body": "..."}
func (s *Server) sendWebhook(w http.ResponseWriter, r *http.Request) {
	if s.webhooks == nil {
		writeError(w, http.StatusServiceUnavailable, "webhooks not enabled")
		return
	}
	var wh config.Webhook
	if err := decodeBody(r, &wh); err != nil {
		writeError(w, http.StatusBadRequest, "invalid request body: "+err.Error())
		return
	}
	if wh.URL == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}
	rec := s.webhooks.SendAdHoc(wh)
	writeJSON(w, http.StatusOK, rec)
}

// ---------------------------------------------------------------------------
// MQTT mocks + captured messages
// ---------------------------------------------------------------------------

func (s *Server) listMQTTMessages(w http.ResponseWriter, r *http.Request) {
	if s.mqtt == nil {
		writeJSON(w, http.StatusOK, []interface{}{})
		return
	}
	writeJSON(w, http.StatusOK, s.mqtt.GetMessageStore().All())
}

func (s *Server) clearMQTTMessages(w http.ResponseWriter, r *http.Request) {
	if s.mqtt != nil {
		s.mqtt.GetMessageStore().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// ---------------------------------------------------------------------------
// NATS mocks + captured messages
// ---------------------------------------------------------------------------

func (s *Server) listNATSMessages(w http.ResponseWriter, r *http.Request) {
	if s.nats == nil {
		writeJSON(w, http.StatusOK, []interface{}{})
		return
	}
	writeJSON(w, http.StatusOK, s.nats.GetMessageStore().All())
}

func (s *Server) clearNATSMessages(w http.ResponseWriter, r *http.Request) {
	if s.nats != nil {
		s.nats.GetMessageStore().Clear()
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// ---------------------------------------------------------------------------
// SNMP mocks + traps
// ---------------------------------------------------------------------------

func (s *Server) sendSNMPTrap(w http.ResponseWriter, r *http.Request) {
	if s.snmp == nil {
		writeError(w, http.StatusServiceUnavailable, "snmp protocol not enabled")
		return
	}
	id := urlParam(r, "id")
	if err := s.snmp.SendTrap(id); err != nil {
		writeError(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"sent": id})
}

// streamProtocols returns the registered StreamProtocol for name
// ("http"/"grpc"/"graphql"), or nil (with ok=false) if name is unknown or
// that protocol isn't enabled/registered.
func (s *Server) streamProtocolByName(name string) (StreamProtocol, bool) {
	switch name {
	case "http":
		if s.http == nil {
			return nil, false
		}
		return s.http, true
	case "grpc":
		if s.grpc == nil {
			return nil, false
		}
		return s.grpc, true
	case "graphql":
		if s.graphql == nil {
			return nil, false
		}
		return s.graphql, true
	default:
		return nil, false
	}
}

// listStreams returns every currently open streaming connection (HTTP
// stream.keep_open, gRPC keep_open, GraphQL subscription) across all
// enabled protocols.
func (s *Server) listStreams(w http.ResponseWriter, _ *http.Request) {
	out := []streamregistry.Info{}
	for _, name := range []string{"http", "grpc", "graphql"} {
		if p, ok := s.streamProtocolByName(name); ok {
			out = append(out, p.ListStreams()...)
		}
	}
	writeJSON(w, http.StatusOK, out)
}

// streamTargetRequest is the shared shape of POST /api/streams/push and
// POST /api/streams/close request bodies. A mock_id is the local mock's,
// or with "?pack=<host/namespace/name>" that pack's.
type streamTargetRequest struct {
	Protocol string `json:"protocol"` // "http", "grpc", or "graphql"
	ConnID   string `json:"conn_id"`  // targets one specific connection
	MockID   string `json:"mock_id"`  // targets every open connection for this mock
	Data     string `json:"data"`     // push only: the ad-hoc payload to deliver
	Error    string `json:"error"`    // close only: non-empty ends the connection as an error
}

func (s *Server) pushStream(w http.ResponseWriter, r *http.Request) {
	var body streamTargetRequest
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ConnID == "" && body.MockID == "" {
		writeError(w, http.StatusBadRequest, "conn_id or mock_id is required")
		return
	}
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	p, ok := s.streamProtocolByName(body.Protocol)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown or unavailable protocol %q (want http, grpc, or graphql)", body.Protocol))
		return
	}
	n, err := p.PushStream(body.ConnID, pack, body.MockID, body.Data)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"reached": n})
}

func (s *Server) closeStream(w http.ResponseWriter, r *http.Request) {
	var body streamTargetRequest
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if body.ConnID == "" && body.MockID == "" {
		writeError(w, http.StatusBadRequest, "conn_id or mock_id is required")
		return
	}
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	p, ok := s.streamProtocolByName(body.Protocol)
	if !ok {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("unknown or unavailable protocol %q (want http, grpc, or graphql)", body.Protocol))
		return
	}
	n, err := p.CloseStream(body.ConnID, pack, body.MockID, body.Error)
	if err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]int{"reached": n})
}

// stateStore returns the state store a request is about: the local config's
// by default — the only one before packs existed — or, with
// "?pack=<host/namespace/name>", that pack's own namespace, which shares
// nothing with the local state or another pack's (state.Store.Namespace).
// It answers 404 and returns ok=false for a pack this instance does not
// know, so that a mistyped name never creates a namespace.
func (s *Server) stateStore(w http.ResponseWriter, r *http.Request) (*state.Store, bool) {
	pack, ok := s.packParam(w, r)
	if !ok {
		return nil, false
	}
	return s.store.Namespace(pack), true
}

// listStateNamespaces names the pack namespaces of the state store: one per
// loaded pack, whether or not it holds any key yet.
func (s *Server) listStateNamespaces(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string][]string{"namespaces": s.knownPacks()})
}

func (s *Server) getState(w http.ResponseWriter, r *http.Request) {
	store, ok := s.stateStore(w, r)
	if !ok {
		return
	}
	writeJSON(w, http.StatusOK, store.All())
}

// setState writes the given key/value pairs. An optional "?ttl=<duration>"
// query param (e.g. "30s", "5m") applies the same expiry to every key set in
// this request; omitted or "0" means the keys never expire (the default,
// backward-compatible behaviour).
func (s *Server) setState(w http.ResponseWriter, r *http.Request) {
	store, ok := s.stateStore(w, r)
	if !ok {
		return
	}
	var body map[string]string
	if err := decodeBody(r, &body); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	var ttl time.Duration
	if ttlStr := r.URL.Query().Get("ttl"); ttlStr != "" {
		d, err := time.ParseDuration(ttlStr)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid ttl: "+err.Error())
			return
		}
		ttl = d
	}
	for k, v := range body {
		store.SetTTL(k, v, ttl)
	}
	writeJSON(w, http.StatusOK, store.All())
}

func (s *Server) deleteState(w http.ResponseWriter, r *http.Request) {
	store, ok := s.stateStore(w, r)
	if !ok {
		return
	}
	key := urlParam(r, "key")
	store.Delete(key)
	writeJSON(w, http.StatusOK, map[string]string{"deleted": key})
}

// resetStatePrefix clears only state keys starting with "?prefix=...", e.g.
// DELETE /api/state?prefix=login: — leaving all other keys untouched so
// unrelated mocks/scenarios sharing the same store aren't affected. With no
// prefix (or an empty one) it wipes the whole store it addresses: the local
// state, or with ?pack= that pack's. (POST /api/reset wipes all of them.)
func (s *Server) resetStatePrefix(w http.ResponseWriter, r *http.Request) {
	store, ok := s.stateStore(w, r)
	if !ok {
		return
	}
	prefix := r.URL.Query().Get("prefix")
	store.ResetPrefix(prefix)
	writeJSON(w, http.StatusOK, map[string]string{"reset_prefix": prefix})
}

// ---------------------------------------------------------------------------
// Logs
// ---------------------------------------------------------------------------

// loggedEntries is the request log, filtered with "?matched_id=" to the
// entries that matched the local mock with that id, or with "?pack=" as
// well that pack's mock with that id.
func (s *Server) loggedEntries(w http.ResponseWriter, r *http.Request) ([]logger.Entry, bool) {
	pack, ok := s.packParam(w, r)
	if !ok {
		return nil, false
	}
	entries := s.log.Entries()
	if id := r.URL.Query().Get("matched_id"); id != "" {
		filtered := entries[:0:0]
		for _, e := range entries {
			if e.Matched(pack, id) {
				filtered = append(filtered, e)
			}
		}
		entries = filtered
	}
	return entries, true
}

func (s *Server) getLogs(w http.ResponseWriter, r *http.Request) {
	if entries, ok := s.loggedEntries(w, r); ok {
		writeJSON(w, http.StatusOK, entries)
	}
}

func (s *Server) getLogsCount(w http.ResponseWriter, r *http.Request) {
	if entries, ok := s.loggedEntries(w, r); ok {
		writeJSON(w, http.StatusOK, map[string]int{"count": len(entries)})
	}
}

func (s *Server) clearLogs(w http.ResponseWriter, r *http.Request) {
	s.log.Clear()
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) streamLogs(w http.ResponseWriter, r *http.Request) {
	s.log.ServeSSE(w, r)
}

// ---------------------------------------------------------------------------
// Reset
// ---------------------------------------------------------------------------

func (s *Server) reset(w http.ResponseWriter, r *http.Request) {
	s.store.ResetAll()
	s.log.Clear()
	s.scenarios.ClearDirectFaults()
	engine.ResetSequences()
	s.scenarios.DeactivateAll()

	// Restore each protocol's mocks to those of the config being served:
	// the one Mockly started with, or the last one a --watch reload applied.
	s.currentMu.RLock()
	defer s.currentMu.RUnlock()
	cfg := s.current
	if s.http != nil {
		var mocks []config.HTTPMock
		if cfg.Protocols.HTTP != nil {
			mocks = cfg.Protocols.HTTP.Mocks
		}
		s.http.SetMocks(mocks) // SetMocks also resets call counts
	}
	if s.ws != nil {
		var mocks []config.WebSocketMock
		if cfg.Protocols.WebSocket != nil {
			mocks = cfg.Protocols.WebSocket.Mocks
		}
		s.ws.SetMocks(mocks)
	}
	if s.grpc != nil {
		var mocks []config.GRPCMock
		if cfg.Protocols.GRPC != nil {
			for _, svc := range cfg.Protocols.GRPC.Services {
				mocks = append(mocks, svc.Mocks...)
			}
		}
		s.grpc.SetMocks(mocks)
	}
	if s.graphql != nil {
		var mocks []config.GraphQLMock
		if cfg.Protocols.GraphQL != nil {
			mocks = cfg.Protocols.GraphQL.Mocks
		}
		s.graphql.SetMocks(mocks)
	}
	if s.tcp != nil {
		var mocks []config.TCPMock
		if cfg.Protocols.TCP != nil {
			mocks = cfg.Protocols.TCP.Mocks
		}
		s.tcp.SetMocks(mocks)
	}
	if s.redis != nil {
		var mocks []config.RedisMock
		if cfg.Protocols.Redis != nil {
			mocks = cfg.Protocols.Redis.Mocks
		}
		s.redis.SetMocks(mocks)
		s.redis.ResetData()
	}
	if s.smtp != nil {
		var rules []config.SMTPRule
		if cfg.Protocols.SMTP != nil {
			rules = cfg.Protocols.SMTP.Rules
		}
		s.smtp.SetRules(rules)
		s.smtp.GetInbox().Clear()
	}
	if s.mqtt != nil {
		var mocks []config.MQTTMock
		if cfg.Protocols.MQTT != nil {
			mocks = cfg.Protocols.MQTT.Mocks
		}
		s.mqtt.SetMocks(mocks)
		s.mqtt.GetMessageStore().Clear()
	}
	if s.nats != nil {
		var mocks []config.NATSMock
		if cfg.Protocols.NATS != nil {
			mocks = cfg.Protocols.NATS.Mocks
		}
		s.nats.SetMocks(mocks)
		s.nats.GetMessageStore().Clear()
	}
	if s.snmp != nil {
		var mocks []config.SNMPMock
		if cfg.Protocols.SNMP != nil {
			mocks = cfg.Protocols.SNMP.Mocks
		}
		s.snmp.SetMocks(mocks)
		var traps []config.SNMPTrap
		if cfg.Protocols.SNMP != nil {
			traps = cfg.Protocols.SNMP.Traps
		}
		s.snmp.SetTraps(traps)
	}
	if s.dns != nil {
		var mocks []config.DNSMock
		if cfg.Protocols.DNS != nil {
			mocks = cfg.Protocols.DNS.Mocks
		}
		s.dns.SetMocks(mocks)
	}
	if s.amqp != nil {
		var mocks []config.AMQPMock
		if cfg.Protocols.AMQP != nil {
			mocks = cfg.Protocols.AMQP.Mocks
		}
		s.amqp.SetMocks(mocks)
		s.amqp.GetMessageStore().Clear()
	}
	if s.kafka != nil {
		var mocks []config.KafkaMock
		if cfg.Protocols.Kafka != nil {
			mocks = cfg.Protocols.Kafka.Mocks
		}
		s.kafka.SetMocks(mocks)
		s.kafka.GetMessageStore().Clear()
	}
	if s.ldap != nil {
		var mocks []config.LDAPMock
		if cfg.Protocols.LDAP != nil {
			mocks = cfg.Protocols.LDAP.Mocks
		}
		s.ldap.SetMocks(mocks)
	}
	if s.imap != nil {
		var items []config.IMAPMailbox
		if cfg.Protocols.IMAP != nil {
			items = cfg.Protocols.IMAP.Mailboxes
		}
		s.imap.SetMailboxes(items)
	}
	if s.ftp != nil {
		var items []config.FTPFile
		if cfg.Protocols.FTP != nil {
			items = cfg.Protocols.FTP.Files
		}
		s.ftp.SetFiles(items)
	}
	if s.memcached != nil {
		var mocks []config.MemcachedMock
		if cfg.Protocols.Memcached != nil {
			mocks = cfg.Protocols.Memcached.Mocks
		}
		s.memcached.SetMocks(mocks)
	}
	if s.stomp != nil {
		var mocks []config.STOMPMock
		if cfg.Protocols.STOMP != nil {
			mocks = cfg.Protocols.STOMP.Mocks
		}
		s.stomp.SetMocks(mocks)
		s.stomp.GetMessageStore().Clear()
	}
	if s.coap != nil {
		var mocks []config.CoAPMock
		if cfg.Protocols.CoAP != nil {
			mocks = cfg.Protocols.CoAP.Mocks
		}
		s.coap.SetMocks(mocks)
	}
	if s.sip != nil {
		var mocks []config.SIPMock
		if cfg.Protocols.SIP != nil {
			mocks = cfg.Protocols.SIP.Mocks
		}
		s.sip.SetMocks(mocks)
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "reset"})
}

// ---------------------------------------------------------------------------
// Call verification
// ---------------------------------------------------------------------------

type callSummary struct {
	MockID string         `json:"mock_id"`
	Pack   string         `json:"pack,omitempty"`
	Count  int64          `json:"count"`
	Calls  []logger.Entry `json:"calls"`
}

// getHTTPCalls reports how often a mock was called, and the calls. The mock
// is the local one with that id, or with "?pack=<host/namespace/name>" that
// pack's: a pack's mock and a local one with the same id are told apart, in
// the count and in the calls listed.
func (s *Server) getHTTPCalls(w http.ResponseWriter, r *http.Request) {
	if s.http == nil {
		writeError(w, http.StatusServiceUnavailable, "http protocol not enabled")
		return
	}
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	mockID := urlParam(r, "mockId")
	entries := s.log.EntriesByMockID("http", pack, mockID)
	if entries == nil {
		entries = []logger.Entry{}
	}
	writeJSON(w, http.StatusOK, callSummary{
		MockID: mockID,
		Pack:   pack,
		Count:  s.http.CallCountOf(pack, mockID),
		Calls:  entries,
	})
}

func (s *Server) clearHTTPMockCalls(w http.ResponseWriter, r *http.Request) {
	if s.http == nil {
		writeError(w, http.StatusServiceUnavailable, "http protocol not enabled")
		return
	}
	// The local mock with that id, or with ?pack= that pack's: its calls
	// and its count, nobody else's.
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	mockID := urlParam(r, "mockId")
	s.log.ClearByMockID("http", pack, mockID)
	s.http.ResetCallCount(pack, mockID)
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

func (s *Server) clearAllHTTPCalls(w http.ResponseWriter, r *http.Request) {
	if s.http == nil {
		writeError(w, http.StatusServiceUnavailable, "http protocol not enabled")
		return
	}
	s.log.Clear()
	s.http.ResetCallCounts()
	writeJSON(w, http.StatusOK, map[string]string{"status": "cleared"})
}

// waitHTTPCalls blocks until a mock — the local one with that id, or with
// "?pack=" that pack's — has been called at least N times, or until the
// timeout expires.
//
//	POST /api/calls/http/{mockId}/wait[?pack=<host/namespace/name>]
//	Body: {"count": 3, "timeout": "5s"}
func (s *Server) waitHTTPCalls(w http.ResponseWriter, r *http.Request) {
	if s.http == nil {
		writeError(w, http.StatusServiceUnavailable, "http protocol not enabled")
		return
	}
	pack, ok := s.packParam(w, r)
	if !ok {
		return
	}
	mockID := urlParam(r, "mockId")

	var req struct {
		Count   int    `json:"count"`
		Timeout string `json:"timeout"`
	}
	req.Count = 1
	req.Timeout = "10s"
	_ = json.NewDecoder(r.Body).Decode(&req)

	timeout, err := time.ParseDuration(req.Timeout)
	if err != nil || timeout <= 0 {
		timeout = 10 * time.Second
	}

	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	entries, err := s.log.WaitFor(ctx, "http", pack, mockID, req.Count)
	if err != nil {
		body := map[string]interface{}{
			"error":   "timeout waiting for calls",
			"mock_id": mockID,
			"want":    req.Count,
			"got":     len(entries),
		}
		if pack != "" {
			body["pack"] = pack
		}
		writeJSON(w, http.StatusRequestTimeout, body)
		return
	}
	if entries == nil {
		entries = []logger.Entry{}
	}
	writeJSON(w, http.StatusOK, callSummary{
		MockID: mockID,
		Pack:   pack,
		Count:  int64(len(entries)),
		Calls:  entries,
	})
}

// ---------------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	// An empty list is [], not null: a nil slice (no mocks, no messages)
	// would otherwise encode as null.
	if rv := reflect.ValueOf(v); rv.Kind() == reflect.Slice && rv.IsNil() {
		v = []struct{}{}
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func decodeBody(r *http.Request, v interface{}) error {
	ct := r.Header.Get("Content-Type")
	if strings.Contains(ct, "application/json") || ct == "" {
		return json.NewDecoder(r.Body).Decode(v)
	}
	return fmt.Errorf("unsupported content-type: %s", ct)
}

// spaHandler serves static files and falls back to index.html for unknown paths
// (and for directories, which it does not list) so that React Router's
// client-side routing works on direct URL loads.
func spaHandler(files http.FileSystem) http.Handler {
	fs := http.FileServer(files)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && !isServableFile(files, r.URL.Path) {
			// Not a file → serve index.html so the SPA can handle routing
			r2 := *r
			urlCopy := *r.URL
			r2.URL = &urlCopy
			r2.URL.Path = "/"
			fs.ServeHTTP(w, &r2)
			return
		}
		fs.ServeHTTP(w, r)
	})
}

// isServableFile reports whether name is a regular file of files.
func isServableFile(files http.FileSystem, name string) bool {
	f, err := files.Open(name)
	if err != nil {
		return false
	}
	defer f.Close() //nolint:errcheck // read-only
	fi, err := f.Stat()
	return err == nil && !fi.IsDir()
}

// urlParam is chi.URLParam, decoded. chi matches routes on the escaped path
// when the request has one that differs from the decoded path, which is the
// case for an id containing an encoded "/" ("a%2Fb"): the parameter then
// comes out still escaped. Unescaping it in that case only (and not when
// chi matched the already decoded path) lets clients address any id with
// encodeURIComponent, without decoding a literal "%" twice.
func urlParam(r *http.Request, name string) string {
	v := chi.URLParam(r, name)
	if r.URL.RawPath == "" {
		return v
	}
	if u, err := url.PathUnescape(v); err == nil {
		return u
	}
	return v
}
