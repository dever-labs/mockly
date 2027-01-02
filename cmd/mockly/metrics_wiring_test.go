package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/dever-labs/mockly/internal/api"
	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/protocols/httpserver"
	"github.com/dever-labs/mockly/internal/scenarios"
	"github.com/dever-labs/mockly/internal/state"
)

// TestWireMetrics_EndToEnd: with api.metrics.enabled, /metrics counts the
// real HTTP server's requests (matched and unmatched), times them in
// seconds and reports its mock count, as `mockly start` wires it.
func TestWireMetrics_EndToEnd(t *testing.T) {
	ports := e2ePorts(t, 2)
	cfg := &config.Config{}
	cfg.Mockly.API.Port = ports[0]
	cfg.Mockly.API.Metrics = &config.MetricsConfig{Enabled: true}
	cfg.Protocols.HTTP = &config.HTTPConfig{Enabled: true, Port: ports[1], Mocks: []config.HTTPMock{
		{ID: "slow", Request: config.HTTPRequest{Method: "GET", Path: "/slow"},
			Response: config.HTTPResponse{Status: 201, Delay: config.Duration{Duration: 50 * time.Millisecond}}},
		{ID: "other", Request: config.HTTPRequest{Method: "GET", Path: "/other"}, Response: config.HTTPResponse{Status: 200}},
	}}

	store, sc, log := state.New(), scenarios.New(nil), logger.New(100)
	httpSrv := httpserver.New(cfg.Protocols.HTTP, store, sc, log, nil)
	apiSrv := api.New(cfg, store, sc, log, nil, httpSrv,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	wireMetrics(ctx, cfg, apiSrv, log, httpSrv)
	errCh := make(chan error, 2)
	go func() { errCh <- httpSrv.Start(ctx) }()
	go func() { errCh <- apiSrv.Start(ctx) }()
	waitForPort(t, errCh, ports[0])
	waitForPort(t, errCh, ports[1])

	if status, _ := httpDo(t, ports[1], "GET", "/slow"); status != 201 {
		t.Fatalf("GET /slow: %d", status)
	}
	if status, _ := httpDo(t, ports[1], "POST", "/nowhere"); status != 404 {
		t.Fatalf("POST /nowhere: %d", status)
	}

	// The log subscription observes asynchronously: scrape until both
	// requests are in.
	var text string
	deadline := time.Now().Add(5 * time.Second)
	for {
		text = scrape(t, ports[0])
		if strings.Contains(text, `mockly_http_requests_total{method="GET",mock_id="slow",status="201"} 1`) &&
			strings.Contains(text, `mockly_http_requests_total{method="POST",mock_id="unmatched",status="404"} 1`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("requests not counted in /metrics:\n%s", text)
		}
		time.Sleep(10 * time.Millisecond)
	}

	// One sample of the delayed mock, in seconds: 0.05s or a little more,
	// not 50 (milliseconds unconverted) nor 0.
	m := regexp.MustCompile(`(?m)^mockly_http_request_duration_seconds_sum\{mock_id="slow"\} (\S+)$`).FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no duration sum for slow:\n%s", text)
	}
	if sum, err := strconv.ParseFloat(m[1], 64); err != nil || sum < 0.04 || sum > 5 {
		t.Errorf("duration sum for slow %q, want about 0.05 (seconds)", m[1])
	}
	if !strings.Contains(text, `mockly_http_request_duration_seconds_count{mock_id="slow"} 1`) {
		t.Errorf("want one duration sample for slow:\n%s", text)
	}
	if !regexp.MustCompile(`(?m)^mockly_active_mocks 2$`).MatchString(text) {
		t.Errorf("want mockly_active_mocks 2:\n%s", text)
	}

	// The gauge follows the server's mocks.
	httpSrv.SetMocks(cfg.Protocols.HTTP.Mocks[:1])
	if text := scrape(t, ports[0]); !regexp.MustCompile(`(?m)^mockly_active_mocks 1$`).MatchString(text) {
		t.Errorf("after removing a mock, want mockly_active_mocks 1:\n%s", text)
	}
}

// Without api.metrics.enabled there is no /metrics and no subscription.
func TestWireMetrics_Disabled(t *testing.T) {
	cfg := &config.Config{}
	log := logger.New(10)
	apiSrv := api.New(cfg, state.New(), scenarios.New(nil), log, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil,
		nil, nil, nil, nil, nil, nil, nil, nil, nil, nil)
	wireMetrics(context.Background(), cfg, apiSrv, log, nil)
	if n := log.SubscriberCount(); n != 0 {
		t.Errorf("%d log subscribers, want 0", n)
	}
}

func scrape(t *testing.T, port int) string {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/metrics", port))
	if err != nil {
		t.Fatalf("GET /metrics: %v", err)
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode != 200 {
		t.Fatalf("GET /metrics: %d", resp.StatusCode)
	}
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
