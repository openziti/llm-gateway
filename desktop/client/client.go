// Package client is the desktop client without its desktop: the settings, the
// connection to the hub, the local door, and the server behind the window. it
// knows nothing of a tray.
package client

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/michaelquigley/df/dl"
	"github.com/openziti/llm-gateway/desktop/ui"
)

const (
	configDirName   = "llm-gateway-desktop"
	shutdownTimeout = 5 * time.Second
)

// Client is one running copy, holding the door open.
type Client struct {
	listener       net.Listener
	windowListener net.Listener
	hub            *connection
	door           *door
	window         *windowServer
}

// New opens the local door and the window's server. failing to open one is the
// only error it returns, and the door is how a second copy finds out that it is
// the second. nothing at zrok is touched before then, so the second does not
// delete the first one's access.
func New(desktop Desktop) (*Client, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		dl.Errorf("no place for settings: %v", err)
		dir = os.DevNull // nothing can be read or written under it
	}
	c, err := newClient(filepath.Join(dir, configDirName), gatewayZrokOps{})
	if err != nil {
		return nil, err
	}
	c.window.desktop = desktop
	return c, nil
}

func newClient(dir string, zrok zrokOps) (*Client, error) {
	settingsPath := filepath.Join(dir, "settings.yaml")
	port := defaultDoorPort
	if settings, err := loadSettings(settingsPath); err == nil {
		port = settings.Door.Port
	}
	address := net.JoinHostPort(doorHost, strconv.Itoa(port))
	listener, err := net.Listen("tcp", address)
	if err != nil {
		return nil, fmt.Errorf("cannot open the local door at '%s'; another copy may be running: %w", address, err)
	}
	windowListener, err := net.Listen("tcp", net.JoinHostPort(doorHost, "0"))
	if err != nil {
		_ = listener.Close()
		return nil, fmt.Errorf("cannot open the window's server: %w", err)
	}
	hub := newConnection(settingsPath, zrok, newRegistrations(filepath.Join(dir, "runtime", "access.yaml")))
	door := newDoor(hub, address)
	return &Client{
		listener:       listener,
		windowListener: windowListener,
		hub:            hub,
		door:           door,
		window:         newWindowServer(hub, door, windowListener.Addr().String(), ui.Handler()),
	}, nil
}

// Run serves until ctx ends, then closes the door and the window's server and
// deletes the client's access at zrok.
func (c *Client) Run(ctx context.Context) error {
	server, listener := c.WindowServer()
	dl.Infof("the window is at 'http://%s'", listener.Addr())
	return c.run(ctx, server)
}

// WindowServer hands the window's server and listener to the tray supervisor.
func (c *Client) WindowServer() (*http.Server, net.Listener) {
	return &http.Server{Handler: c.window}, c.windowListener
}

// ApplyLoginSetting applies a valid settings file when the daemon starts.
func (c *Client) ApplyLoginSetting() error {
	if c.window.desktop != nil {
		if settings, err := loadSettings(c.hub.settingsPath); err == nil {
			return c.window.desktop.SetStartAtLogin(settings.StartAtLogin)
		}
	}
	return nil
}

// RunDoor runs the connection and door while the tray serves the window.
func (c *Client) RunDoor(ctx context.Context) error {
	return c.run(ctx, nil)
}

func (c *Client) run(ctx context.Context, windowServer *http.Server) error {
	dl.Infof("the local door is open at 'http://%s/v1'", c.listener.Addr())
	hubCtx, stopHub := context.WithCancel(ctx)
	defer stopHub()
	go c.hub.run(hubCtx)

	doorServer := &http.Server{Handler: c.door}
	served := make(chan error, 2)
	go func() { served <- fmt.Errorf("the local door closed: %w", doorServer.Serve(c.listener)) }()
	servers := []*http.Server{doorServer}
	if windowServer != nil {
		go func() { served <- fmt.Errorf("the window's server closed: %w", windowServer.Serve(c.windowListener)) }()
		servers = append([]*http.Server{windowServer}, servers...)
	}
	var err error
	select {
	case err = <-served:
	case <-ctx.Done():
	}

	// the requests still on the hub's transport end with it, each with its
	// error, so the door has little to wait for.
	stopHub()
	dl.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	for _, server := range servers {
		if shutdownErr := server.Shutdown(shutdownCtx); shutdownErr != nil {
			_ = server.Close()
		}
	}
	<-c.hub.done
	return err
}

// WatchState delivers the current state and its changes until ctx ends.
func (c *Client) WatchState(ctx context.Context, update func(State)) {
	var last State
	for ctx.Err() == nil {
		c.hub.mu.Lock()
		state, changed := c.hub.status.State, c.hub.changed
		c.hub.mu.Unlock()
		if state != last {
			update(state)
			last = state
		}
		select {
		case <-ctx.Done():
			return
		case <-changed:
		}
	}
}
