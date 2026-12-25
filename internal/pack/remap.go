package pack

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/dever-labs/mockly/internal/config"
)

// prefixedProtocols are the protocols a pack's path_prefix applies to.
var prefixedProtocols = map[string]bool{"http": true, "websocket": true, "coap": true, "graphql": true}

// maxPort is the highest TCP/UDP port.
const maxPort = 65535

// applyRemaps shifts every port a pack binds by its port_offset and confines
// every path it serves to its path_prefix.
//
// Nothing a pack wrote is rewritten to apply the prefix. HTTP and CoAP mocks
// get it recorded next to their path (HTTPRequest.PathPrefix), and the
// request matcher strips it before matching the pack's own pattern — literal,
// wildcard, match-all or regex alike (engine.MatchRequestPath) — so no
// pattern can match outside the prefix, sibling prefixes included ("/pay"
// never answers "/payments"). A WebSocket mock's path is a routing pattern
// that only ever matches whole segments from the start, so there the prefix
// (literal segments, see config.CheckPathPrefix) is simply put in front. The
// GraphQL endpoint path gets it in front too; whether that is acceptable is
// for the merge to decide (one endpoint path per port).
//
// A pack that also serves a protocol without paths (gRPC, Redis, MQTT, ...)
// can't be given a path_prefix at all: the prefix would confine only part
// of it. port_offset moves every port the pack binds: each protocol server,
// each HTTP listener and the FTP passive port range.
//
// A port pushed outside 1-65535 is an error naming what overflowed.
func applyRemaps(cfg *config.Config, spec Spec, label string) error {
	p := &cfg.Protocols
	if off := spec.PortOffset; off != 0 {
		shift := func(what string, port *int) error {
			if *port == 0 {
				return nil
			}
			if moved := *port + off; moved < 1 || moved > maxPort {
				return fmt.Errorf("pack %s: port_offset %d moves its %s from port %d to %d, which is not a valid port (1-%d); use a smaller offset",
					label, off, what, *port, moved, maxPort)
			}
			*port += off
			return nil
		}
		v := reflect.ValueOf(p).Elem()
		for i := 0; i < v.NumField(); i++ {
			pv := v.Field(i)
			if pv.IsNil() || !pv.Elem().FieldByName("Enabled").Bool() {
				continue // takes no part in the merge
			}
			port := pv.Elem().FieldByName("Port").Addr().Interface().(*int)
			if err := shift(yamlName(v.Type().Field(i).Tag.Get("yaml"))+" server", port); err != nil {
				return err
			}
		}
		if p.HTTP != nil && p.HTTP.Enabled {
			for i := range p.HTTP.Listeners {
				if err := shift(fmt.Sprintf("http listener %q", p.HTTP.Listeners[i].Name), &p.HTTP.Listeners[i].Port); err != nil {
					return err
				}
			}
		}
		if p.FTP != nil && p.FTP.Enabled {
			if err := shift("ftp passive port range (passive_port_start)", &p.FTP.PassivePortStart); err != nil {
				return err
			}
		}
	}
	pre := spec.PathPrefix
	if pre == "" {
		return nil
	}
	// A prefix that confines only some of what the pack serves would be a
	// remap in name only: refuse it where it cannot apply.
	var unprefixed []string
	v := reflect.ValueOf(p).Elem()
	for i := 0; i < v.NumField(); i++ {
		proto := yamlName(v.Type().Field(i).Tag.Get("yaml"))
		if pv := v.Field(i); !pv.IsNil() && pv.Elem().FieldByName("Enabled").Bool() && !prefixedProtocols[proto] {
			unprefixed = append(unprefixed, proto)
		}
	}
	if len(unprefixed) > 0 {
		return fmt.Errorf("pack %s: path_prefix %q can't be applied to all of the pack: it also serves %s, which has no paths to put a prefix on (path_prefix applies to http, websocket, coap and the graphql endpoint). Use port_offset instead, which moves every server of the pack to a port of its own",
			label, pre, strings.Join(unprefixed, ", "))
	}
	if p.HTTP != nil {
		for i := range p.HTTP.Mocks {
			r := &p.HTTP.Mocks[i].Request
			r.PathPrefix = pre + r.PathPrefix
		}
	}
	if p.CoAP != nil {
		for i := range p.CoAP.Mocks {
			m := &p.CoAP.Mocks[i]
			m.PathPrefix = pre + m.PathPrefix
		}
	}
	if p.WebSocket != nil {
		for i := range p.WebSocket.Mocks {
			m := &p.WebSocket.Mocks[i]
			switch {
			case m.Path == "/":
				m.Path = pre
			case len(m.Path) > 0 && m.Path[0] == '/':
				m.Path = pre + m.Path
			default:
				// LoadPackConfig refuses such a pack; this is for callers
				// that hand MergePacks a config of their own.
				return fmt.Errorf("pack %s: path_prefix %q can't be applied to websocket mock %q: path %q does not start with \"/\"", label, pre, m.ID, m.Path)
			}
		}
	}
	if p.GraphQL != nil {
		path := p.GraphQL.Path
		if path == "" {
			path = defaultGraphQLPath
		}
		p.GraphQL.Path = pre + path
	}
	return nil
}
