package client

import (
	"time"

	"github.com/openziti/llm-gateway/build"
)

// windowState is what the client alone knows, for its window. the key and the
// share's token are no part of it.
type windowState struct {
	State         State
	Detail        string
	HubAnswer     int `dd:"hub_answer,+omitempty"` // the status code, when the key is refused
	Name          string
	Level         string
	Models        []string
	HubVersion    string
	ClientVersion string
	ZrokEnabled   bool
	Door          windowDoor
	Settings      windowSettings
}

type windowDoor struct {
	URL      string `dd:"url"`
	Requests []windowDoorRequest
}

type windowDoorRequest struct {
	At        time.Time
	Method    string
	Path      string
	Status    int
	Ended     string
	DurationS float64
}

// windowSettings is what a page may read of the settings, and change.
type windowSettings struct {
	Configured        bool
	DesktopSupported  bool
	DesktopIntegrated bool
	StartAtLogin      bool
}

func (s *windowServer) state() *windowState {
	now := s.hub.read()
	out := &windowState{
		State:         now.State,
		Detail:        now.Detail,
		HubAnswer:     now.Answer,
		Models:        []string{},
		ClientVersion: build.Version,
		Door:          windowDoor{URL: "http://" + s.door.address + "/v1", Requests: []windowDoorRequest{}},
	}
	if who := now.WhoAmI; who != nil {
		out.Name, out.Level, out.HubVersion = who.Name, who.Level, who.Version
		out.Models = append(out.Models, who.Models...)
	}
	// either failing is a state of its own, which the detail explains.
	if enabled, err := s.hub.zrok.enabled(); err == nil {
		out.ZrokEnabled = enabled
	}
	out.Settings = s.readSettings()
	for _, request := range s.door.requests() {
		out.Door.Requests = append(out.Door.Requests, windowDoorRequest{
			At:        request.At,
			Method:    request.Method,
			Path:      request.Path,
			Status:    request.Status,
			Ended:     request.Ended,
			DurationS: request.Duration.Seconds(),
		})
	}
	return out
}

func (s *windowServer) readSettings() windowSettings {
	// settings are replaced whole. a state read can proceed while setup calls zrok.
	var out windowSettings
	if settings, err := loadSettings(s.hub.settingsPath); err == nil {
		out.Configured = true
		out.StartAtLogin = settings.StartAtLogin
	}
	if s.desktop != nil {
		out.DesktopSupported = true
		out.DesktopIntegrated = s.desktop.Integrated()
	}
	return out
}
