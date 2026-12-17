package client

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"

	"github.com/michaelquigley/df/dd"
	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/providers"
)

// Desktop applies the window's desktop settings on a supported platform.
type Desktop interface {
	Integrated() bool
	SetIntegrated(bool) error
	SetStartAtLogin(bool) error
}

// windowServer is what the client's window talks to: the page, the client's own
// state and settings, and the hub's status and control with the client's key.
// it is closed to web pages from elsewhere, and not to other programs on the
// same machine.
type windowServer struct {
	hub     *connection
	door    *door
	relay   *hubRelay
	address string
	mux     *http.ServeMux
	desktop Desktop

	settingsMu sync.Mutex // one change to the settings, or to zrok, at a time
}

func newWindowServer(hub *connection, door *door, address string, page http.Handler) *windowServer {
	s := &windowServer{hub: hub, door: door, relay: newHubRelay(hub), address: address, mux: http.NewServeMux()}
	s.mux.HandleFunc("GET /api/state", s.handleState)
	s.mux.HandleFunc("POST /api/setup", s.handleSetup)
	s.mux.HandleFunc("POST /api/settings", s.handleSettings)
	for _, route := range []string{"snapshot", "window", "requests", "actions"} {
		s.mux.HandleFunc("GET "+relayPrefix+route, s.relay.read)
	}
	s.mux.HandleFunc("POST "+relayPrefix+"hosts/", s.relay.control)
	s.mux.HandleFunc("/api/", providers.HandleNotFound)
	s.mux.Handle("/", page)
	return s
}

func (s *windowServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if reason := refuseForeign(r, s.address); reason != "" {
		providers.WriteError(w, providers.NewAPIError(reason, providers.ErrorTypePermission), http.StatusForbidden)
		return
	}
	// a page from elsewhere could otherwise frame this one and borrow a click.
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
	s.mux.ServeHTTP(w, r)
}

func (s *windowServer) handleState(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	if err := dd.UnbindJSONWriter(s.state(), w); err != nil {
		dl.Errorf("writing the window's state: %v", err)
	}
}

// setupRequest is what the owner hands out, and the account's token where the
// machine is not enabled yet. a share token or a key left empty keeps the one
// already saved.
type setupRequest struct {
	ZrokShareToken   string `dd:"zrok_share_token,+secret"`
	Key              string `dd:"key,+secret"`
	ZrokAccountToken string `dd:"zrok_account_token,+secret"`
	ZrokService      string `dd:"zrok_service"`
}

// handleSetup enables the machine if it has to, then saves the settings. the
// account's token goes to zrok and into zrok's own environment, nowhere else.
func (s *windowServer) handleSetup(w http.ResponseWriter, r *http.Request) {
	var request setupRequest
	if !readRequest(w, r, &request) {
		return
	}
	// pasted values bring whitespace with them.
	for _, value := range []*string{&request.ZrokShareToken, &request.Key, &request.ZrokAccountToken, &request.ZrokService} {
		*value = strings.TrimSpace(*value)
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()

	settings, err := loadSettings(s.hub.settingsPath)
	if err != nil {
		settings = &Settings{Door: DoorSettings{Port: s.doorPort()}}
	}
	settings.Hub = HubSettings{ZrokShareToken: settings.Hub.ZrokShareToken, Key: settings.Hub.Key}
	if request.ZrokShareToken != "" {
		settings.Hub.ZrokShareToken = request.ZrokShareToken
	}
	if request.Key != "" {
		settings.Hub.Key = request.Key
	}
	if err := settings.validate(); err != nil {
		writeInvalid(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.enable(w, request.ZrokAccountToken, request.ZrokService) {
		return
	}
	s.save(w, settings)
}

// enable leaves the machine enabled with zrok and reports true, or answers the
// request itself. a machine already enabled is used as it is.
func (s *windowServer) enable(w http.ResponseWriter, accountToken, service string) bool {
	if service != "" {
		address, err := url.Parse(service)
		if err != nil || (address.Scheme != "http" && address.Scheme != "https") || address.Host == "" {
			writeInvalid(w, http.StatusBadRequest, "the zrok service's address is not an http or https URL")
			return false
		}
		service = strings.TrimRight(service, "/")
	}
	enabled, err := s.hub.zrok.enabled()
	if err != nil {
		s.writeZrokError(w, "this machine's zrok environment cannot be read", err)
		return false
	}
	if enabled {
		if service == "" {
			return true
		}
		current, err := s.hub.zrok.service()
		if err != nil {
			s.writeZrokError(w, "this machine's zrok environment cannot be read", err)
			return false
		}
		if !strings.EqualFold(strings.TrimRight(current, "/"), service) {
			writeInvalid(w, http.StatusConflict, fmt.Sprintf(
				"this machine is already enabled on another zrok service, '%s', and nothing was changed", current))
			return false
		}
		return true
	}
	if accountToken == "" {
		writeInvalid(w, http.StatusBadRequest, "this machine is not enabled with zrok yet, which needs your zrok account's token")
		return false
	}
	if err := s.hub.zrok.enable(accountToken, service); err != nil {
		if accountRefused(err) {
			writeInvalid(w, http.StatusBadRequest,
				"zrok refused the account token; check it, and if it is right the account may be at its limit of environments")
			return false
		}
		s.writeZrokError(w, "zrok could not enable this machine", err)
		return false
	}
	dl.Info("enabled this machine with zrok")
	return true
}

// handleSettings applies one desktop switch at a time.
func (s *windowServer) handleSettings(w http.ResponseWriter, r *http.Request) {
	var change struct {
		DesktopIntegrated *bool
		StartAtLogin      *bool
	}
	if !readRequest(w, r, &change) {
		return
	}
	if change.DesktopIntegrated != nil && change.StartAtLogin != nil {
		writeInvalid(w, http.StatusBadRequest, "change one desktop setting at a time")
		return
	}
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if s.desktop == nil {
		providers.WriteError(w, providers.NewAPIError("desktop integration and start at login are available on Linux", providers.ErrorTypeInvalidRequest), http.StatusNotImplemented)
		return
	}
	if change.DesktopIntegrated != nil {
		if err := s.desktop.SetIntegrated(*change.DesktopIntegrated); err != nil {
			writeSettingsError(w, "changing desktop integration", err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	settings, err := loadSettings(s.hub.settingsPath)
	if err != nil {
		writeInvalid(w, http.StatusConflict, "the client is not set up yet")
		return
	}
	if change.StartAtLogin == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	previous := settings.StartAtLogin
	settings.StartAtLogin = *change.StartAtLogin
	if err := s.desktop.SetStartAtLogin(settings.StartAtLogin); err != nil {
		writeSettingsError(w, "changing start at login", err)
		return
	}
	if err := saveYAML(s.hub.settingsPath, settings); err != nil {
		writeSettingsError(w, "saving settings", errors.Join(err, s.desktop.SetStartAtLogin(previous)))
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// save writes the settings and has the connection read them at once.
func (s *windowServer) save(w http.ResponseWriter, settings *Settings) {
	if err := saveYAML(s.hub.settingsPath, settings); err != nil {
		writeSettingsError(w, "saving settings", err)
		return
	}
	signal(s.hub.checkNow)
	w.WriteHeader(http.StatusNoContent)
}

func writeSettingsError(w http.ResponseWriter, action string, err error) {
	dl.Errorf("%s: %v", action, err)
	providers.WriteError(w, providers.NewAPIError(fmt.Sprintf("%s: %v", action, err), providers.ErrorTypeServer), http.StatusInternalServerError)
}

func (s *windowServer) doorPort() int {
	_, port, err := net.SplitHostPort(s.door.address)
	if err != nil {
		return defaultDoorPort
	}
	number, err := strconv.Atoi(port)
	if err != nil {
		return defaultDoorPort
	}
	return number
}

func (s *windowServer) writeZrokError(w http.ResponseWriter, what string, err error) {
	dl.Errorf("%s: %v", what, err)
	apiErr := providers.NewAPIError(fmt.Sprintf("%s: %v", what, err), providers.ErrorTypeServiceUnavailable)
	providers.WriteError(w, apiErr, providers.StatusCodeForError(apiErr.Type))
}

func writeInvalid(w http.ResponseWriter, code int, message string) {
	providers.WriteError(w, providers.NewAPIError(message, providers.ErrorTypeInvalidRequest), code)
}

// readRequest binds a body, or answers the request itself. the error is not
// passed on, since the body holds secrets.
func readRequest(w http.ResponseWriter, r *http.Request, request any) bool {
	err := dd.BindJSONReader(request, http.MaxBytesReader(w, r.Body, requestMaxBody), dd.Strict())
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeInvalid(w, http.StatusRequestEntityTooLarge, "the request is too large")
		return false
	}
	if err != nil {
		writeInvalid(w, http.StatusBadRequest, "the request is not a JSON object this client understands")
		return false
	}
	return true
}
