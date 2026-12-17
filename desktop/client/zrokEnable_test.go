package client

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openziti/zrok/v2/environment"
)

// the real calls, against a stand-in for zrok's service.
func TestEnableZrok(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("ZROK2_API_ENDPOINT", "")
	var asked []string
	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked = append(asked, r.URL.Path+" "+r.Header.Get("X-TOKEN"))
		w.Header().Set("Content-Type", "application/zrok.v1+json")
		switch {
		case r.URL.Path == "/api/v2/clientVersionCheck":
		case r.URL.Path == "/api/v2/enable" && r.Header.Get("X-TOKEN") == "good":
			w.WriteHeader(http.StatusCreated)
			fmt.Fprint(w, `{"identity":"abc","cfg":"{\"id\":1}"}`)
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	defer service.Close()
	zrok := gatewayZrokOps{}

	if err := zrok.enable("bad", service.URL); !accountRefused(err) {
		t.Fatalf("a refused token gave %v", err)
	}
	if enabled, err := zrok.enabled(); err != nil || enabled {
		t.Fatalf("enabled = %v, %v after a refusal", enabled, err)
	}
	// the next attempt may be for the usual service.
	if address, err := zrok.service(); err != nil || address == service.URL {
		t.Fatalf("a failed attempt left the service at '%s', %v", address, err)
	}

	if err := zrok.enable("good", service.URL); err != nil {
		t.Fatal(err)
	}
	if enabled, err := zrok.enabled(); err != nil || !enabled {
		t.Fatalf("enabled = %v, %v", enabled, err)
	}
	if address, err := zrok.service(); err != nil || address != service.URL {
		t.Fatalf("enabled on '%s', %v", address, err)
	}
	root, err := environment.LoadRoot()
	if err != nil {
		t.Fatal(err)
	}
	if env := root.Environment(); env.AccountToken != "good" || env.ZitiIdentity != "abc" {
		t.Fatalf("environment = %+v", env)
	}
	identity, err := os.ReadFile(filepath.Join(home, ".zrok2", "identities", "environment.json"))
	if err != nil || string(identity) != `{"id":1}` {
		t.Fatalf("identity = %s, %v", identity, err)
	}
	if got := strings.Join(asked, "\n"); strings.Contains(got, "clientVersionCheck good") {
		t.Fatalf("the token went out with the version check: %s", got)
	}

	if err := zrok.enable("good", ""); err == nil {
		t.Fatal("a machine already enabled was enabled again")
	}
}
