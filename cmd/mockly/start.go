package main

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/dever-labs/mockly/assets"
	"github.com/dever-labs/mockly/internal/api"
	"github.com/dever-labs/mockly/internal/config"
	"github.com/dever-labs/mockly/internal/engine"
	"github.com/dever-labs/mockly/internal/logger"
	"github.com/dever-labs/mockly/internal/metrics"
	"github.com/dever-labs/mockly/internal/pack"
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

func startCmd() *cobra.Command {
	var watch, frozenLockfile, offline, denyYanked bool
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Start all configured mock servers",
		RunE: func(cmd *cobra.Command, args []string) error {
			// Before anything is loaded: a config that was asked for by
			// name and is not there must not become "no config".
			if err := requireExplicitConfig(cmd); err != nil {
				return err
			}
			mode := pack.ModeLocked
			if frozenLockfile {
				mode = pack.ModeFrozen
			}
			if offline && denyYanked {
				return fmt.Errorf("--deny-yanked needs the network (it reads each pack's index.json), so it can't be combined with --offline")
			}
			// Also applies --api-port (--ui-port is deprecated and ignored).
			proj, err := loadEffectiveProject(cmd.Context(), cfgFile, offlineOptions(pack.InstallOptions{Mode: mode, DenyYanked: denyYanked}, offline))
			if err != nil {
				return err
			}
			warnDeprecatedUIPort(os.Stderr, proj.cfg)
			cfg := &loadedConfig{Config: proj.cfg, proj: proj}
			if errs := config.Validate(cfg.Config); len(errs) > 0 {
				cfg.Close() //nolint:errcheck,gosec // never served
				for _, e := range errs {
					fmt.Fprintln(os.Stderr, "error:", e)
				}
				return fmt.Errorf("%s: %d validation error(s) found", cfgFile, len(errs))
			}
			printConfigWarnings(cfg.Config)

			// What the packs contributed, one line each, ahead of the
			// servers they are served by.
			printPackSummary(os.Stdout, proj.merged)
			// runServers owns cfg from here on, and closes it.
			return runServers(cfg, watch, frozenLockfile)
		},
	}
	cmd.Flags().IntVar(&uiPort, "ui-port", 0, "Deprecated and ignored: the web UI is served on the management API port (--api-port)")
	_ = cmd.Flags().MarkDeprecated("ui-port", "it is ignored: the web UI is served on the management API port (use --api-port)")
	cmd.Flags().IntVar(&apiPort, "api-port", 0, "Override API port")
	cmd.Flags().BoolVar(&frozenLockfile, "frozen-lockfile", false, "Strict mode for CI: fail if mockly.lock is missing, empty or out of sync with packs:, never resolve versions or write the lock, and verify every pack against the digests pinned in mockly.lock — cached packs included (the cached tarball must have the pinned digest and the extracted files must be exactly its content). Packs missing from the cache are still downloaded (unless --offline)")
	cmd.Flags().BoolVar(&offline, "offline", false, startOfflineFlagHelp)
	cmd.Flags().BoolVar(&denyYanked, "deny-yanked", false, "Fail instead of warning when a pack version in use (pinned exactly or in mockly.lock) is yanked. Costs one index.json request per pack, also when everything is cached")
	cmd.Flags().BoolVar(&watch, "watch", false, "Watch the config file (and any included files) for changes and reload mocks in place, without restarting")
	return cmd
}

// launch starts a protocol server's Start(ctx) loop on its own goroutine,
// forwarding its terminal error (if any) onto errCh, and counts it in
// rt.running while it runs. It exists purely to avoid repeating the same
// goroutine wrapper for every protocol in runServers below.
func (rt serverRuntime) launch(ctx context.Context, errCh chan<- error, start func(context.Context) error) {
	if rt.running != nil {
		rt.running.Add(1)
	}
	go func() {
		if rt.running != nil {
			defer rt.running.Done()
		}
		err := start(ctx)
		// Never stuck on a full errCh once the instance is shutting down:
		// the shutdown waits for every server to return.
		select {
		case errCh <- err:
			return
		default:
		}
		select {
		case errCh <- err:
		case <-ctx.Done():
		}
	}()
}

// serverRuntime is what every protocol server of an instance shares.
type serverRuntime struct {
	store *state.Store
	sc    *scenarios.Store
	log   *logger.Logger
	wh    *webhook.Sender
	// running counts the servers launched that have not returned yet (nil:
	// not counted).
	running *sync.WaitGroup
}

// serversStopTimeout bounds how long a shutdown waits for the servers to
// return before it removes the pack files they were serving.
const serversStopTimeout = 10 * time.Second

// protocolServers are the servers started for one set of protocol blocks:
// those of the merged config (Config.Protocols), or those a pack runs on
// ports of its own (Config.PackServers).
type protocolServers struct {
	http      api.HTTPProtocol
	ws        api.WSProtocol
	grpc      api.GRPCProtocol
	graphql   api.GraphQLProtocol
	tcp       api.TCPProtocol
	redis     api.RedisProtocol
	smtp      api.SMTPProtocol
	mqtt      api.MQTTProtocol
	nats      api.NATSProtocol
	snmp      api.SNMPProtocol
	dns       api.DNSProtocol
	amqp      api.AMQPProtocol
	kafka     api.KafkaProtocol
	ldap      api.LDAPProtocol
	imap      api.IMAPProtocol
	ftp       api.FTPProtocol
	memcached api.MemcachedProtocol
	stomp     api.STOMPProtocol
	coap      api.CoAPProtocol
	sip       api.SIPProtocol

	// reloaders holds one closure per enabled protocol, registered right
	// next to where that protocol's server is created, so adding a new
	// protocol only means touching one place instead of keeping a startup
	// block and a separate reload switch in sync. --watch calls all of them
	// with the reloaded protocol blocks (each is a no-op if its protocol's
	// section is absent from them) after a valid config reload.
	reloaders []func(*config.ProtocolsConfig)
}

// startProtocols starts a server for every enabled protocol block of p. note
// is appended to each server's line of the start banner.
func startProtocols(ctx context.Context, errCh chan<- error, p *config.ProtocolsConfig, rt serverRuntime, note string) *protocolServers {
	ps := &protocolServers{}

	if p.HTTP != nil && p.HTTP.Enabled {
		srv := httpserver.New(p.HTTP, rt.store, rt.sc, rt.log, rt.wh)
		ps.http = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.HTTP != nil {
				srv.SetMocks(c.HTTP.Mocks)
			}
		})
		fmt.Printf("→ HTTP mock server  on :%d%s\n", p.HTTP.Port, note)
	}

	if p.WebSocket != nil && p.WebSocket.Enabled {
		srv := wsserver.New(p.WebSocket, rt.store, rt.sc, rt.log)
		ps.ws = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.WebSocket != nil {
				srv.SetMocks(c.WebSocket.Mocks)
			}
		})
		fmt.Printf("→ WebSocket server  on :%d%s\n", p.WebSocket.Port, note)
	}

	if p.GRPC != nil && p.GRPC.Enabled {
		srv := grpcserver.New(p.GRPC, rt.store, rt.sc, rt.log)
		ps.grpc = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.GRPC == nil {
				return
			}
			var mocks []config.GRPCMock
			for _, svc := range c.GRPC.Services {
				mocks = append(mocks, svc.Mocks...)
			}
			srv.SetMocks(mocks)
		})
		fmt.Printf("→ gRPC server       on :%d%s\n", p.GRPC.Port, note)
	}

	if p.GraphQL != nil && p.GraphQL.Enabled {
		srv := graphqlserver.New(p.GraphQL, rt.store, rt.sc, rt.log)
		ps.graphql = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.GraphQL != nil {
				srv.SetMocks(c.GraphQL.Mocks)
			}
		})
		fmt.Printf("→ GraphQL server    on :%d%s%s\n", p.GraphQL.Port, p.GraphQL.Path, note)
	}

	if p.TCP != nil && p.TCP.Enabled {
		srv := tcpserver.New(p.TCP, rt.store, rt.sc, rt.log)
		ps.tcp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.TCP != nil {
				srv.SetMocks(c.TCP.Mocks)
			}
		})
		fmt.Printf("→ TCP server        on :%d%s\n", p.TCP.Port, note)
	}

	if p.Redis != nil && p.Redis.Enabled {
		srv := redisserver.New(p.Redis, rt.store, rt.sc, rt.log)
		ps.redis = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.Redis != nil {
				srv.SetMocks(c.Redis.Mocks)
			}
		})
		fmt.Printf("→ Redis server      on :%d%s\n", p.Redis.Port, note)
	}

	if p.SMTP != nil && p.SMTP.Enabled {
		srv := smtpserver.New(p.SMTP, rt.sc, rt.log)
		ps.smtp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.SMTP != nil {
				srv.SetRules(c.SMTP.Rules)
			}
		})
		fmt.Printf("→ SMTP server       on :%d (%s)%s\n", p.SMTP.Port, p.SMTP.Domain, note)
	}

	if p.MQTT != nil && p.MQTT.Enabled {
		srv := mqttserver.New(p.MQTT, rt.store, rt.sc, rt.log)
		ps.mqtt = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.MQTT != nil {
				srv.SetMocks(c.MQTT.Mocks)
			}
		})
		fmt.Printf("→ MQTT broker       on :%d%s\n", p.MQTT.Port, note)
	}

	if p.NATS != nil && p.NATS.Enabled {
		srv := natsserver.New(p.NATS, rt.store, rt.sc, rt.log)
		ps.nats = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.NATS != nil {
				srv.SetMocks(c.NATS.Mocks)
			}
		})
		fmt.Printf("→ NATS server       on :%d%s\n", p.NATS.Port, note)
	}

	if p.SNMP != nil && p.SNMP.Enabled {
		srv := snmpserver.New(p.SNMP, rt.store, rt.sc, rt.log)
		ps.snmp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.SNMP != nil {
				srv.SetMocks(c.SNMP.Mocks)
				srv.SetTraps(c.SNMP.Traps)
			}
		})
		fmt.Printf("→ SNMP agent        on :%d%s\n", p.SNMP.Port, note)
	}

	if p.DNS != nil && p.DNS.Enabled {
		srv := dnsserver.New(p.DNS, rt.store, rt.sc, rt.log)
		ps.dns = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.DNS != nil {
				srv.SetMocks(c.DNS.Mocks)
			}
		})
		fmt.Printf("→ DNS server        on :%d%s\n", p.DNS.Port, note)
	}

	if p.AMQP != nil && p.AMQP.Enabled {
		srv := amqpserver.New(p.AMQP, rt.store, rt.sc, rt.log)
		ps.amqp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.AMQP != nil {
				srv.SetMocks(c.AMQP.Mocks)
			}
		})
		fmt.Printf("→ AMQP server       on :%d%s\n", p.AMQP.Port, note)
	}

	if p.Kafka != nil && p.Kafka.Enabled {
		srv := kafkaserver.New(p.Kafka, rt.store, rt.sc, rt.log)
		ps.kafka = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.Kafka != nil {
				srv.SetMocks(c.Kafka.Mocks)
			}
		})
		fmt.Printf("→ Kafka server      on :%d%s\n", p.Kafka.Port, note)
	}

	if p.LDAP != nil && p.LDAP.Enabled {
		srv := ldapserver.New(p.LDAP, rt.store, rt.sc, rt.log)
		ps.ldap = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.LDAP != nil {
				srv.SetMocks(c.LDAP.Mocks)
			}
		})
		fmt.Printf("→ LDAP server       on :%d%s\n", p.LDAP.Port, note)
	}

	if p.IMAP != nil && p.IMAP.Enabled {
		srv := imapserver.New(p.IMAP, rt.sc, rt.log)
		ps.imap = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.IMAP != nil {
				srv.SetMailboxes(c.IMAP.Mailboxes)
			}
		})
		fmt.Printf("→ IMAP server       on :%d%s\n", p.IMAP.Port, note)
	}

	if p.FTP != nil && p.FTP.Enabled {
		srv := ftpserver.New(p.FTP, rt.sc, rt.log)
		ps.ftp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.FTP != nil {
				srv.SetFiles(c.FTP.Files)
			}
		})
		fmt.Printf("→ FTP server        on :%d%s\n", p.FTP.Port, note)
	}

	if p.Memcached != nil && p.Memcached.Enabled {
		srv := memcachedserver.New(p.Memcached, rt.store, rt.sc, rt.log)
		ps.memcached = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.Memcached != nil {
				srv.SetMocks(c.Memcached.Mocks)
			}
		})
		fmt.Printf("→ Memcached server  on :%d%s\n", p.Memcached.Port, note)
	}

	if p.STOMP != nil && p.STOMP.Enabled {
		srv := stompserver.New(p.STOMP, rt.store, rt.sc, rt.log)
		ps.stomp = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.STOMP != nil {
				srv.SetMocks(c.STOMP.Mocks)
			}
		})
		fmt.Printf("→ STOMP server      on :%d%s\n", p.STOMP.Port, note)
	}

	if p.CoAP != nil && p.CoAP.Enabled {
		srv := coapserver.New(p.CoAP, rt.store, rt.sc, rt.log)
		ps.coap = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.CoAP != nil {
				srv.SetMocks(c.CoAP.Mocks)
			}
		})
		fmt.Printf("→ CoAP server       on :%d%s\n", p.CoAP.Port, note)
	}

	if p.SIP != nil && p.SIP.Enabled {
		srv := sipserver.New(p.SIP, rt.store, rt.sc, rt.log)
		ps.sip = srv
		rt.launch(ctx, errCh, srv.Start)
		ps.reloaders = append(ps.reloaders, func(c *config.ProtocolsConfig) {
			if c.SIP != nil {
				srv.SetMocks(c.SIP.Mocks)
			}
		})
		fmt.Printf("→ SIP server        on :%d%s\n", p.SIP.Port, note)
	}

	return ps
}

// startServers starts every server of cfg — those of cfg.Protocols and
// each pack's own (cfg.PackServers) — sharing rt. It returns the servers of
// cfg.Protocols, which the management API drives, and the reloaders --watch
// calls with a reloaded config: the servers of cfg.Protocols get its
// protocol blocks, each pack's own servers (not managed through the API) the
// blocks that pack — found by Source, wherever it now is in the packs: list
// — has in the reloaded config.
func startServers(ctx context.Context, errCh chan<- error, cfg *config.Config, rt serverRuntime) (*protocolServers, []func(*config.Config)) {
	ps := startProtocols(ctx, errCh, &cfg.Protocols, rt, "")
	var reloaders []func(*config.Config)
	for _, reload := range ps.reloaders {
		reloaders = append(reloaders, func(c *config.Config) { reload(&c.Protocols) })
	}
	for i := range cfg.PackServers {
		own := &cfg.PackServers[i]
		for _, reload := range startProtocols(ctx, errCh, &own.Protocols, rt, " (own server of pack "+own.Label+")").reloaders {
			reloaders = append(reloaders, func(c *config.Config) {
				for j := range c.PackServers {
					if c.PackServers[j].Source == own.Source {
						reload(&c.PackServers[j].Protocols)
					}
				}
			})
		}
	}
	return ps, reloaders
}

// wireMetrics, with api.metrics.enabled, gives apiSrv the registry behind
// GET /metrics: every HTTP mock request logged until ctx ends is observed,
// and mockly_active_mocks counts httpSrv's mocks (nil: no HTTP server).
func wireMetrics(ctx context.Context, cfg *config.Config, apiSrv *api.Server, log *logger.Logger, httpSrv api.HTTPProtocol) {
	if cfg.Mockly.API.Metrics == nil || !cfg.Mockly.API.Metrics.Enabled {
		return
	}
	metricsReg := metrics.New(func() float64 {
		if httpSrv == nil {
			return 0
		}
		return float64(len(httpSrv.GetMocks()))
	})
	apiSrv.SetMetrics(metricsReg)

	// Observe every completed HTTP mock request (logged with
	// Protocol == "http") as Prometheus counters/histograms.
	ch, cancelSub := log.Subscribe("metrics")
	go func() {
		defer cancelSub()
		for {
			select {
			case e, ok := <-ch:
				if !ok {
					return
				}
				if e.Protocol == "http" {
					// Duration is in milliseconds, the histogram in seconds.
					metricsReg.ObserveHTTPRequest(e.MatchedID, e.Method, e.Status, float64(e.Duration)/1000.0)
				}
			case <-ctx.Done():
				return
			}
		}
	}()
}

// runServers serves loaded until a signal or a server's error, then stops
// the servers and closes loaded — and every config a --watch reload
// replaced it with — once they have stopped (see loadedConfig).
func runServers(loaded *loadedConfig, watch, frozen bool) error {
	cfg := loaded.Config
	served := newServedConfigs(loaded)
	store := state.New()
	engine.SetStore(store) // wires "state"/"state_set" template functions to this store
	sc := scenarios.New(cfg.Scenarios)
	log := logger.New(500)
	wh := webhook.New(500)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	var running sync.WaitGroup
	defer func() {
		// The pack files the servers read go only once they have stopped.
		cancel()
		stopped := make(chan struct{})
		go func() { running.Wait(); close(stopped) }()
		select {
		case <-stopped:
		case <-time.After(serversStopTimeout):
			fmt.Fprintf(os.Stderr, "warn: servers still running %s after shutdown began\n", serversStopTimeout)
		}
		if err := served.closeAll(); err != nil {
			fmt.Fprintf(os.Stderr, "warn: removing pack snapshots: %v\n", err)
		}
	}()

	errCh := make(chan error, 20)

	rt := serverRuntime{store: store, sc: sc, log: log, wh: wh, running: &running}
	ps, reloaders := startServers(ctx, errCh, cfg, rt)
	httpSrv, wsSrv, grpcSrv, graphqlSrv, tcpSrv, redisSrv, smtpSrv, mqttSrv, natsSrv, snmpSrv, dnsSrv, amqpSrv, kafkaSrv, ldapSrv, imapSrv, ftpSrv, memcachedSrv, stompSrv, coapSrv, sipSrv := ps.http, ps.ws, ps.grpc, ps.graphql, ps.tcp, ps.redis, ps.smtp, ps.mqtt, ps.nats, ps.snmp, ps.dns, ps.amqp, ps.kafka, ps.ldap, ps.imap, ps.ftp, ps.memcached, ps.stomp, ps.coap, ps.sip

	apiSrv := api.New(cfg, store, sc, log, wh, httpSrv, wsSrv, grpcSrv, graphqlSrv, tcpSrv, redisSrv, smtpSrv, mqttSrv, natsSrv, snmpSrv, dnsSrv, amqpSrv, kafkaSrv, ldapSrv, imapSrv, ftpSrv, memcachedSrv, stompSrv, coapSrv, sipSrv)

	wireMetrics(ctx, cfg, apiSrv, log, httpSrv)

	if cfg.Mockly.UI.Enabled {
		apiSrv.AttachUI(assets.DistFS())
	}

	rt.launch(ctx, errCh, apiSrv.Start)
	apiScheme := "http"
	if cfg.Mockly.API.TLS != nil && cfg.Mockly.API.TLS.Enabled {
		apiScheme = "https"
	}
	fmt.Printf("→ Management API    on %s://localhost:%d/api\n", apiScheme, cfg.Mockly.API.Port)
	if cfg.Mockly.UI.Enabled {
		fmt.Printf("→ Web UI            on %s://localhost:%d\n", apiScheme, cfg.Mockly.API.Port)
	}

	if watch {
		// On the way out, stop the watcher and wait for it: a reload must
		// not be applied, or reported, once runServers has returned.
		watchStopped := make(chan struct{})
		defer func() { cancel(); <-watchStopped }()
		go func() {
			defer close(watchStopped)
			applyReload := func(newCfg *loadedConfig) {
				// The API holds the served config too: POST /api/reset
				// restores its mocks, not those of the config replaced.
				apiSrv.Reload(newCfg.Config, func() {
					for _, reload := range reloaders {
						reload(newCfg.Config)
					}
				})
				// The servers now read newCfg's files; the replaced
				// config's go after the grace period.
				served.swap(newCfg)
			}
			if err := watchConfig(ctx, cfgFile, cfg, frozen, applyReload); err != nil {
				fmt.Fprintln(os.Stderr, "error: config watcher stopped:", err)
			}
		}()
	}

	select {
	case <-ctx.Done():
		fmt.Println("\nShutting down...")
		return nil
	case err := <-errCh:
		if err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}
}
