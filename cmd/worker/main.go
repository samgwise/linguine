// Command worker runs the worker daemon: an outbound NNG dial to the central
// router that proxies dispatched requests to a local OpenAI-compatible
// endpoint and streams tokens back across the mesh.
package main

import (
	"context"
	"crypto/tls"
	"flag"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/samgw/linguine/internal/catalog"
	"github.com/samgw/linguine/internal/config"
	"github.com/samgw/linguine/internal/engine"
	"github.com/samgw/linguine/internal/mesh"
	"github.com/samgw/linguine/internal/resource"
	"github.com/samgw/linguine/internal/worker"
)

// version is stamped at build time via -ldflags "-X main.version=..." by CI
// (short SHA for main builds, tag name for v* releases); local builds report
// "dev".
var version = "dev"

// resourceInspectInterval is how often the worker re-inspects its managed
// resources. It is deliberately slower than heartbeats: inspection runs
// lifecycle commands, and out-of-band changes are rare.
const resourceInspectInterval = 15 * time.Second

// newProbedEngine builds a ProxyEngine and its catalog probe for a
// configured engine. The upstream credential (inline api_key or
// api_key_file) is resolved once and shared by both: the engine presents it
// as Authorization: Bearer on proxied requests, and the probe presents it on
// its /v1/models polls — without it, a keyed engine (llama-server
// --api-key) answers the poll 401 and the catalog never advertises.
func newProbedEngine(ec config.WorkerEngineConfig) (*engine.ProxyEngine, *catalog.Probe, error) {
	key, err := ec.ResolveAPIKey()
	if err != nil {
		return nil, nil, err
	}
	baseURL := strings.TrimSuffix(ec.URL, "/v1/chat/completions")
	probe := catalog.NewProbe(baseURL, catalog.WithAPIKey(key))
	eng := engine.NewProxyEngine(ec.URL)
	eng.APIKey = key
	return eng, probe, nil
}

func main() {
	fs := flag.NewFlagSet("worker", flag.ExitOnError)
	configPath := fs.String("config", "", "path to TOML config file")
	showVersion := fs.Bool("version", false, "print the build version and exit")
	_ = fs.Parse(os.Args[1:])
	if *showVersion {
		fmt.Println(version)
		return
	}

	cfg, err := config.LoadWorker(*configPath)
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	engines, err := cfg.EffectiveEngines()
	if err != nil {
		log.Fatalf("resolve engines: %v", err)
	}
	resources, err := cfg.EffectiveResources()
	if err != nil {
		log.Fatalf("resolve resources: %v", err)
	}
	// One proxy engine and catalog probe per configured provider. The probe
	// needs the engine base URL (it appends /v1/models); strip the
	// /v1/chat/completions suffix from each configured engine URL. Probes for
	// resource-bound engines simply fail while their resource is cold; they
	// pick the service up as soon as it is running.
	var registered []worker.RegisteredEngine
	for _, e := range engines {
		proxyEng, probe, err := newProbedEngine(e)
		if err != nil {
			log.Fatalf("resolve engine %s: %v", e.Name, err)
		}
		go probe.Run(ctx)
		registered = append(registered, worker.RegisteredEngine{
			Name:   e.Name,
			Engine: proxyEng,
			Probe:  probe,
			Serves: e.Serves,
		})
	}

	// Managed resources: register each with its lifecycle driver, then its
	// engines, gated by the resource's readiness in the engine registry.
	manager := resource.NewManager()
	for _, rc := range resources {
		var drv resource.Driver
		switch rc.Driver {
		case config.ResourceDriverUnmanaged:
			drv = resource.Unmanaged{}
		case config.ResourceDriverExec:
			drv = resource.NewExec(resource.ExecConfig{
				Start:          rc.Start,
				Stop:           rc.Stop,
				Status:         rc.Status,
				ReadyURL:       rc.ReadyURL,
				ReadyCmd:       rc.ReadyCmd,
				StartupTimeout: rc.StartupTimeout.D(),
			})
		default:
			log.Fatalf("resource %s: unknown driver %q", rc.Name, rc.Driver)
		}
		models := make([]string, 0, len(rc.Engines))
		for _, ec := range rc.Engines {
			proxyEng, probe, err := newProbedEngine(ec)
			if err != nil {
				log.Fatalf("resolve engine %s: %v", ec.Name, err)
			}
			go probe.Run(ctx)
			models = append(models, ec.Serves...)
			registered = append(registered, worker.RegisteredEngine{
				Name:     ec.Name,
				Engine:   proxyEng,
				Probe:    probe,
				Serves:   ec.Serves,
				Resource: rc.Name,
			})
		}
		if err := manager.Register(ctx, resource.Config{
			Name:                rc.Name,
			Driver:              drv,
			Models:              models,
			ReadyTimeout:        rc.ReadyTimeout.D(),
			ShutdownTimeout:     rc.ShutdownTimeout.D(),
			IdleEvictAfter:      rc.IdleEvictAfter.D(),
			MinResidency:        rc.MinResidency.D(),
			ConflictsWith:       rc.ConflictsWith,
			Exclusive:           rc.Exclusive,
			BackoffInitial:      rc.BackoffInitial.D(),
			BackoffMax:          rc.BackoffMax.D(),
			Warm:                rc.Warm,
			SwapPenaltyOverride: rc.SwapPenaltyOverride.D(),
			VRAMMB:              rc.VRAMMB,
		}); err != nil {
			log.Fatalf("register resource %s: %v", rc.Name, err)
		}
	}

	var meshTLS *tls.Config
	if strings.HasPrefix(cfg.Router.NNGAddr, "wss://") {
		meshTLS, err = mesh.ClientTLSConfig(cfg.Router.TLSCAFile, meshServerName(cfg.Router.NNGAddr), cfg.Router.TLSFingerprint)
		if err != nil {
			log.Fatalf("build mesh tls config: %v", err)
		}
	}
	d, err := worker.NewDaemon(cfg.Router.NNGAddr, cfg.NodeID, cfg.EnrollmentToken, worker.NewEngineRegistry(registered...),
		worker.WithTLSConfig(meshTLS),
		worker.WithProxyURL(cfg.Router.HTTPProxy),
		worker.WithResourceManager(manager))
	if err != nil {
		log.Fatalf("create daemon: %v", err)
	}
	defer d.Close()

	// Reconcile resource state periodically so out-of-band changes (a
	// supervisor restarting a unit, an operator stopping a service) are
	// adopted and reflected in heartbeats. The same loop warms warm
	// standbys when the worker is idle — the daemon's in-flight counter is
	// the idleness probe, so warming never contends with live traffic.
	if len(resources) > 0 {
		go manager.Run(ctx, resourceInspectInterval, d.Idle)
	}

	runErr := make(chan error, 1)
	go func() {
		runErr <- d.Run(ctx)
	}()
	// Registration (not merely a dial) is what "connected" means; the
	// daemon logs "registered with router" once the first heartbeat ack
	// lands, so nothing is claimed here beyond intent.
	targets := make([]string, 0, len(engines))
	for _, e := range engines {
		targets = append(targets, e.Name+"="+e.URL)
	}
	log.Printf("[linguine] worker %s (version %s) starting, dialling router %s, proxying to %s", cfg.NodeID, version, cfg.Router.NNGAddr, strings.Join(targets, ", "))

	select {
	case <-ctx.Done():
		log.Printf("[linguine] worker shutting down...")
	case err := <-runErr:
		// A daemon that could not dial (bad address, router down at boot,
		// socket failure) must fail loudly: a worker process that stays up
		// doing nothing would otherwise look healthy to its supervisor.
		if !worker.IsCleanRunError(err) {
			log.Fatalf("[linguine] worker daemon failed: %v", err)
		}
	}
}

// meshServerName extracts the hostname from a ws:// or wss:// mesh address
// for TLS ServerName verification (skipped when a fingerprint pin is set).
func meshServerName(addr string) string {
	u, err := url.Parse(addr)
	if err != nil {
		return ""
	}
	return u.Hostname()
}
