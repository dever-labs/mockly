// Package wsserver implements the WebSocket mock server.
package wsserver

import (
	"context"
	"encoding/base64"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
	"github.com/dever-labs/mockly/internal/tlsutil"
)

var upgrader = websocket.Upgrader{
	CheckOrigin: func(r *http.Request) bool { return true },
}

// Server is the WebSocket mock server.
type Server struct {
	cfg       *config.WebSocketConfig
	store     *state.Store
	scenarios *scenarios.Store
	log       *logger.Logger

	mu    sync.RWMutex
	mocks []config.WebSocketMock
	srv   *http.Server
	// router routes a request path to its mock. It is rebuilt from the mock
	// list whenever that changes, so that what is routed is always exactly
	// the current list: every mock under its own path pattern.
	router atomic.Pointer[http.Handler]
}

// New creates a Server.
func New(cfg *config.WebSocketConfig, store *state.Store, sc *scenarios.Store, log *logger.Logger) *Server {
	s := &Server{
		cfg:       cfg,
		store:     store,
		scenarios: sc,
		log:       log,
		mocks:     append([]config.WebSocketMock(nil), cfg.Mocks...),
	}
	s.route(s.mocks)
	return s
}

// SetMocks replaces the current mock list.
func (s *Server) SetMocks(mocks []config.WebSocketMock) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mocks = append([]config.WebSocketMock(nil), mocks...)
	s.route(s.mocks)
}

// route builds the router for mocks and puts it in service. A mock whose
// path is not a valid routing pattern — config.Validate rejects those, so
// only one set at runtime can be — is left out and logged, rather than
// taking the server down.
//
// Mocks that share a path are routed together: a connection to that path
// is served by the first of them, in list order, whose state condition
// holds when the client connects (see serveGroup).
func (s *Server) route(mocks []config.WebSocketMock) {
	var paths []string
	var groups [][]config.WebSocketMock
	byPath := map[string]int{}
	for _, m := range mocks {
		g, ok := byPath[m.Path]
		if !ok {
			g = len(paths)
			byPath[m.Path] = g
			paths = append(paths, m.Path)
			groups = append(groups, nil)
		}
		groups[g] = append(groups[g], m)
	}
	router, bad := config.NewWebSocketRouter(paths, func(i int) http.HandlerFunc {
		group := groups[i]
		return func(w http.ResponseWriter, r *http.Request) { s.serveGroup(w, r, group) }
	})
	for i, err := range bad {
		for _, m := range groups[i] {
			fmt.Fprintf(os.Stderr, "warn: websocket mock %q is not served: %v\n", m.ID, err)
		}
	}
	var h http.Handler = router
	s.router.Store(&h)
}

// serveGroup serves a connection with the first mock of group whose state
// condition holds, or answers 404 (refusing the upgrade) when none does.
func (s *Server) serveGroup(w http.ResponseWriter, r *http.Request, group []config.WebSocketMock) {
	for i := range group {
		if engine.MatchState(group[i].State, s.store, group[i].Source) {
			s.handleConn(w, r, &group[i])
			return
		}
	}
	http.NotFound(w, r)
}

// GetMocks returns the current mock list.
func (s *Server) GetMocks() []config.WebSocketMock {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]config.WebSocketMock(nil), s.mocks...)
}

// Start begins listening. It blocks until ctx is cancelled.
func (s *Server) Start(ctx context.Context) error {
	r := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		(*s.router.Load()).ServeHTTP(w, req)
	})

	addr := fmt.Sprintf(":%d", s.cfg.Port)
	s.srv = &http.Server{Addr: addr, Handler: r, ReadHeaderTimeout: 5 * time.Second}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("ws server listen %s: %w", addr, err)
	}
	ln, err = tlsutil.WrapListener(ln, s.cfg.TLS)
	if err != nil {
		return fmt.Errorf("ws server tls: %w", err)
	}

	errCh := make(chan error, 1)
	go func() { errCh <- s.srv.Serve(ln) }()

	select {
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		return s.srv.Shutdown(shutCtx)
	case err := <-errCh:
		return err
	}
}

func (s *Server) handleConn(w http.ResponseWriter, r *http.Request, mock *config.WebSocketMock) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck
	start := time.Now()

	if mock.OnConnect != nil {
		if mock.OnConnect.Delay.Duration > 0 {
			time.Sleep(mock.OnConnect.Delay.Duration)
		}
		if mock.OnConnect.SendBinary != "" {
			if data, err := base64.StdEncoding.DecodeString(mock.OnConnect.SendBinary); err == nil {
				_ = conn.WriteMessage(websocket.BinaryMessage, data)
			}
		} else if mock.OnConnect.Send != "" {
			connCtx := engine.RequestContext{Path: r.URL.Path, Namespace: mock.Source}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(engine.Render(mock.OnConnect.Send, connCtx)))
		}
	}

	s.log.Log(logger.Entry{
		Protocol:      "websocket",
		Path:          r.URL.Path,
		Duration:      time.Since(start).Milliseconds(),
		MatchedID:     mock.ID,
		MatchedSource: mock.Source,
	})

	for {
		frameType, msg, err := conn.ReadMessage()
		if err != nil {
			break
		}

		isBinary := frameType == websocket.BinaryMessage
		text := string(msg)

		fault := s.scenarios.EffectiveWebSocketFault()
		if fault != nil && fault.Delay.Duration > 0 {
			time.Sleep(fault.Delay.Duration)
		}

		rule, ok := engine.WSMatchFrame(mock.OnMessage, isBinary, msg)
		if !ok {
			continue
		}

		if fault != nil && s.scenarios.RollFault(fault.ErrorRate) {
			msg := fault.Message
			if msg == "" {
				msg = "fault injected"
			}
			closeCode := fault.CloseCode
			if closeCode == 0 {
				closeCode = websocket.CloseInternalServerErr
			}
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(closeCode, msg), time.Now().Add(time.Second))
			return
		}

		if rule.Delay.Duration > 0 {
			time.Sleep(rule.Delay.Duration)
		}

		if rule.Close {
			_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
			break
		}

		if rule.RespondBinary != "" {
			if data, derr := base64.StdEncoding.DecodeString(rule.RespondBinary); derr == nil {
				_ = conn.WriteMessage(websocket.BinaryMessage, data)
			}
		} else if rule.Respond != "" {
			msgCtx := engine.RequestContext{Path: r.URL.Path, Body: text, Namespace: mock.Source}
			_ = conn.WriteMessage(websocket.TextMessage, []byte(engine.Render(rule.Respond, msgCtx)))
		}

		s.log.Log(logger.Entry{
			Protocol:      "websocket",
			Path:          r.URL.Path,
			Method:        "MESSAGE",
			Body:          text,
			Duration:      time.Since(start).Milliseconds(),
			MatchedID:     mock.ID,
			MatchedSource: mock.Source,
		})
	}
}

// StatusInfo returns JSON-serialisable info about this server.
func (s *Server) StatusInfo() map[string]interface{} {
	s.mu.RLock()
	n := len(s.mocks)
	s.mu.RUnlock()
	tlsEnabled := s.cfg.TLS != nil && s.cfg.TLS.Enabled
	return map[string]interface{}{
		"protocol": "websocket",
		"enabled":  s.cfg.Enabled,
		"port":     s.cfg.Port,
		"tls":      tlsEnabled,
		"mocks":    n,
	}
}
