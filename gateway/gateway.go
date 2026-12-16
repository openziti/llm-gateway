package gateway

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/agora"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/routing"
)

type Gateway struct {
	cfg              *Config
	providers        map[providers.ProviderType]providers.Provider
	router           *providers.Router
	hostedLists      []*providers.ModelList
	semanticRouter   *routing.SemanticRouter
	keyStore         *keys.Store
	share            *Share
	accesses         []*Access
	catalog          *providers.Catalog
	harnesses        *harnessSet // nil with none configured
	openaiHTTPClient *http.Client
	agora            *agora.Subsystem
	agoraDial        func(string) (*http.Client, error)
	createAccess     func(string, string) (*Access, error)
	meters           *meters
	metricsHandler   http.Handler
	now              func() time.Time // the handler's clock; nil is time.Now
	inFlight         atomic.Int64     // completions in the handler, for the snapshot
	startedAt        time.Time        // on the handler's clock, for the snapshot's uptime
	window           *window
	feed             *requestFeed
	actions          *actionLog
	serverTLS        *tls.Config // the local listener's, when tls is configured
}

// clock returns the handler's clock.
func (g *Gateway) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// endpointStates reads every local endpoint's state, for the health gauge and
// the snapshot.
func (g *Gateway) endpointStates() []providers.EndpointState {
	if g.catalog == nil {
		return nil
	}
	return g.catalog.Endpoints()
}

func New(cfg *Config) (_ *Gateway, err error) {
	g := &Gateway{
		cfg:          cfg,
		providers:    make(map[providers.ProviderType]providers.Provider),
		createAccess: NewAccess,
		now:          time.Now,
		feed:         newRequestFeed(),
		actions:      newActionLog(),
	}
	g.window = newWindow(g.clock)
	g.startedAt = g.clock()
	defer func() {
		if err != nil {
			g.cleanup()
		}
	}()

	// tls applies to the local listener only, and whether that opens is known
	// once CLI overrides are applied, which they are by now.
	if cfg.TLS != nil {
		if !cfg.LocalListenerEnabled() {
			return nil, fmt.Errorf("tls applies only to the local listener, and none is opened; set listen")
		}
		serverTLS, terr := ServerTLSConfig(cfg.TLS.Cert, cfg.TLS.Key)
		if terr != nil {
			return nil, fmt.Errorf("tls: %w", terr)
		}
		g.serverTLS = serverTLS
	}

	// --zrok and --zrok-mode are applied by now too.
	if err = cfg.validateAccessGrants(); err != nil {
		return nil, err
	}
	if err = cfg.refusePublicShare(RequirePrivateShare); err != nil {
		return nil, err
	}

	// bring up the agora subsystem before providers — provider wiring needs the
	// per-tunnel dial clients. any failure here is fatal at boot (iteration 1).
	if cfg.Agora != nil && cfg.Agora.Enabled {
		sub, serr := agora.NewSubsystem(agora.SubsystemOptions{
			Config: cfg.Agora,
			Defaults: agora.Defaults{
				InstanceName:    "llm-gateway",
				Description:     "OpenAI-compatible LLM gateway",
				AgentNamePrefix: "llm-gateway",
			},
			Capabilities:  agora.Derive([]string{"llm-routing"}, capabilityExtras(cfg)),
			PublishWanted: cfg.AgoraPublishEnabled(),
		})
		if serr != nil {
			return nil, serr
		}
		g.agora = sub

		// reserve each unique agora tunnel once, front-loading the control-plane
		// attachment out of the request hot path.
		dialer := sub.Dialer()
		ctx := context.Background()
		for _, name := range collectAgoraTunnels(cfg) {
			if aerr := dialer.Attach(ctx, name); aerr != nil {
				return nil, aerr
			}
		}
		g.agoraDial = dialer.HTTPClient
	}

	if err = g.initProviders(); err != nil {
		return nil, err
	}

	// after the catalog, whose endpoints the harnesses' engines stand behind. a
	// harness that is down does not hold up the boot.
	if err = g.initHarnesses(); err != nil {
		return nil, err
	}

	// each hosted provider is sent only the models its list holds, so the lists
	// are fetched before any listener opens; one that cannot be had is logged
	// and retried, and the names it would decide are refused until it is.
	g.hostedLists = providers.NewModelLists(g.providers)
	g.router = providers.NewRouter(g.catalog, g.hostedLists)

	if cfg.Metrics != nil && cfg.Metrics.Enabled {
		m, handler, err := initMetrics(g.endpointStates)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize metrics: %w", err)
		}
		g.meters = m
		g.metricsHandler = handler
		dl.Info("initialized opentelemetry metrics")
	}

	if cfg.APIKeys != nil && cfg.APIKeys.Enabled {
		ks, err := g.initKeyStore()
		if err != nil {
			return nil, err
		}
		g.keyStore = ks
	}

	if cfg.Routing != nil {
		sr, err := g.initSemanticRouter(cfg.Routing)
		if err != nil {
			return nil, fmt.Errorf("failed to initialize semantic router: %w", err)
		}
		g.semanticRouter = sr
	}

	return g, nil
}

func (g *Gateway) initKeyStore() (*keys.Store, error) {
	store, err := keys.NewStoreFromConfig(g.cfg.APIKeys, g.keySourceHTTPClient)
	if err != nil {
		return nil, fmt.Errorf("initialize API key store: %w", err)
	}
	return store, nil
}

func (g *Gateway) keySourceHTTPClient(source *keys.HTTPSourceConfig) (*http.Client, error) {
	agoraTunnel := strings.TrimSpace(source.AgoraTunnel)
	if agoraTunnel != "" {
		if source.ZrokShareToken != "" {
			dl.Warnf("key source '%s' configures both agora_tunnel and zrok_share_token; using agora", source.Name)
		}
		if g.agoraDial == nil {
			return nil, fmt.Errorf("key source '%s' requires the agora dialer", source.Name)
		}
		return g.agoraDial(agoraTunnel)
	}
	if source.ZrokShareToken != "" {
		access, err := g.newAccess(source.Name, source.ZrokShareToken)
		if err != nil {
			return nil, err
		}
		g.accesses = append(g.accesses, access)
		return access.HTTPClient(), nil
	}
	return trustingClient(fmt.Sprintf("key source '%s' ca_cert", source.Name), source.CACert)
}

func (g *Gateway) newAccess(label, shareToken string) (*Access, error) {
	factory := g.createAccess
	if factory == nil {
		factory = NewAccess
	}
	return factory(label, shareToken)
}

func (g *Gateway) initProviders() error {
	if g.cfg.Providers == nil {
		return nil
	}

	// initialize openai provider. secrets are expanded once at config load.
	if g.cfg.Providers.OpenAI != nil && g.cfg.Providers.OpenAI.APIKey != "" {
		apiKey := g.cfg.Providers.OpenAI.APIKey
		baseURL := g.cfg.Providers.OpenAI.BaseURL

		if g.cfg.Providers.OpenAI.AgoraTunnel != "" {
			// agora wins over zrok. pass baseURL through unchanged so the empty
			// case keeps the real HTTPS default and TLS rides the tunnel
			// end-to-end (cloud egress). semantic routing inherits
			// g.openaiHTTPClient, so openai embeddings/classifier ride the
			// overlay too.
			client, derr := g.agoraDial(g.cfg.Providers.OpenAI.AgoraTunnel)
			if derr != nil {
				return derr
			}
			g.openaiHTTPClient = client
			g.providers[providers.ProviderOpenAI] = providers.NewOpenAIWithClient(apiKey, baseURL, client)
			dl.Infof("initialized openai provider via agora tunnel '%s'", g.cfg.Providers.OpenAI.AgoraTunnel)
		} else if g.cfg.Providers.OpenAI.ZrokShareToken != "" {
			access, err := g.newAccess("openai", g.cfg.Providers.OpenAI.ZrokShareToken)
			if err != nil {
				return err
			}
			g.accesses = append(g.accesses, access)
			g.openaiHTTPClient = access.HTTPClient()
			g.providers[providers.ProviderOpenAI] = providers.NewOpenAIWithClient(apiKey, baseURL, g.openaiHTTPClient)
			dl.Info("initialized openai provider via zrok")
		} else if g.cfg.Providers.OpenAI.CACert != "" {
			// semantic routing inherits this client, so its openai calls trust
			// the same authority.
			client, err := trustingClient("providers.open_ai.ca_cert", g.cfg.Providers.OpenAI.CACert)
			if err != nil {
				return err
			}
			g.openaiHTTPClient = client
			g.providers[providers.ProviderOpenAI] = providers.NewOpenAIWithClient(apiKey, baseURL, client)
			dl.Infof("initialized openai provider at '%s' trusting '%s'", baseURL, g.cfg.Providers.OpenAI.CACert)
		} else {
			g.providers[providers.ProviderOpenAI] = providers.NewOpenAI(apiKey, baseURL)
			if baseURL != "" {
				dl.Infof("initialized openai provider at '%s'", baseURL)
			} else {
				dl.Info("initialized openai provider")
			}
		}
	}

	// initialize anthropic provider
	if g.cfg.Providers.Anthropic != nil && g.cfg.Providers.Anthropic.APIKey != "" {
		apiKey := g.cfg.Providers.Anthropic.APIKey
		baseURL := g.cfg.Providers.Anthropic.BaseURL

		if g.cfg.Providers.Anthropic.AgoraTunnel != "" {
			// agora wins over zrok. baseURL passes through unchanged (TLS rides
			// the tunnel end-to-end for cloud egress).
			client, derr := g.agoraDial(g.cfg.Providers.Anthropic.AgoraTunnel)
			if derr != nil {
				return derr
			}
			g.providers[providers.ProviderAnthropic] = providers.NewAnthropicWithClient(apiKey, baseURL, client)
			dl.Infof("initialized anthropic provider via agora tunnel '%s'", g.cfg.Providers.Anthropic.AgoraTunnel)
		} else if g.cfg.Providers.Anthropic.ZrokShareToken != "" {
			access, err := g.newAccess("anthropic", g.cfg.Providers.Anthropic.ZrokShareToken)
			if err != nil {
				return err
			}
			g.accesses = append(g.accesses, access)
			g.providers[providers.ProviderAnthropic] = providers.NewAnthropicWithClient(apiKey, baseURL, access.HTTPClient())
			dl.Info("initialized anthropic provider via zrok")
		} else if g.cfg.Providers.Anthropic.CACert != "" {
			client, err := trustingClient("providers.anthropic.ca_cert", g.cfg.Providers.Anthropic.CACert)
			if err != nil {
				return err
			}
			g.providers[providers.ProviderAnthropic] = providers.NewAnthropicWithClient(apiKey, baseURL, client)
			dl.Infof("initialized anthropic provider at '%s' trusting '%s'", baseURL, g.cfg.Providers.Anthropic.CACert)
		} else {
			g.providers[providers.ProviderAnthropic] = providers.NewAnthropic(apiKey, baseURL)
			if baseURL != "" {
				dl.Infof("initialized anthropic provider at '%s'", baseURL)
			} else {
				dl.Info("initialized anthropic provider")
			}
		}
	}

	if g.cfg.Providers.Local != nil {
		if err := g.initLocal(); err != nil {
			return err
		}
	}

	return nil
}

// initLocal builds the catalog. the single base_url form is a pool of one
// named 'local', built and health-checked exactly as an endpoint is.
func (g *Gateway) initLocal() error {
	cfg := g.cfg.Providers.Local
	endpoints := cfg.Endpoints
	if len(endpoints) == 0 {
		endpoints = []LocalEndpointConfig{{
			Name:           "local",
			BaseURL:        cfg.BaseURL,
			ZrokShareToken: cfg.ZrokShareToken,
			AgoraTunnel:    cfg.AgoraTunnel,
			CACert:         cfg.CACert,
			Models:         cfg.Models,
		}}
	}

	opts := make([]providers.EndpointOption, 0, len(endpoints))
	for i, ep := range endpoints {
		opt := providers.EndpointOption{
			Name:    ep.Name,
			BaseURL: ep.BaseURL,
			Weight:  ep.Weight,
			Models:  ep.Models,
		}
		if ep.AgoraTunnel != "" {
			// agora wins over zrok. the catalog selects each endpoint's own
			// client.Transport per request, so the agora client (and its health
			// checks) route over the tunnel with no extra wiring.
			client, err := g.agoraDial(ep.AgoraTunnel)
			if err != nil {
				return fmt.Errorf("agora dial for endpoint '%s': %w", ep.Name, err)
			}
			opt.HTTPClient = client
		} else if ep.ZrokShareToken != "" {
			access, err := g.newAccess(ep.Name, ep.ZrokShareToken)
			if err != nil {
				return fmt.Errorf("failed to create zrok access for endpoint '%s': %w", ep.Name, err)
			}
			g.accesses = append(g.accesses, access)
			opt.HTTPClient = access.HTTPClient()
		} else if ep.CACert != "" {
			// the probe and every dispatch use this endpoint's own transport,
			// so the authority covers both.
			field := "providers.local.ca_cert"
			if len(cfg.Endpoints) > 0 {
				field = fmt.Sprintf("providers.local.endpoints[%d].ca_cert", i)
			}
			client, err := trustingClient(field, ep.CACert)
			if err != nil {
				return err
			}
			opt.HTTPClient = client
		}
		opts = append(opts, opt)
	}

	interval := 60 * time.Second
	timeout := 30 * time.Second
	if cfg.HealthCheck != nil {
		if cfg.HealthCheck.IntervalSeconds > 0 {
			interval = time.Duration(cfg.HealthCheck.IntervalSeconds) * time.Second
		}
		if cfg.HealthCheck.TimeoutSeconds > 0 {
			timeout = time.Duration(cfg.HealthCheck.TimeoutSeconds) * time.Second
		}
	}

	for _, ep := range endpoints {
		if ep.AgoraTunnel != "" {
			dl.Infof("initialized local endpoint '%s' via agora tunnel '%s'", ep.Name, ep.AgoraTunnel)
		} else if ep.ZrokShareToken != "" {
			dl.Infof("initialized local endpoint '%s' via zrok", ep.Name)
		} else {
			dl.Infof("initialized local endpoint '%s' at '%s'", ep.Name, ep.BaseURL)
		}
	}

	// the first probe pass runs here, before any listener opens, so discovered
	// models route on the first request and semantic routing can embed its
	// exemplars through the catalog. health flips feed the window, an endpoint
	// found down at boot among them.
	var onTransition func(string, bool, time.Time)
	if g.window != nil {
		onTransition = g.window.recordTransition
	}
	g.catalog = providers.NewCatalog(opts, interval, timeout, onTransition)
	dl.Infof("initialized local catalog with %d endpoints and %d models", len(endpoints), len(g.catalog.Models()))

	return nil
}

// Run serves the gateway handler over every enabled transport at once — the
// plain local listener, a zrok share, and an agora tunnel are independent
// listeners and may run together. the local listener is opt-in (an explicit
// cfg.Listen) or the fallback when no overlay serves, so a credential-firewall
// deployment can stay private-only (agora serve, no local port).
func (g *Gateway) Run() error {
	handler := g.newHandler()

	// setup graceful shutdown
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer g.cleanup()

	sigCh := make(chan os.Signal, 1)
	signals := append([]os.Signal{syscall.SIGINT, syscall.SIGTERM}, reloadSignals()...)
	signal.Notify(sigCh, signals...)
	defer signal.Stop(sigCh)

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-sigCh:
				if !g.dispatchSignal(sig) {
					continue
				}
				dl.Info("received shutdown signal")
				cancel()
				return
			}
		}
	}()

	zrokEnabled := g.cfg.Zrok != nil && g.cfg.Zrok.Share != nil && g.cfg.Zrok.Share.Enabled
	agoraEnabled := g.cfg.AgoraServeEnabled()

	type boundServer struct {
		server   *http.Server
		listener net.Listener
		label    string
	}
	var bound []boundServer

	// local tcp — opt-in (explicit listen) or fallback (no overlay serves).
	if g.cfg.LocalListenerEnabled() {
		listener, err := g.listenLocal()
		if err != nil {
			return err
		}
		bound = append(bound, boundServer{&http.Server{Handler: handler}, listener, "local"})
	}

	// zrok share.
	if zrokEnabled {
		var share *Share
		var err error
		if g.cfg.Zrok.Share.Token != "" {
			// use existing persistent share (private only). an explicit
			// conflicting mode must not be silently overridden.
			if mode := g.cfg.Zrok.Share.Mode; mode != "" && mode != "private" {
				return fmt.Errorf("zrok.share.mode '%s' conflicts with a persistent share token; persistent shares are always private", mode)
			}
			share, err = NewShareFromToken(g.cfg.Zrok.Share.Token)
		} else {
			share, err = NewShare(g.cfg.Zrok.Share.Mode, g.cfg.Zrok.Share.AccessGrants)
		}
		if err != nil {
			return err
		}
		g.share = share
		logZrokServing(share)
		bound = append(bound, boundServer{&http.Server{Handler: handler}, share.Listener(), "zrok"})
	}

	// agora tunnel (bind-only).
	if agoraEnabled {
		serve, err := g.agora.Serve(ctx)
		if err != nil {
			return err
		}
		dl.Infof("serving via agora tunnel '%s'", g.agora.ServeTunnelName())
		bound = append(bound, boundServer{&http.Server{Handler: handler}, serve.Listener(), "agora"})
	}

	if len(bound) == 0 {
		return fmt.Errorf("no gateway listeners are configured")
	}

	// size errCh to the listener count so no serve goroutine blocks on send
	// during shutdown (the gateway can have three listeners).
	servers := make([]*http.Server, 0, len(bound))
	errCh := make(chan error, len(bound))
	for _, b := range bound {
		servers = append(servers, b.server)
		serveHTTP(b.server, b.listener, errCh, b.label)
	}

	// publish only after the listeners are live; a publish failure tears down all.
	if g.cfg.AgoraPublishEnabled() {
		if err := g.agora.StartPublishing(ctx); err != nil {
			shutdownHTTPServers(servers)
			return err
		}
	}

	select {
	case <-ctx.Done():
		dl.Info("shutting down servers")
		return shutdownHTTPServers(servers)
	case err := <-errCh:
		shutdownHTTPServers(servers)
		return err
	}
}

// listenLocal opens the local TCP listener, serving https when tls is
// configured.
func (g *Gateway) listenLocal() (net.Listener, error) {
	addr := g.cfg.Listen
	if addr == "" {
		addr = ":8080"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("listen on '%s': %w", addr, err)
	}
	if g.serverTLS != nil {
		dl.Infof("listening on '%s' (https)", addr)
		return tls.NewListener(listener, g.serverTLS), nil
	}
	dl.Infof("listening on '%s'", addr)
	return listener, nil
}

func logZrokServing(share *Share) {
	if token, generated := share.GeneratedToken(); generated {
		dl.Infof("serving via zrok share '%s'", token)
		return
	}
	dl.Info("serving via persistent zrok share")
}

func (g *Gateway) dispatchSignal(signal os.Signal) bool {
	if !isReloadSignal(signal) {
		return true
	}
	if g.keyStore == nil || g.keyStore.TriggerAll() == 0 {
		dl.Info("received reload signal with no reloadable API key sources")
	}
	return false
}

// serveHTTP serves one listener on its own goroutine, translating the expected
// graceful-shutdown errors to nil and routing real failures to errCh.
func serveHTTP(server *http.Server, listener net.Listener, errCh chan<- error, label string) {
	go func() {
		err := server.Serve(listener)
		if err == nil || errors.Is(err, http.ErrServerClosed) || errors.Is(err, net.ErrClosed) {
			errCh <- nil
			return
		}
		errCh <- fmt.Errorf("%s listener failed: %w", label, err)
	}()
}

// shutdownHTTPServers gracefully shuts down every server, joining any errors.
func shutdownHTTPServers(servers []*http.Server) error {
	var errs []error
	for _, server := range servers {
		if err := server.Shutdown(context.Background()); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (g *Gateway) cleanup() {
	if g.keyStore != nil {
		if err := g.keyStore.Close(); err != nil {
			dl.Warnf("error closing API key store: %v", err)
		}
	}
	for _, p := range g.providers {
		if c, ok := p.(io.Closer); ok {
			c.Close()
		}
	}
	for _, l := range g.hostedLists {
		l.Close()
	}
	g.harnesses.close() // before the catalog it acts on
	if g.catalog != nil {
		g.catalog.Close()
	}
	if g.share != nil {
		g.share.Close()
	}
	for _, access := range g.accesses {
		access.Close()
	}
	if g.agora != nil {
		// retracts the advertisement, closes the serve listener (no delete —
		// bind-only), detaches every dial tunnel, and closes the agent.
		if err := g.agora.Close(); err != nil {
			dl.Warnf("error closing agora subsystem: %v", err)
		}
	}
}

func (g *Gateway) initSemanticRouter(cfg *routing.RoutingConfig) (*routing.SemanticRouter, error) {
	var embedClient routing.Embedder

	// initialize embedding client if semantic matching is enabled
	if cfg.Semantic != nil && cfg.Semantic.Enabled {
		baseURL, apiKey, httpClient, err := g.resolveRoutingProvider(cfg.Semantic.Provider, cfg.Semantic.Model)
		if err != nil {
			return nil, fmt.Errorf("embedding provider: %w", err)
		}
		if httpClient != nil {
			embedClient = routing.NewEmbedClientWithHTTPClient(cfg.Semantic.Provider, cfg.Semantic.Model, baseURL, apiKey, httpClient)
		} else {
			embedClient = routing.NewEmbedClient(cfg.Semantic.Provider, cfg.Semantic.Model, baseURL, apiKey)
		}
	}

	// resolve classifier provider connection details
	var classifierBaseURL, classifierAPIKey string
	var classifierHTTPClient *http.Client
	if cfg.Classifier != nil && cfg.Classifier.Enabled {
		var err error
		classifierBaseURL, classifierAPIKey, classifierHTTPClient, err = g.resolveRoutingProvider(cfg.Classifier.Provider, cfg.Classifier.Model)
		if err != nil {
			return nil, fmt.Errorf("classifier provider: %w", err)
		}
	}

	ctx := context.Background()
	return routing.NewSemanticRouterWithClassifier(ctx, cfg, embedClient, classifierBaseURL, classifierAPIKey, classifierHTTPClient)
}

// resolveRoutingProvider looks up connection details from provider config. it
// owns the configured-and-usable gate: a missing block, a keyless openai
// block, and an unknown provider name are all directed errors rather than
// values that fail later at runtime. a local routing client selects through
// the catalog by the model it is configured with.
func (g *Gateway) resolveRoutingProvider(provider, model string) (baseURL, apiKey string, httpClient *http.Client, err error) {
	if g.cfg.Providers == nil {
		return "", "", nil, fmt.Errorf("routing provider '%s' not configured", provider)
	}

	switch provider {
	case "local":
		if g.cfg.Providers.Local == nil || g.catalog == nil {
			return "", "", nil, fmt.Errorf("routing provider 'local' not configured")
		}
		baseURL = g.catalog.PrimaryBaseURL()
		httpClient = g.catalog.HTTPClient(model)
	case "openai":
		if g.cfg.Providers.OpenAI == nil {
			return "", "", nil, fmt.Errorf("routing provider 'openai' not configured")
		}
		if g.cfg.Providers.OpenAI.APIKey == "" {
			return "", "", nil, fmt.Errorf("routing provider 'openai' requires providers.open_ai.api_key")
		}
		apiKey = g.cfg.Providers.OpenAI.APIKey
		baseURL = g.cfg.Providers.OpenAI.BaseURL
		if baseURL == "" {
			baseURL = providers.DefaultOpenAIBaseURL
		}
		// overlay-backed when the provider is; base URL stays unchanged so
		// TLS rides the overlay end-to-end.
		httpClient = g.openaiHTTPClient
	default:
		return "", "", nil, fmt.Errorf("unknown routing provider '%s' (expected 'local' or 'openai')", provider)
	}

	return baseURL, apiKey, httpClient, nil
}
