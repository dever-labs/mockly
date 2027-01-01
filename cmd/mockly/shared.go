package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/configgen"
)

// loadResolvedConfig loads the config at path and resolves any inline
// schema reference it declares (HTTPConfig.OpenAPI, an AsyncAPI field, or a
// GRPCService.Proto) into mocks, printing any generator warning to stderr —
// and a warning for every key of the config files that Mockly ignores.
// This is the shared entry point for every command that actually needs the
// final, effective mock set (start, apply, config validate) — commands that
// only read e.g. the management API port don't need it.
func loadResolvedConfig(path string) (*config.Config, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	keys := cfg.UnknownKeys()
	ids, msgs := make([]string, len(keys)), make([]string, len(keys))
	for i, k := range keys {
		ids[i], msgs[i] = k.File+"\x00"+k.Path, k.String()
	}
	unknownKeyWarnings.print(ids, msgs)
	// Inline schema refs (openapi/asyncapi/proto) are relative to the
	// directory holding mockly.yaml: for a file path that's its parent
	// directory, but for directory-mode (path names the directory itself,
	// e.g. "--config configs/") it's path itself, not its parent.
	baseDir := filepath.Dir(path)
	if info, statErr := os.Stat(path); statErr == nil && info.IsDir() {
		baseDir = path
	}
	warnings, err := configgen.Resolve(cfg, baseDir)
	for _, w := range warnings {
		fmt.Fprintln(os.Stderr, "warn:", w)
	}
	if err != nil {
		return nil, err
	}
	return cfg, nil
}

// warnPrinter prints warnings about a loaded config to stderr, except those
// it printed for the previous load: a `start --watch` reload repeats only
// what is new since the last one, not every warning on every save.
type warnPrinter struct {
	mu   sync.Mutex
	last map[string]bool
}

var (
	unknownKeyWarnings warnPrinter
	scenarioWarnings   warnPrinter
)

// print prints msgs[i] unless ids[i] was printed for the previous load.
func (w *warnPrinter) print(ids, msgs []string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	now := make(map[string]bool, len(ids))
	for i, id := range ids {
		if !w.last[id] {
			fmt.Fprintln(os.Stderr, "warn:", msgs[i])
		}
		now[id] = true
	}
	w.last = now
}

// printConfigWarnings prints config.Warnings for the effective config.
func printConfigWarnings(cfg *config.Config) {
	msgs := config.Warnings(cfg)
	scenarioWarnings.print(msgs, msgs)
}

func postJSON(url string, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	resp, err := http.Post(url, "application/json", strings.NewReader(string(data))) // #nosec G107 -- URL from trusted config
	if err != nil {
		return err
	}
	defer resp.Body.Close() //nolint:errcheck
	if resp.StatusCode >= 400 {
		body, _ := io.ReadAll(resp.Body)
		msg := strings.TrimSpace(string(body))
		if msg == "" {
			return fmt.Errorf("API error %d", resp.StatusCode)
		}
		return fmt.Errorf("API error %d: %s", resp.StatusCode, msg)
	}
	return nil
}

func printResponse(resp *http.Response) {
	buf := make([]byte, 1<<20)
	n, _ := resp.Body.Read(buf)
	fmt.Println(string(buf[:n]))
}
