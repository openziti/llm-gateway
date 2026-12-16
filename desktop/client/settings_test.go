package client

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSettings(t *testing.T) {
	for _, tc := range []struct {
		name, content, wantErr string
	}{
		{"a share", shareSetup, ""},
		{"everything", shareSetup + "door: {port: 9000}\nstart_at_login: true\n", ""},
		{"a url", "hub: {base_url: 'https://hub.lan:8443', ca_cert: /ca.pem, key: k}", ""},
		{"nothing", "", "settings"},
		{"a misspelled field", "hub: {share_token: s, key: k}", "share_token"},
		{"no key", "hub: {zrok_share_token: s}", "hub.key is missing"},
		{"no hub", "hub: {key: k}", "hub.zrok_share_token is missing"},
		{"a key with a newline", "hub: {zrok_share_token: s, key: \"k\\n\"}", "whitespace"},
		{"both a share and a url", "hub: {zrok_share_token: s, base_url: 'http://hub', key: k}", "cannot be combined"},
		{"not a url", "hub: {base_url: 'hub:8080', key: k}", "not an http or https URL"},
		{"a url that would add a key", "hub: {base_url: 'http://u:p@hub', key: k}", "cannot carry a user"},
		{"an authority for plain http", "hub: {base_url: 'http://hub', ca_cert: /ca.pem, key: k}", "needs an https"},
		{"port zero", shareSetup + "door: {port: 0}", "not a port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "settings.yaml")
			if err := os.WriteFile(path, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}
			settings, err := loadSettings(path)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatal(err)
				}
				if want := map[bool]int{true: 9000, false: defaultDoorPort}[tc.name == "everything"]; settings.Door.Port != want {
					t.Fatalf("door.port = %d, want %d", settings.Door.Port, want)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestHubURLKeepsThePathAsItCame(t *testing.T) {
	hub := &hubTransport{base: mustParse(t, "http://hub:8080/behind/")}
	for _, target := range []string{"/v1/models", "/v1/files/a%2Fb?x=1&y=%20", "/v1/models?"} {
		if got := hub.urlFor(mustParse(t, target)).String(); got != "http://hub:8080/behind"+target {
			t.Errorf("%s became %s", target, got)
		}
	}
}
