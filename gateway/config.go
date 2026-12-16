package gateway

import (
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/michaelquigley/df/dd"
	"github.com/openziti/llm-gateway/agora"
	"github.com/openziti/llm-gateway/harness"
	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
	"github.com/openziti/llm-gateway/routing"
)

type Config struct {
	Listen    string
	Zrok      *ZrokConfig
	Agora     *agora.Config
	Providers *ProvidersConfig
	Routing   *routing.RoutingConfig
	Metrics   *MetricsConfig
	APIKeys   *keys.Config
	Tracing   *TracingConfig
	TLS       *TLSConfig `dd:"tls"`
	Harnesses []HarnessConfig
}

// HarnessConfig is one inference host's harness, which the hub dials at a
// base_url or over a zrok share. the two share a token on either.
type HarnessConfig struct {
	Name           string
	BaseURL        string
	ZrokShareToken string
	CACert         string `dd:"ca_cert"`
	Token          string `dd:"token,+secret"`
}

// TLSConfig serves the local listener over https. it does not apply to the
// zrok and agora listeners, where the overlay encrypts and identifies both
// ends.
type TLSConfig struct {
	Cert string
	Key  string
}

type TracingConfig struct {
	Enabled          bool
	MaxContentLength int // max characters per message content (default: 200)
}

type ZrokConfig struct {
	Share *ZrokShareConfig
}

type ZrokShareConfig struct {
	Enabled      bool
	Mode         string   // public or private (default: private)
	Token        string   // existing persistent share token (private shares only)
	AccessGrants []string // zrok accounts that may access a share the gateway creates
}

type ProvidersConfig struct {
	OpenAI    *OpenAIConfig
	Anthropic *AnthropicConfig
	Local     *LocalConfig
}

type OpenAIConfig struct {
	APIKey         string
	BaseURL        string
	ZrokShareToken string
	AgoraTunnel    string
	CACert         string `dd:"ca_cert"`
}

type AnthropicConfig struct {
	APIKey         string
	BaseURL        string
	ZrokShareToken string
	AgoraTunnel    string
	CACert         string `dd:"ca_cert"`
}

type LocalConfig struct {
	BaseURL        string
	ZrokShareToken string
	AgoraTunnel    string
	CACert         string   `dd:"ca_cert"`
	Models         []string // single form: declares the pool of one
	Endpoints      []LocalEndpointConfig
	HealthCheck    *HealthCheckConfig
}

type LocalEndpointConfig struct {
	Name           string
	BaseURL        string
	ZrokShareToken string
	AgoraTunnel    string
	CACert         string `dd:"ca_cert"`
	Weight         int
	Models         []string // nil: discovered; non-nil: declared
	Harness        string   // with engine: the engine behind this endpoint
	Engine         string
}

type HealthCheckConfig struct {
	IntervalSeconds int
	TimeoutSeconds  int
}

type MetricsConfig struct {
	Enabled bool
}

type rawConfigDocument struct {
	Fields map[string]any `dd:",+extra"`
}

func LoadConfig(path string) (*Config, error) {
	raw, err := dd.NewYAMLFile[rawConfigDocument](path)
	if err != nil {
		return nil, err
	}

	var keyConfig *keys.Config
	if value, exists := raw.Fields["api_keys"]; exists && value != nil {
		block, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("api_keys: expected mapping")
		}
		keyConfig, err = keys.BindConfig(block)
		if err != nil {
			return nil, err
		}
	}
	// api_keys has already passed its strict subsystem bind. keep the main
	// config's forgiving bind from decoding it a second, weaker way.
	delete(raw.Fields, "api_keys")

	cfg := &Config{}
	if err := dd.Merge(cfg, raw.Fields); err != nil {
		return nil, err
	}
	cfg.APIKeys = keyConfig
	// resolve agora env vars + integration file before any agora field is read.
	if err := agora.ResolveConfig(cfg.Agora); err != nil {
		return nil, err
	}
	if err := keys.ResolveConfig(cfg.APIKeys); err != nil {
		return nil, err
	}
	if err := keys.Validate(cfg.APIKeys); err != nil {
		return nil, err
	}
	if err := cfg.expandEnv(); err != nil {
		return nil, err
	}
	cfg.normalize()
	if err := cfg.validateAgora(); err != nil {
		return nil, err
	}
	if err := cfg.validateProviders(); err != nil {
		return nil, err
	}
	if err := cfg.validateHarnesses(); err != nil {
		return nil, err
	}
	if err := cfg.validateTLS(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// expandEnv resolves ${VAR} references in gateway-owned provider fields once at
// load. subsystem-owned fields are resolved by their own ResolveConfig function
// from LoadConfig so downstream gates still see one settled value.
func (c *Config) expandEnv() error {
	expand := func(field string, value *string) error {
		if *value == "" {
			return nil
		}
		expanded := os.ExpandEnv(*value)
		if expanded == "" {
			return fmt.Errorf("%s resolves empty (unset environment variable?)", field)
		}
		*value = expanded
		return nil
	}

	if c.Providers != nil {
		if p := c.Providers.OpenAI; p != nil {
			if err := expand("providers.open_ai.api_key", &p.APIKey); err != nil {
				return err
			}
			if err := expand("providers.open_ai.base_url", &p.BaseURL); err != nil {
				return err
			}
		}
		if p := c.Providers.Anthropic; p != nil {
			if err := expand("providers.anthropic.api_key", &p.APIKey); err != nil {
				return err
			}
			if err := expand("providers.anthropic.base_url", &p.BaseURL); err != nil {
				return err
			}
		}
		if l := c.Providers.Local; l != nil {
			if err := expand("providers.local.base_url", &l.BaseURL); err != nil {
				return err
			}
			for i := range l.Endpoints {
				field := fmt.Sprintf("providers.local.endpoints[%d].base_url", i)
				if err := expand(field, &l.Endpoints[i].BaseURL); err != nil {
					return err
				}
			}
		}
	}

	for i := range c.Harnesses {
		h := &c.Harnesses[i]
		if err := expand(fmt.Sprintf("harnesses[%d].token", i), &h.Token); err != nil {
			return err
		}
		if err := expand(fmt.Sprintf("harnesses[%d].base_url", i), &h.BaseURL); err != nil {
			return err
		}
	}

	return nil
}

// normalize trims whitespace from agora tunnel names so the provider init
// gates and collectAgoraTunnels read identical values.
func (c *Config) normalize() {
	if c.Providers == nil {
		return
	}
	if p := c.Providers.OpenAI; p != nil {
		p.AgoraTunnel = strings.TrimSpace(p.AgoraTunnel)
	}
	if p := c.Providers.Anthropic; p != nil {
		p.AgoraTunnel = strings.TrimSpace(p.AgoraTunnel)
	}
	if l := c.Providers.Local; l != nil {
		l.AgoraTunnel = strings.TrimSpace(l.AgoraTunnel)
		for i := range l.Endpoints {
			l.Endpoints[i].AgoraTunnel = strings.TrimSpace(l.Endpoints[i].AgoraTunnel)
		}
	}
}

// validateProviders enforces that an explicitly configured overlay transport on
// a cloud provider can actually be honored: the provider only initializes with
// an API key, so an overlay without one would silently evaporate. runs after
// expandEnv, so the key values here are already resolved.
func (c *Config) validateProviders() error {
	if c.Providers == nil {
		return nil
	}
	check := func(name, apiKey, zrokToken, agoraTunnel, caCert string) error {
		if apiKey != "" {
			return nil
		}
		if agoraTunnel != "" {
			return fmt.Errorf("providers.%s.agora_tunnel is set but providers.%s.api_key is empty", name, name)
		}
		if zrokToken != "" {
			return fmt.Errorf("providers.%s.zrok_share_token is set but providers.%s.api_key is empty", name, name)
		}
		if caCert != "" {
			return fmt.Errorf("providers.%s.ca_cert is set but providers.%s.api_key is empty", name, name)
		}
		return nil
	}
	if p := c.Providers.OpenAI; p != nil {
		if err := check("open_ai", p.APIKey, p.ZrokShareToken, p.AgoraTunnel, p.CACert); err != nil {
			return err
		}
		if err := validateTrust("providers.open_ai", p.BaseURL, providers.DefaultOpenAIBaseURL, p.CACert, p.ZrokShareToken, p.AgoraTunnel); err != nil {
			return err
		}
	}
	if p := c.Providers.Anthropic; p != nil {
		if err := check("anthropic", p.APIKey, p.ZrokShareToken, p.AgoraTunnel, p.CACert); err != nil {
			return err
		}
		if err := validateTrust("providers.anthropic", p.BaseURL, providers.DefaultAnthropicBaseURL, p.CACert, p.ZrokShareToken, p.AgoraTunnel); err != nil {
			return err
		}
	}
	// multi-endpoint mode reads only per-endpoint transports; a top-level
	// overlay on the local block would be silently ignored.
	if l := c.Providers.Local; l != nil && len(l.Endpoints) > 0 {
		if l.AgoraTunnel != "" {
			return fmt.Errorf("providers.local.agora_tunnel is ignored in multi-endpoint mode; move it onto an endpoint")
		}
		if l.ZrokShareToken != "" {
			return fmt.Errorf("providers.local.zrok_share_token is ignored in multi-endpoint mode; move it onto an endpoint")
		}
		if l.Models != nil {
			return fmt.Errorf("providers.local.models is ignored in multi-endpoint mode; move it onto an endpoint")
		}
		if l.BaseURL != "" {
			return fmt.Errorf("providers.local.base_url is ignored in multi-endpoint mode; move it onto an endpoint")
		}
		if l.CACert != "" {
			return fmt.Errorf("providers.local.ca_cert is ignored in multi-endpoint mode; move it onto an endpoint")
		}
		for i, ep := range l.Endpoints {
			if err := validateTrust(fmt.Sprintf("providers.local.endpoints[%d]", i), ep.BaseURL, providers.DefaultLocalBaseURL, ep.CACert, ep.ZrokShareToken, ep.AgoraTunnel); err != nil {
				return err
			}
		}
	} else if l != nil {
		if err := validateTrust("providers.local", l.BaseURL, providers.DefaultLocalBaseURL, l.CACert, l.ZrokShareToken, l.AgoraTunnel); err != nil {
			return err
		}
	}
	if err := c.validateLocalCatalog(); err != nil {
		return err
	}

	// a written base_url the gateway cannot dial is configuration it cannot
	// honor. deferring it to the request path starts the gateway reporting
	// healthy while every affected call fails.
	if p := c.Providers.OpenAI; p != nil {
		if err := validateBaseURL("providers.open_ai.base_url", p.BaseURL); err != nil {
			return err
		}
	}
	if p := c.Providers.Anthropic; p != nil {
		if err := validateBaseURL("providers.anthropic.base_url", p.BaseURL); err != nil {
			return err
		}
	}
	if l := c.Providers.Local; l != nil {
		if err := validateBaseURL("providers.local.base_url", l.BaseURL); err != nil {
			return err
		}
		for i := range l.Endpoints {
			field := fmt.Sprintf("providers.local.endpoints[%d].base_url", i)
			if err := validateBaseURL(field, l.Endpoints[i].BaseURL); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateLocalCatalog enforces what the catalog keys on: every endpoint has a
// name no other endpoint has, and a models declaration names at least one
// model, each by a non-empty id. an omitted models list means discovery; an
// empty one would declare an endpoint that serves nothing.
func (c *Config) validateLocalCatalog() error {
	l := c.Providers.Local
	if l == nil {
		return nil
	}
	if len(l.Endpoints) == 0 {
		return validateModels("providers.local.models", l.Models)
	}
	names := make(map[string]int, len(l.Endpoints))
	for i, ep := range l.Endpoints {
		name := strings.TrimSpace(ep.Name)
		if name == "" {
			return fmt.Errorf("providers.local.endpoints[%d].name is required", i)
		}
		if first, dup := names[name]; dup {
			return fmt.Errorf("providers.local.endpoints[%d].name '%s' is already used by providers.local.endpoints[%d]", i, name, first)
		}
		names[name] = i
		if err := validateModels(fmt.Sprintf("providers.local.endpoints[%d].models", i), ep.Models); err != nil {
			return err
		}
	}
	return nil
}

func validateModels(field string, models []string) error {
	if models == nil {
		return nil
	}
	if len(models) == 0 {
		return fmt.Errorf("%s is empty; omit it to discover the endpoint's models, or name at least one", field)
	}
	for i, id := range models {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("%s[%d] is empty", field, i)
		}
	}
	return nil
}

// validateTrust refuses a ca_cert the site would never consult: over an
// overlay, which identifies the far end, and against a base_url that is not
// https, including a default one.
func validateTrust(site, baseURL, defaultBaseURL, caCert, zrokToken, agoraTunnel string) error {
	if caCert == "" {
		return nil
	}
	if agoraTunnel != "" {
		return fmt.Errorf("%s.ca_cert cannot be used with %s.agora_tunnel; the tunnel identifies the far end", site, site)
	}
	if zrokToken != "" {
		return fmt.Errorf("%s.ca_cert cannot be used with %s.zrok_share_token; the share identifies the far end", site, site)
	}
	if baseURL == "" {
		if !isHTTPS(defaultBaseURL) {
			return fmt.Errorf("%s.ca_cert is set but %s.base_url is not https: it is omitted and defaults to '%s'", site, site, defaultBaseURL)
		}
		return nil
	}
	if !isHTTPS(baseURL) {
		return fmt.Errorf("%s.ca_cert is set but %s.base_url is not https", site, site)
	}
	return nil
}

// validateHarnesses checks each harness the hub is to dial, and each endpoint's
// link to an engine behind one. whether the harness knows that engine can only
// be learned from it, and it may be down now.
func (c *Config) validateHarnesses() error {
	names := make(map[string]int, len(c.Harnesses))
	for i, h := range c.Harnesses {
		site := fmt.Sprintf("harnesses[%d]", i)
		if strings.TrimSpace(h.Name) == "" {
			return fmt.Errorf("%s.name is required", site)
		}
		if first, dup := names[h.Name]; dup {
			return fmt.Errorf("%s.name '%s' is already used by harnesses[%d]", site, h.Name, first)
		}
		names[h.Name] = i
		if err := harness.ValidateToken(h.Token); err != nil {
			return fmt.Errorf("%s.token: %w", site, err)
		}
		if (h.BaseURL == "") == (h.ZrokShareToken == "") {
			return fmt.Errorf("%s requires exactly one of base_url and zrok_share_token", site)
		}
		if err := validateTrust(site, h.BaseURL, "", h.CACert, h.ZrokShareToken, ""); err != nil {
			return err
		}
		if err := validateBaseURL(site+".base_url", h.BaseURL); err != nil {
			return err
		}
	}
	if c.Providers == nil || c.Providers.Local == nil {
		return nil
	}
	for i, ep := range c.Providers.Local.Endpoints {
		site := fmt.Sprintf("providers.local.endpoints[%d]", i)
		switch {
		case ep.Harness == "" && ep.Engine == "":
			continue
		case ep.Harness == "":
			return fmt.Errorf("%s.engine is set but %s.harness is empty", site, site)
		case ep.Engine == "":
			return fmt.Errorf("%s.harness is set but %s.engine is empty", site, site)
		}
		if _, declared := names[ep.Harness]; !declared {
			return fmt.Errorf("%s.harness '%s' is not declared under harnesses", site, ep.Harness)
		}
		if ep.Models == nil {
			return fmt.Errorf("%s is linked to an engine and must declare its models", site)
		}
	}
	return nil
}

// refusePublicShare refuses to serve a hub that has harnesses on a public zrok
// share, since control is offered on the same door. an existing share's mode
// is asked of zrok.
func (c *Config) refusePublicShare(requirePrivate func(token string) error) error {
	if len(c.Harnesses) == 0 || c.Zrok == nil || c.Zrok.Share == nil || !c.Zrok.Share.Enabled {
		return nil
	}
	if c.Zrok.Share.Mode == "public" {
		return fmt.Errorf("zrok.share.mode 'public' cannot be used with harnesses configured; use a private share")
	}
	if token := c.Zrok.Share.Token; token != "" {
		if err := requirePrivate(token); err != nil {
			return fmt.Errorf("zrok.share.token, with harnesses configured: %w", err)
		}
	}
	return nil
}

// validateAccessGrants refuses access_grants beside a share token. the gateway
// did not create that share and cannot grant anyone access to it.
func (c *Config) validateAccessGrants() error {
	if c.Zrok == nil || c.Zrok.Share == nil || !c.Zrok.Share.Enabled {
		return nil
	}
	if c.Zrok.Share.Token != "" && len(c.Zrok.Share.AccessGrants) > 0 {
		return fmt.Errorf("zrok.share.access_grants cannot be used with zrok.share.token; grant access to an existing share with 'zrok2 modify share'")
	}
	return nil
}

func isHTTPS(value string) bool {
	parsed, err := url.Parse(value)
	return err == nil && strings.EqualFold(parsed.Scheme, "https")
}

// validateTLS requires the listener's certificate and key together. whether a
// listener is opened to use them is known only after CLI overrides, so New
// checks that.
func (c *Config) validateTLS() error {
	if c.TLS == nil {
		return nil
	}
	switch {
	case c.TLS.Cert == "" && c.TLS.Key == "":
		return fmt.Errorf("tls requires tls.cert and tls.key")
	case c.TLS.Cert == "":
		return fmt.Errorf("tls.key is set but tls.cert is empty")
	case c.TLS.Key == "":
		return fmt.Errorf("tls.cert is set but tls.key is empty")
	}
	return nil
}

// LocalListenerEnabled reports whether Run opens the local TCP listener: when
// listen is set explicitly, or as the fallback when no overlay serves.
func (c *Config) LocalListenerEnabled() bool {
	zrokEnabled := c.Zrok != nil && c.Zrok.Share != nil && c.Zrok.Share.Enabled
	return c.Listen != "" || (!zrokEnabled && !c.AgoraServeEnabled())
}

// validateBaseURL accepts an empty value as "not configured" and otherwise
// requires an absolute HTTP(S) URL with a host, matching what the key
// subsystem requires of a source base_url.
func validateBaseURL(field, value string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Host == "" ||
		(!strings.EqualFold(parsed.Scheme, "http") && !strings.EqualFold(parsed.Scheme, "https")) {
		return fmt.Errorf("%s must be an absolute HTTP(S) URL", field)
	}
	return nil
}

// AgoraServeEnabled reports whether the gateway should serve its handler over
// an agora tunnel.
func (c *Config) AgoraServeEnabled() bool {
	return c != nil && c.Agora != nil && c.Agora.Enabled && agora.ServeEnabled(c.Agora)
}

// AgoraPublishEnabled reports whether the gateway should publish a catalog
// advertisement. publishing requires serving in this iteration: a dial-only
// gateway never publishes an advertisement whose name points at a front-door
// tunnel it does not bind.
func (c *Config) AgoraPublishEnabled() bool {
	return c.AgoraServeEnabled() && agora.AdvertisementPublish(c.Agora)
}

// collectAgoraTunnels returns the unique, trimmed agora_tunnel names for only
// the providers, endpoints, and key sources their init paths will construct —
// no phantom attachments.
func collectAgoraTunnels(cfg *Config) []string {
	if cfg == nil {
		return nil
	}
	seen := map[string]struct{}{}
	var tunnels []string
	add := func(name string) {
		name = strings.TrimSpace(name)
		if name == "" {
			return
		}
		if _, ok := seen[name]; ok {
			return
		}
		seen[name] = struct{}{}
		tunnels = append(tunnels, name)
	}

	if cfg.Providers != nil {
		if p := cfg.Providers.OpenAI; p != nil && p.APIKey != "" {
			add(p.AgoraTunnel)
		}
		if p := cfg.Providers.Anthropic; p != nil && p.APIKey != "" {
			add(p.AgoraTunnel)
		}
		if l := cfg.Providers.Local; l != nil {
			if len(l.Endpoints) > 0 {
				for _, ep := range l.Endpoints {
					add(ep.AgoraTunnel)
				}
			} else {
				add(l.AgoraTunnel)
			}
		}
	}
	if cfg.APIKeys != nil && cfg.APIKeys.Enabled {
		for _, dynamic := range cfg.APIKeys.Sources {
			if source, ok := dynamic.(*keys.HTTPSourceConfig); ok {
				add(source.AgoraTunnel)
			}
		}
	}
	return tunnels
}

// validateAgora enforces the fail-fast preconditions that keep per-site
// agora_tunnel values and agora.serve.enabled meaningful: each requires the
// agora subsystem, and an explicit publish request requires serving.
func (c *Config) validateAgora() error {
	// (a) dial side — a per-site agora_tunnel is meaningless without the subsystem.
	if len(collectAgoraTunnels(c)) > 0 && (c.Agora == nil || !c.Agora.Enabled) {
		return fmt.Errorf("agora_tunnel set on a provider, endpoint, or key source requires agora.enabled: true")
	}
	// (b) serve side (symmetric) — serve.enabled without enabled would silently
	// fall back to the plaintext local listener.
	if c.Agora != nil && c.Agora.Serve != nil && c.Agora.Serve.Enabled && !c.Agora.Enabled {
		return fmt.Errorf("agora.serve.enabled requires agora.enabled: true")
	}
	// (c) explicit publish: true without serve — honor the request loudly, not
	// silently. an explicit false is an opt-out and needs no serve.
	if agora.PublishExplicit(c.Agora) && agora.AdvertisementPublish(c.Agora) && !c.AgoraServeEnabled() {
		return fmt.Errorf("agora.advertisement.publish requires agora.serve.enabled in this iteration")
	}
	return nil
}
