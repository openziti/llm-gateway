package client

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/michaelquigley/df/dd"
)

const defaultDoorPort = 8484

// Settings is the client's one file, which its user may write by hand.
type Settings struct {
	Hub          HubSettings
	Door         DoorSettings
	StartAtLogin bool
}

// HubSettings names the hub by its zrok share or, for a hub on the same
// network, by a URL. it stays comparable, so that a change can be noticed.
type HubSettings struct {
	ZrokShareToken string `dd:"zrok_share_token,+secret,+omitempty"`
	BaseURL        string `dd:"base_url,+omitempty"`
	CACert         string `dd:"ca_cert,+omitempty"`
	Key            string `dd:"key,+secret"` // the client's own, for its window; never the door's
}

type DoorSettings struct {
	Port int
}

// loadSettings returns usable settings or an error that says what is missing.
// the error never carries the share's token or the key.
func loadSettings(path string) (*Settings, error) {
	settings := &Settings{Door: DoorSettings{Port: defaultDoorPort}}
	if err := dd.BindYAMLFile(settings, path, dd.Strict()); errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("there are no settings yet at '%s'", path)
	} else if err != nil {
		return nil, fmt.Errorf("read settings: %w", err)
	}
	if err := settings.validate(); err != nil {
		return nil, fmt.Errorf("settings: %w", err)
	}
	return settings, nil
}

func (s *Settings) validate() error {
	if s.Door.Port < 1 || s.Door.Port > 65535 {
		return fmt.Errorf("door.port %d is not a port", s.Door.Port)
	}
	if s.Hub.Key == "" {
		return errors.New("hub.key is missing")
	}
	if strings.ContainsFunc(s.Hub.Key, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return errors.New("hub.key contains whitespace or a control character")
	}
	if s.Hub.ZrokShareToken != "" {
		if s.Hub.BaseURL != "" || s.Hub.CACert != "" {
			return errors.New("hub.zrok_share_token cannot be combined with base_url or ca_cert")
		}
		return nil
	}
	if s.Hub.BaseURL == "" {
		return errors.New("hub.zrok_share_token is missing")
	}
	base, err := url.Parse(s.Hub.BaseURL)
	if err != nil || (base.Scheme != "http" && base.Scheme != "https") || base.Host == "" {
		return errors.New("hub.base_url is not an http or https URL")
	}
	// go's client would turn a user in the URL into an Authorization header,
	// and the door adds none.
	if base.User != nil || base.RawQuery != "" || base.Fragment != "" {
		return errors.New("hub.base_url cannot carry a user, a query, or a fragment")
	}
	if s.Hub.CACert != "" && base.Scheme != "https" {
		return errors.New("hub.ca_cert needs an https base_url")
	}
	return nil
}
