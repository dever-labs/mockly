package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/spf13/cobra"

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

// maxAPIResponse caps how much of a management API answer the runtime
// commands read (a mock list or request log can be large, but not this
// large). A variable so a test can lower it.
var maxAPIResponse = 64 << 20

// apiInsecure is --insecure on the runtime commands: skip verifying the
// certificate of a management API served over TLS.
var apiInsecure bool

const insecureFlagHelp = "When mockly.api.tls is enabled, don't verify the API's certificate (needed for a self-signed certificate that is not written to mockly.api.tls.cert_file)"

// addInsecureFlag adds --insecure to a runtime command (and, for a command
// group, its subcommands).
func addInsecureFlag(cmd *cobra.Command) *cobra.Command {
	cmd.PersistentFlags().BoolVar(&apiInsecure, "insecure", false, insecureFlagHelp)
	return cmd
}

// mgmtAPI is the management API of a running Mockly instance, as the
// runtime commands (list, add, delete, status, reset, fault, scenario,
// apply) reach it: on localhost at mockly.api.port, over https when
// mockly.api.tls is enabled.
type mgmtAPI struct {
	base   string // "http://localhost:9091", no trailing slash
	client *http.Client
}

// loadMgmtAPI loads the config at cfgFile and returns its management API.
func loadMgmtAPI() (*mgmtAPI, error) {
	cfg, err := config.Load(cfgFile)
	if err != nil {
		return nil, err
	}
	return newMgmtAPI(cfg)
}

// newMgmtAPI returns the management API cfg configures. With API TLS on,
// the certificate is verified against the system roots plus
// mockly.api.tls.cert_file when that file exists (the certificate Mockly
// serves, self-signed or not), unless --insecure is given.
func newMgmtAPI(cfg *config.Config) (*mgmtAPI, error) {
	api := cfg.Mockly.API
	tlsCfg := api.TLS
	if tlsCfg == nil || !tlsCfg.Enabled {
		return &mgmtAPI{base: fmt.Sprintf("http://localhost:%d", api.Port), client: http.DefaultClient}, nil
	}
	clientTLS := &tls.Config{MinVersion: tls.VersionTLS12}
	switch {
	case apiInsecure:
		clientTLS.InsecureSkipVerify = true // #nosec G402 -- the operator asked for it with --insecure
	case tlsCfg.CertFile != "":
		pemData, err := os.ReadFile(tlsCfg.CertFile) // #nosec G304 -- the operator's own config names it
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				return nil, fmt.Errorf("reading mockly.api.tls.cert_file: %w", err)
			}
			// Not written yet (Mockly writes a generated certificate there
			// on its first start): only the system roots can verify.
			break
		}
		roots, err := x509.SystemCertPool()
		if err != nil || roots == nil {
			roots = x509.NewCertPool()
		}
		if !roots.AppendCertsFromPEM(pemData) {
			return nil, fmt.Errorf("mockly.api.tls.cert_file %q holds no PEM certificate", tlsCfg.CertFile)
		}
		clientTLS.RootCAs = roots
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.TLSClientConfig = clientTLS
	return &mgmtAPI{
		base:   fmt.Sprintf("https://localhost:%d", api.Port),
		client: &http.Client{Transport: transport},
	}, nil
}

// do sends a request with body (JSON-encoded, when not nil) to path and
// returns the answer whatever its status; the caller closes its body.
func (a *mgmtAPI) do(method, path string, body any) (*http.Response, error) {
	var r io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		r = bytes.NewReader(data)
	}
	req, err := http.NewRequest(method, a.base+path, r)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := a.client.Do(req)
	if err != nil {
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return nil, fmt.Errorf("could not verify the Mockly API's TLS certificate (set mockly.api.tls.cert_file so the CLI can trust it, or pass --insecure): %w", err)
		}
		return nil, fmt.Errorf("could not reach Mockly API (is it running?): %w", err)
	}
	return resp, nil
}

// call is do for an answer that must be 2xx: it returns the answer's body,
// or an "API error <status>: <body>" error for any other status.
func (a *mgmtAPI) call(method, path string, body any) ([]byte, error) {
	resp, err := a.do(method, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck
	data, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxAPIResponse)+1))
	if err != nil {
		return nil, fmt.Errorf("reading the Mockly API's answer: %w", err)
	}
	if len(data) > maxAPIResponse {
		return nil, fmt.Errorf("the Mockly API's answer is larger than %d MiB", maxAPIResponse>>20)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, apiStatusError(resp.StatusCode, data)
	}
	return data, nil
}

// apiStatusError is the error for a non-2xx answer of the management API.
func apiStatusError(status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		return fmt.Errorf("API error %d", status)
	}
	return fmt.Errorf("API error %d: %s", status, msg)
}

// postJSON POSTs v to path and fails on a non-2xx answer.
func (a *mgmtAPI) postJSON(path string, v any) error {
	_, err := a.call(http.MethodPost, path, v)
	return err
}

// printCall prints the body of a 2xx answer to method path.
func (a *mgmtAPI) printCall(method, path string) error {
	data, err := a.call(method, path, nil)
	if err != nil {
		return err
	}
	fmt.Println(string(data))
	return nil
}

// warnDeprecatedUIPort warns when cfg sets mockly.ui.port, which is ignored:
// the web UI is served on the management API port.
func warnDeprecatedUIPort(w io.Writer, cfg *config.Config) {
	if cfg.Mockly.UI.Port != 0 {
		_, _ = fmt.Fprintf(w, "warn: mockly.ui.port (%d) is deprecated and ignored: the web UI is served on the management API port (mockly.api.port, %d)\n", cfg.Mockly.UI.Port, cfg.Mockly.API.Port)
	}
}
