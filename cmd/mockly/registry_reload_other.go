//go:build !unix

package main

import "github.com/dever-labs/mockly/internal/registry"

// reloadOnSignal does nothing where there is no SIGHUP (Windows): tokens are
// still reloaded when the config file or tokens_file changes.
func reloadOnSignal(*registry.Server) (stop func()) { return func() {} }
