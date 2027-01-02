// Command fake-mockly is a stand-in for the mockly binary in the SDK drivers'
// unit tests, shared by every SDK (it replaces the per-SDK fake_mockly.py and
// fake_mockly.php scripts, which had drifted apart, and, being a native
// executable, runs on Windows too, where a #! script cannot be started).
//
// A test copies the built executable into a temporary directory of its own
// and drives it with files beside it:
//
//   - record.json (written): how it was started: its arguments, the config,
//     the mockly.lock it found next to the config (lock_before, null if none)
//     and its MOCKLY_REGISTRY_TOKEN_* variables (token_env).
//   - write-lock: its content is written to mockly.lock next to the config,
//     as `mockly start` does when it resolves packs.
//   - attempts (appended): every start appends its API port.
//   - port-conflicts: holding N, the first N starts fail the way mockly does
//     when a port it was given is taken.
//   - fail: every start fails with this file's content on stderr.
//   - hang: it never serves (exercises the startup timeout).
//   - log-requests: every request first logs over 128 KiB to stderr, as
//     mockly logs request-time errors there (more than a pipe holds, so a
//     driver that never reads the pipe hangs the request), and is answered
//     500 if that write fails (where mockly would die of SIGPIPE).
//
// Otherwise it answers every request on the API port with 200 and "[]" until
// it is killed. The API port is --api-port, or the first "port:" under "api:"
// in the config.
//
// Build it with `go build` in this directory (any Go from 1.21); the SDK test
// suites do that themselves, or use MOCKLY_FAKE_BINARY when it is set.
package main

import (
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"
)

func main() {
	exe, err := os.Executable()
	if err != nil {
		fatal(err)
	}
	here := filepath.Dir(exe)
	at := func(name string) string { return filepath.Join(here, name) }
	exists := func(name string) bool { _, err := os.Stat(at(name)); return err == nil }

	args := os.Args[1:]
	var config, apiPort string
	for i, a := range args {
		switch {
		case (a == "--config" || a == "-c") && i+1 < len(args):
			config = args[i+1]
		case strings.HasPrefix(a, "--config="):
			config = strings.TrimPrefix(a, "--config=")
		case a == "--api-port" && i+1 < len(args):
			apiPort = args[i+1]
		case strings.HasPrefix(a, "--api-port="):
			apiPort = strings.TrimPrefix(a, "--api-port=")
		}
	}
	if config == "" {
		fatal(fmt.Errorf("no --config"))
	}
	configText, err := os.ReadFile(config)
	if err != nil {
		fatal(err)
	}
	if apiPort == "" {
		apiPort = portUnderAPI(string(configText))
	}
	if _, err := strconv.Atoi(apiPort); err != nil {
		fatal(fmt.Errorf("no API port (--api-port or api: port: in the config)"))
	}

	lock := filepath.Join(filepath.Dir(config), "mockly.lock")
	var lockBefore *string
	if b, err := os.ReadFile(lock); err == nil {
		s := string(b)
		lockBefore = &s
	}
	tokens := map[string]string{}
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "MOCKLY_REGISTRY_TOKEN_") {
			tokens[k] = v
		}
	}
	// Written the way Python's json.dump writes it (", " and ": " between
	// items, non-ASCII as \u escapes), which the SDK tests match against.
	var rec strings.Builder
	rec.WriteString(`{"args": [`)
	for i, a := range args {
		if i > 0 {
			rec.WriteString(", ")
		}
		rec.WriteString(pyString(a))
	}
	rec.WriteString(`], "config": ` + pyString(string(configText)) + `, "lock_before": `)
	if lockBefore == nil {
		rec.WriteString("null")
	} else {
		rec.WriteString(pyString(*lockBefore))
	}
	rec.WriteString(`, "token_env": {`)
	keys := make([]string, 0, len(tokens))
	for k := range tokens {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for i, k := range keys {
		if i > 0 {
			rec.WriteString(", ")
		}
		rec.WriteString(pyString(k) + ": " + pyString(tokens[k]))
	}
	rec.WriteString("}}")
	record := []byte(rec.String())
	if err := os.WriteFile(at("record.json"), record, 0o644); err != nil {
		fatal(err)
	}

	if b, err := os.ReadFile(at("write-lock")); err == nil {
		if err := os.WriteFile(lock, b, 0o644); err != nil {
			fatal(err)
		}
	}

	previous := 0
	if b, err := os.ReadFile(at("attempts")); err == nil {
		previous = len(strings.Fields(string(b)))
	}
	f, err := os.OpenFile(at("attempts"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		fatal(err)
	}
	if _, err := f.WriteString(apiPort + "\n"); err != nil {
		fatal(err)
	}
	if err := f.Close(); err != nil {
		fatal(err)
	}
	if b, err := os.ReadFile(at("port-conflicts")); err == nil {
		if n, _ := strconv.Atoi(strings.TrimSpace(string(b))); previous < n {
			fmt.Fprintf(os.Stderr, "Error: http mock server listen :%s (listener default): listen tcp :%s: bind: address already in use\n", apiPort, apiPort)
			os.Exit(1)
		}
	}

	if b, err := os.ReadFile(at("fail")); err == nil {
		fmt.Fprintf(os.Stderr, "%s\n", b)
		os.Exit(1)
	}
	if exists("hang") {
		time.Sleep(60 * time.Second) // never ready: exercises the startup timeout
	}

	// A write to a closed stderr fails with EPIPE instead of killing the
	// process, so log-requests can answer 500.
	signal.Ignore(syscall.SIGPIPE)
	logRequests := exists("log-requests")
	noise := []byte(strings.Repeat("warn: a request-time error\n", 5000))
	ln, err := net.Listen("tcp", "127.0.0.1:"+apiPort)
	if err != nil {
		fatal(err)
	}
	fatal(http.Serve(ln, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		status := http.StatusOK
		if logRequests {
			if _, err := os.Stderr.Write(noise); err != nil {
				status = http.StatusInternalServerError
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte("[]"))
	})))
}

// portUnderAPI returns the first "port:" value after an "api:" line.
func portUnderAPI(config string) string {
	lines := strings.Split(config, "\n")
	for i, line := range lines {
		if strings.TrimSpace(line) != "api:" {
			continue
		}
		for _, next := range lines[i+1:] {
			if v, ok := strings.CutPrefix(strings.TrimSpace(next), "port:"); ok {
				return strings.TrimSpace(v)
			}
		}
		break
	}
	return ""
}

// pyString is s as a JSON string the way Python's json.dumps writes it.
func pyString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || r > 0x7e:
			for _, u := range utf16.Encode([]rune{r}) {
				fmt.Fprintf(&b, `\u%04x`, u)
			}
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "fake-mockly:", err)
	os.Exit(1)
}
