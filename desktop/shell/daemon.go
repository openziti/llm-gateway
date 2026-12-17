// Package shell connects the desktop client to the tray and the native window.
package shell

import (
	"context"
	"errors"
	"net"
	"net/http"

	"github.com/michaelquigley/df/dl"
	"github.com/michaelquigley/dfw/tray"
	"github.com/openziti/llm-gateway/desktop/client"
)

const (
	appID    = "io.openziti.llm-gateway.desktop"
	appTitle = "llm-gateway"
)

// Daemon runs the tray on the calling thread and the local door beside it.
func Daemon(ctx context.Context) error {
	c, err := client.New(DesktopIntegration())
	if err != nil {
		return err
	}
	if err := c.ApplyLoginSetting(); err != nil {
		dl.Warnf("applying start at login: %v", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	control := tray.NewControl()
	stopTray := context.AfterFunc(ctx, control.Stop)
	defer stopTray()
	stateLine := control.Item(0)
	spawnWindow := tray.SpawnSelf("window")
	var doorDone chan error
	err = tray.Daemon(tray.DaemonApp{
		AppID:   appID,
		Title:   appTitle,
		IconPNG: stateIcon(client.Connecting),
		Control: control,
		Listen: func() (*http.Server, net.Listener, error) {
			server, listener := c.WindowServer()
			dl.Infof("the window is at 'http://%s'", listener.Addr())
			doorDone = make(chan error, 1)
			go func() {
				doorDone <- c.RunDoor(ctx)
				cancel()
			}()
			go c.WatchState(ctx, func(state client.State) {
				if err := control.SetIcon(stateIcon(state)); err != nil {
					dl.Errorf("changing the tray icon: %v", err)
				}
				control.SetTooltip(appTitle + ": " + string(state))
				stateLine.SetLabel(string(state))
			})
			return server, listener, nil
		},
		SpawnWindow: func(address string) error {
			if !hasWindow {
				dl.Infof("%s", browserMessage(address))
			}
			return spawnWindow(address)
		},
		TrayItems: []tray.TrayMenuItem{{Label: string(client.Connecting), Disabled: true}},
		OnQuit: func() bool {
			cancel()
			return false // context cancellation stops the tray and local door together
		},
	})
	cancel()
	if doorDone != nil {
		return errors.Join(err, <-doorDone)
	}
	return err
}
