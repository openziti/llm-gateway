package harness

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/michaelquigley/df/dd"
)

const defaultGrace = 2 * time.Minute

type Config struct {
	Listen  string
	TLS     *TLSConfig `dd:"tls"`
	Zrok    *ZrokConfig
	Token   string `dd:"token,+secret"`
	Grace   *time.Duration
	State   string
	Engines []EngineConfig
}

type TLSConfig struct {
	Cert string
	Key  string
}

type ZrokConfig struct {
	Share *ZrokShareConfig
}

type ZrokShareConfig struct {
	Enabled bool
	Mode    string
	Token   string `dd:"token,+secret"`
}

type EngineConfig struct {
	Name    string
	GPUs    []int `dd:"gpus"` // nil takes all host GPUs, empty takes none
	Systemd *SystemdConfig
}

type SystemdConfig struct {
	Units []string
}

func LoadConfig(path string) (*Config, error) {
	cfg, err := dd.NewYAMLFile[Config](path, dd.Strict())
	if err != nil {
		return nil, fmt.Errorf("harness config: %w", err)
	}
	cfg.Token = os.ExpandEnv(cfg.Token)
	if cfg.Zrok != nil && cfg.Zrok.Share != nil {
		share := cfg.Zrok.Share
		if share.Token != "" {
			share.Token = os.ExpandEnv(share.Token)
			if share.Token == "" {
				return nil, fmt.Errorf("zrok.share.token resolves empty")
			}
		}
	}
	if cfg.State == "" {
		cfg.State = "~/.local/state/llm-gateway/harness.json"
	} else {
		cfg.State = os.ExpandEnv(cfg.State)
		if cfg.State == "" {
			return nil, fmt.Errorf("state resolves empty")
		}
	}
	if cfg.State == "~" || strings.HasPrefix(cfg.State, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("expand state path: %w", err)
		}
		cfg.State = filepath.Join(home, strings.TrimPrefix(cfg.State, "~"))
	} else if strings.HasPrefix(cfg.State, "~") {
		return nil, fmt.Errorf("state %q names another account's home; only a leading ~/ is expanded", cfg.State)
	}
	if err := cfg.validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

func (c *Config) validate() error {
	if err := ValidateToken(c.Token); err != nil {
		return err
	}
	if c.Grace != nil && *c.Grace < 0 {
		return fmt.Errorf("grace %s is negative", *c.Grace)
	}
	if c.TLS != nil && c.Listen == "" {
		return fmt.Errorf("harness tls requires listen")
	}
	if c.Listen == "" && !c.ZrokEnabled() {
		return fmt.Errorf("harness requires listen or an enabled zrok share")
	}
	if c.ZrokEnabled() {
		switch mode := c.Zrok.Share.Mode; mode {
		case "", "private":
		case "public":
			return fmt.Errorf("the harness cannot serve on a public zrok share")
		default:
			return fmt.Errorf("unknown zrok.share.mode %q (expected private)", mode)
		}
	}
	seen := make(map[string]bool, len(c.Engines))
	for i, engine := range c.Engines {
		if engine.Name == "" {
			return fmt.Errorf("engines[%d].name is required", i)
		}
		if seen[engine.Name] {
			return fmt.Errorf("duplicate engine %q", engine.Name)
		}
		seen[engine.Name] = true
		if engine.Systemd == nil || len(engine.Systemd.Units) == 0 {
			return fmt.Errorf("engine %q requires systemd.units", engine.Name)
		}
		for _, index := range engine.GPUs {
			if index < 0 {
				return fmt.Errorf("engine %q has negative GPU index %d", engine.Name, index)
			}
		}
		for _, unit := range engine.Systemd.Units {
			// systemctl accepts options and globs in this position. each entry
			// must identify one literal unit.
			if unit == "" || strings.HasPrefix(unit, "-") || strings.ContainsAny(unit, "*?[]/ \t\r\n") {
				return fmt.Errorf("engine %q: invalid systemd unit %q", engine.Name, unit)
			}
		}
	}
	return nil
}

// ValidateToken refuses a harness token that is missing, or that no request
// could carry: http trims a header's trailing whitespace and forbids control
// characters in it. the hub holds its copy of the token to the same rule.
func ValidateToken(token string) error {
	if token == "" {
		return fmt.Errorf("harness token is required")
	}
	if strings.TrimRight(token, " \t") != token ||
		strings.ContainsFunc(token, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
		return fmt.Errorf("harness token ends in whitespace or contains a control character")
	}
	return nil
}

func (c *Config) ZrokEnabled() bool {
	return c.Zrok != nil && c.Zrok.Share != nil && c.Zrok.Share.Enabled
}
