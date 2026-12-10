package gateway

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/openziti/llm-gateway/keys"
	"github.com/openziti/llm-gateway/providers"
)

// writeServerCA writes a TLS test server's certificate as a PEM file, which is
// the authority that server chains to.
func writeServerCA(t *testing.T, server *httptest.Server) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "ca.pem")
	data := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw})
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// writeSelfSigned writes a self-signed certificate for 127.0.0.1 and its key,
// returning their paths.
func writeSelfSigned(t *testing.T) (certPath, keyPath string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "llm-gateway test"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	certPath = filepath.Join(dir, "cert.pem")
	keyPath = filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certPath, keyPath
}

// tlsBackend is an OpenAI-compatible backend served over https with its own
// certificate, which no system trusts, counting the completions that reach it.
func tlsBackend(t *testing.T, models ...string) (*httptest.Server, *countingBackend) {
	t.Helper()
	counts := &countingBackend{}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		counts.requests.Add(1)
		if r.URL.Path == "/v1/models" {
			resp := providers.ModelsResponse{Object: "list"}
			for _, id := range models {
				resp.Data = append(resp.Data, providers.Model{ID: id, Object: "model"})
			}
			json.NewEncoder(w).Encode(resp)
			return
		}
		counts.chats.Add(1)
		var req providers.ChatCompletionRequest
		json.NewDecoder(r.Body).Decode(&req)
		json.NewEncoder(w).Encode(providers.ChatCompletionResponse{ID: "chatcmpl-tls", Model: req.Model})
	}))
	t.Cleanup(server.Close)
	return server, counts
}

func bootFromYAML(t *testing.T, content string) *Gateway {
	t.Helper()
	cfg, err := LoadConfig(writeTestConfig(t, content))
	if err != nil {
		t.Fatalf("LoadConfig() = %v", err)
	}
	g, err := New(cfg)
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	t.Cleanup(g.cleanup)
	return g
}

// the backend's certificate chains to nothing the system trusts, so the
// ca_cert is the only thing that can make a completion reach it.
func TestEndpointTrustsNamedAuthority(t *testing.T) {
	for _, form := range []struct {
		name string
		yaml func(url, trust string) string
	}{
		{"endpoint", func(url, trust string) string {
			return "providers:\n  local:\n    endpoints:\n      - name: box\n        base_url: " + url + "\n        models: [m]\n" + indent(trust, 8)
		}},
		{"single form", func(url, trust string) string {
			return "providers:\n  local:\n    base_url: " + url + "\n    models: [m]\n" + indent(trust, 4)
		}},
	} {
		t.Run(form.name, func(t *testing.T) {
			server, counts := tlsBackend(t, "m")
			trust := "ca_cert: " + writeServerCA(t, server) + "\n"

			trusted := bootFromYAML(t, form.yaml(server.URL, trust))
			if rr := postCompletion(t, trusted, "m", false); rr.Code != http.StatusOK {
				t.Fatalf("with ca_cert: status %d, body %s", rr.Code, rr.Body.String())
			}
			if got := counts.chats.Load(); got != 1 {
				t.Fatalf("with ca_cert: backend saw %d completions, want 1", got)
			}

			untrusted := bootFromYAML(t, form.yaml(server.URL, ""))
			if rr := postCompletion(t, untrusted, "m", false); rr.Code == http.StatusOK {
				t.Fatalf("without ca_cert: status 200, want a failure")
			}
			if got := counts.chats.Load(); got != 1 {
				t.Fatalf("without ca_cert: backend saw %d completions in all, want still 1", got)
			}
		})
	}
}

func indent(s string, n int) string {
	if s == "" {
		return ""
	}
	return strings.Repeat(" ", n) + s
}

// a hosted provider's list is fetched over its own client, so a fetched list
// says the authority was used.
func TestHostedProviderTrustsNamedAuthority(t *testing.T) {
	server, _ := tlsBackend(t, "gpt-test")
	g := bootFromYAML(t, `providers:
  open_ai:
    api_key: sk-test
    base_url: `+server.URL+`
    ca_cert: `+writeServerCA(t, server)+`
`)
	if len(g.hostedLists) != 1 || !g.hostedLists[0].State().Available {
		t.Fatalf("openai list not fetched over the trusting client")
	}
	if g.openaiHTTPClient == nil {
		t.Fatalf("semantic routing would not inherit the trusting client")
	}
}

func TestKeySourceTrustsNamedAuthority(t *testing.T) {
	server, counts := tlsBackend(t)
	g := &Gateway{}
	client, err := g.keySourceHTTPClient(&keys.HTTPSourceConfig{Name: "managed", CACert: writeServerCA(t, server)})
	if err != nil {
		t.Fatalf("keySourceHTTPClient() = %v", err)
	}
	resp, err := client.Get(server.URL + "/v1/keys")
	if err != nil {
		t.Fatalf("GET over trusting client = %v", err)
	}
	resp.Body.Close()
	if _, err := http.DefaultClient.Get(server.URL + "/v1/keys"); err == nil {
		t.Fatalf("the system trusts the test server; the fixture proves nothing")
	}
	if counts.requests.Load() != 1 {
		t.Fatalf("server saw %d requests, want 1", counts.requests.Load())
	}
}

func TestTrustAndTLSBootErrors(t *testing.T) {
	cert, key := writeSelfSigned(t)
	notPEM := filepath.Join(t.TempDir(), "not.pem")
	if err := os.WriteFile(notPEM, []byte("not a certificate"), 0o600); err != nil {
		t.Fatal(err)
	}
	missing := filepath.Join(t.TempDir(), "missing.pem")

	// refused by LoadConfig.
	for _, tt := range []struct {
		name, yaml, want string
	}{
		{"ca_cert with a zrok token", `providers:
  local:
    endpoints:
      - name: box
        zrok_share_token: abc123
        ca_cert: ` + cert + "\n", "providers.local.endpoints[0].ca_cert cannot be used with providers.local.endpoints[0].zrok_share_token"},
		{"ca_cert with an agora tunnel", `agora:
  enabled: true
providers:
  local:
    agora_tunnel: infer
    ca_cert: ` + cert + "\n", "providers.local.ca_cert cannot be used with providers.local.agora_tunnel"},
		{"top-level local ca_cert in multi-endpoint mode", `providers:
  local:
    ca_cert: ` + cert + `
    endpoints:
      - name: box
        base_url: https://10.0.0.1
`, "providers.local.ca_cert is ignored in multi-endpoint mode; move it onto an endpoint"},
		{"hosted ca_cert with no api_key", `providers:
  anthropic:
    ca_cert: ` + cert + "\n", "providers.anthropic.ca_cert is set but providers.anthropic.api_key is empty"},
		{"key source ca_cert with a zrok token", `api_keys:
  enabled: true
  sources:
    - type: http
      base_url: https://keys.internal
      zrok_share_token: abc123
      ca_cert: ` + cert + "\n", "api_keys.sources[0].ca_cert cannot be used with agora_tunnel or zrok_share_token"},
		{"ca_cert on an http endpoint", `providers:
  local:
    endpoints:
      - name: box
        base_url: http://10.0.0.1:8000
        ca_cert: ` + cert + "\n", "providers.local.endpoints[0].ca_cert is set but providers.local.endpoints[0].base_url is not https"},
		{"ca_cert on the single form's default base_url", `providers:
  local:
    ca_cert: ` + cert + "\n", "providers.local.ca_cert is set but providers.local.base_url is not https: it is omitted and defaults to 'http://localhost:11434'"},
		{"key source ca_cert on an http base_url", `api_keys:
  enabled: true
  sources:
    - type: http
      base_url: http://keys.internal
      ca_cert: ` + cert + "\n", "api_keys.sources[0].ca_cert is set but api_keys.sources[0].base_url is not https"},
		{"cert without key", "tls:\n  cert: " + cert + "\n", "tls.cert is set but tls.key is empty"},
		{"key without cert", "tls:\n  key: " + key + "\n", "tls.key is set but tls.cert is empty"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := LoadConfig(writeTestConfig(t, tt.yaml))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("LoadConfig() = %v, want error containing %q", err, tt.want)
			}
		})
	}

	// a hosted provider's omitted base_url defaults to https, so its ca_cert
	// stands.
	t.Run("hosted ca_cert on the default base_url", func(t *testing.T) {
		if _, err := LoadConfig(writeTestConfig(t, "providers:\n  open_ai:\n    api_key: sk-test\n    ca_cert: "+cert+"\n")); err != nil {
			t.Fatalf("LoadConfig() = %v, want nil", err)
		}
	})

	// refused by New, once overrides are applied and files are read.
	for _, tt := range []struct {
		name string
		cfg  *Config
		want string
	}{
		{"tls with no listener", &Config{
			Zrok: &ZrokConfig{Share: &ZrokShareConfig{Enabled: true}},
			TLS:  &TLSConfig{Cert: cert, Key: key},
		}, "tls applies only to the local listener, and none is opened"},
		{"unreadable tls cert", &Config{TLS: &TLSConfig{Cert: missing, Key: key}}, "tls:"},
		{"unreadable ca_cert", &Config{Providers: &ProvidersConfig{
			Local: &LocalConfig{Endpoints: []LocalEndpointConfig{{Name: "box", BaseURL: "https://127.0.0.1:1", CACert: missing}}},
		}}, "providers.local.endpoints[0].ca_cert: read"},
		{"ca_cert holding no PEM", &Config{Providers: &ProvidersConfig{
			OpenAI: &OpenAIConfig{APIKey: "sk-test", CACert: notPEM},
		}}, "providers.open_ai.ca_cert: '" + notPEM + "' holds no PEM certificate"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			g, err := New(tt.cfg)
			if err == nil {
				g.cleanup()
				t.Fatalf("New() = nil, want error containing %q", tt.want)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("New() = %v, want error containing %q", err, tt.want)
			}
		})
	}
}

func TestListenerServesTLS(t *testing.T) {
	cert, key := writeSelfSigned(t)
	g, err := New(&Config{Listen: "127.0.0.1:0", TLS: &TLSConfig{Cert: cert, Key: key}})
	if err != nil {
		t.Fatalf("New() = %v", err)
	}
	t.Cleanup(g.cleanup)

	listener, err := g.listenLocal()
	if err != nil {
		t.Fatalf("listenLocal() = %v", err)
	}
	server := &http.Server{Handler: g.newHandler()}
	go server.Serve(listener)
	t.Cleanup(func() { server.Close() })

	client, err := NewTrustingClient(cert)
	if err != nil {
		t.Fatalf("NewTrustingClient() = %v", err)
	}
	resp, err := client.Get("https://" + listener.Addr().String() + "/health")
	if err != nil {
		t.Fatalf("GET over https = %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /health over https = %d", resp.StatusCode)
	}
	if resp.TLS == nil {
		t.Fatalf("response did not arrive over TLS")
	}
}
