package keys

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestParseLevel(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want Level
		err  bool
	}{
		{"", LevelConsumer, false},
		{"consumer", LevelConsumer, false},
		{"read-only", LevelReadOnly, false},
		{"root", LevelRoot, false},
		{"Root", LevelConsumer, true},
		{"readonly", LevelConsumer, true},
		{"admin", LevelConsumer, true},
	} {
		got, err := ParseLevel(tt.in)
		if (err != nil) != tt.err || got != tt.want {
			t.Errorf("ParseLevel(%q) = %v, %v; want %v, error %v", tt.in, got, err, tt.want, tt.err)
		}
		if err == nil && tt.in != "" && got.String() != tt.in {
			t.Errorf("Level(%q).String() = %q", tt.in, got.String())
		}
	}
}

// a config entry's level reaches the record through the strict bind and the
// config source; an omitted one is a consumer, and an unknown one fails boot.
func TestConfigEntryLevel(t *testing.T) {
	bind := func(t *testing.T, level any) (*Store, error) {
		t.Helper()
		entry := map[string]any{"name": "michael", "key": "sk-owner"}
		if level != nil {
			entry["level"] = level
		}
		cfg, err := BindConfig(map[string]any{"enabled": true, "keys": []any{entry}})
		if err != nil {
			return nil, err
		}
		store, err := NewStoreFromConfig(cfg, nil)
		if err == nil {
			t.Cleanup(func() { store.Close() })
		}
		return store, err
	}

	for level, want := range map[string]Level{"root": LevelRoot, "read-only": LevelReadOnly, "consumer": LevelConsumer} {
		store, err := bind(t, level)
		if err != nil {
			t.Fatalf("level %q: %v", level, err)
		}
		if record, ok := store.Lookup("sk-owner"); !ok || record.Level != want {
			t.Errorf("level %q: record = %+v, want %v", level, record, want)
		}
	}

	store, err := bind(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	if record, _ := store.Lookup("sk-owner"); record.Level != LevelConsumer {
		t.Errorf("omitted level = %v, want consumer", record.Level)
	}

	if _, err := bind(t, "owner"); err == nil || !strings.Contains(err.Error(), "api_keys.keys[0].level") || !strings.Contains(err.Error(), "'owner'") {
		t.Errorf("unknown level = %v, want a boot error naming the field and the value", err)
	}
}

// a remote key source cannot mint an elevated key: a record carrying a level
// is an unknown field, and the whole contribution is refused at load.
func TestSourceRecordCannotCarryALevel(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "keys.yaml")
		writeKeyFile(t, path, keyFile("mallory", "sk-mallory")+"    level: root\n")
		cfg := &Config{Enabled: true, Sources: dynamics(&FileSourceConfig{Name: "managed", Path: path, PollInterval: time.Hour})}
		if _, err := NewStoreFromConfig(cfg, nil); err == nil || !strings.Contains(err.Error(), "level") {
			t.Fatalf("NewStoreFromConfig() = %v, want the record refused for its level field", err)
		}
	})

	t.Run("http", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Write([]byte(`{"version":1,"count":1,"keys":[{"name":"mallory","key":"sk-mallory","level":"root"}]}`))
		}))
		defer server.Close()
		cfg := &Config{Enabled: true, Sources: dynamics(&HTTPSourceConfig{
			Name: "managed", BaseURL: server.URL, PollInterval: time.Hour, Timeout: time.Second,
		})}
		_, err := NewStoreFromConfig(cfg, func(*HTTPSourceConfig) (*http.Client, error) { return server.Client(), nil })
		if err == nil || !strings.Contains(err.Error(), "level") {
			t.Fatalf("NewStoreFromConfig() = %v, want the record refused for its level field", err)
		}
	})

	t.Run("a record that loads is a consumer", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "keys.yaml")
		writeKeyFile(t, path, keyFile("guest", "sk-guest"))
		cfg := &Config{Enabled: true, Sources: dynamics(&FileSourceConfig{Name: "managed", Path: path, PollInterval: time.Hour})}
		store, err := NewStoreFromConfig(cfg, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { store.Close() })
		if record, ok := store.Lookup("sk-guest"); !ok || record.Level != LevelConsumer {
			t.Errorf("source record = %+v, want a consumer", record)
		}
	})
}
