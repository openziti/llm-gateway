//go:build webview

package shell

import (
	"context"
	"image"
	"io"
	"net"
	"os"
	"time"

	"github.com/michaelquigley/dfw/webview"
)

const hasWindow = true

// Window opens a native window onto the running daemon.
func Window(_ io.Writer) error {
	address, err := windowAddress()
	if err != nil {
		return err
	}
	if err := os.Setenv(daemonAddressEnv, address); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go watchWindowServer(ctx, address)
	return webview.Window(webview.WindowApp{
		AppID:       appID,
		Title:       appTitle,
		InitialSize: image.Pt(1080, 760),
		IconPNG:     appIcon(48),
	})
}

// SpawnSelf's window is a separate process. dfw has no way to end a running
// Window from outside it, so this process exits when the daemon closes its server.
func watchWindowServer(ctx context.Context, address string) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	dialer := net.Dialer{Timeout: time.Second}
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			conn, err := dialer.DialContext(ctx, "tcp", address)
			if err != nil {
				if ctx.Err() == nil {
					os.Exit(0)
				}
				return
			}
			_ = conn.Close()
		}
	}
}
