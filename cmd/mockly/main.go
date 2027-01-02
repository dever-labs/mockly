// Package main is the mockly CLI entrypoint. Each command group lives in
// its own file in this package (start.go, apply.go, config.go, generate.go,
// mocks.go, preset.go, scenario.go, fault.go); shared.go holds small helpers
// used across more than one of them.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/internal/pack"
)

var (
	cfgFile string
	uiPort  int
	apiPort int
)

func main() {
	os.Exit(run(os.Args[1:], os.Stderr))
}

// usageError marks an error as a mistake in how a command was invoked (a bad
// flag, the wrong number of arguments), which is the one kind of failure the
// command's usage text helps with.
type usageError struct {
	cmd *cobra.Command
	err error
}

func (e *usageError) Error() string { return e.err.Error() }
func (e *usageError) Unwrap() error { return e.err }

// asUsageError marks err as a mistake in how cmd was invoked. It is for the
// mistakes a command only finds in its RunE — flags that must (or must not)
// be given together, a flag or argument value our own code rejects — which
// cobra's flag and argument checks never see.
func asUsageError(cmd *cobra.Command, err error) error {
	return &usageError{cmd: cmd, err: err}
}

// usageErrorf is asUsageError(cmd, fmt.Errorf(format, a...)).
func usageErrorf(cmd *cobra.Command, format string, a ...any) error {
	return asUsageError(cmd, fmt.Errorf(format, a...))
}

// run executes the CLI and returns its exit code. A failing command prints
// its error exactly once, as "Error: ...", to stderr; the usage text follows
// only for a usageError, and a pointer at --help for a command that does not
// exist (there is no command whose usage to print). (Cobra's own printing — the error, then the full
// usage, for every failure — is switched off: it buried the message of an
// ordinary failure, such as a pack conflict, under a screen of flags, and
// main then printed the error a second time.)
func run(args []string, stderr io.Writer) int {
	root := newRootCmd()
	root.SetArgs(args)
	root.SetErr(stderr)
	err := root.Execute()
	if err == nil {
		return 0
	}
	_, _ = fmt.Fprintln(stderr, "Error:", err)
	var usage *usageError
	if errors.As(err, &usage) {
		_, _ = fmt.Fprintf(stderr, "\n%s", usage.cmd.UsageString())
	} else if _, _, findErr := root.Find(args); findErr != nil {
		// No command was run: args name one that does not exist.
		_, _ = fmt.Fprintf(stderr, "Run '%s --help' for usage.\n", root.CommandPath())
	}
	var coded *exitCodeError
	if errors.As(err, &coded) {
		return coded.code
	}
	return 1
}

// exitCodeError is a failure that exits with a particular code instead of 1,
// for commands whose callers tell kinds of failure apart by it.
type exitCodeError struct {
	code int
	err  error
}

func (e *exitCodeError) Error() string { return e.err.Error() }
func (e *exitCodeError) Unwrap() error { return e.err }

func newRootCmd() *cobra.Command {
	root := &cobra.Command{
		Use:   "mockly",
		Short: "Mockly — cross-platform multi-protocol mock server",
		Long: `Mockly is a fast, cross-platform mock server that supports HTTP,
WebSocket, gRPC, GraphQL, TCP, Redis, SMTP, MQTT, NATS, SNMP, DNS, AMQP, Kafka,
LDAP, IMAP, FTP, Memcached, STOMP, CoAP, and SIP protocols in a single
binary with a built-in web UI and REST management API.`,
		// `mockly --version` (see pack.BuildVersion).
		Version: pack.BuildVersion(),
		// Errors and usage are printed by run, once.
		SilenceErrors: true,
		SilenceUsage:  true,
	}

	root.PersistentFlags().StringVarP(&cfgFile, "config", "c", "mockly.yaml", "Config file path, or a directory containing a mockly.yaml plus additional *.yaml mock files")

	root.AddCommand(
		startCmd(),
		applyCmd(),
		configCmd(),
		generateCmd(),
		listCmd(),
		addCmd(),
		deleteCmd(),
		statusCmd(),
		resetCmd(),
		presetCmd(),
		scenarioCmd(),
		faultCmd(),
		packCmd(),
		newCmd(),
		fetchCmd(),
		updateCmd(),
		cacheCmd(),
		searchCmd(),
		infoCmd(),
		publishCmd(),
		yankCmd(),
		deprecateCmd(),
		authCmd(),
		registryCmd(),
	)

	// Flag and argument mistakes become usageErrors, for every command.
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return &usageError{cmd: cmd, err: err}
	})
	markArgErrors(root)
	return root
}

// markArgErrors wraps the argument validator of cmd and all its subcommands
// so that what it rejects is reported as a usageError.
func markArgErrors(cmd *cobra.Command) {
	if validate := cmd.Args; validate != nil {
		cmd.Args = func(c *cobra.Command, args []string) error {
			if err := validate(c, args); err != nil {
				return &usageError{cmd: c, err: err}
			}
			return nil
		}
	}
	for _, sub := range cmd.Commands() {
		markArgErrors(sub)
	}
}
