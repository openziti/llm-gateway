package shell

import (
	"fmt"
	"net/netip"
	"os"
	"path/filepath"

	"github.com/michaelquigley/df/dd"
)

const daemonAddressEnv = "DFW_DAEMON_ADDR"

// dfw exposes neither its address lookup nor the address of a running window.
// use the same discovery inputs for the browser message and the window's lifetime.
func windowAddress() (string, error) {
	address := os.Getenv(daemonAddressEnv)
	if address == "" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", err
		}
		var runtime struct{ Address string }
		if err := dd.BindJSONFile(&runtime, filepath.Join(dir, appID, "runtime", "daemon.json")); err != nil {
			return "", fmt.Errorf("cannot find a running daemon: %w", err)
		}
		address = runtime.Address
	}
	endpoint, err := netip.ParseAddrPort(address)
	if err != nil || !endpoint.Addr().IsLoopback() || endpoint.Port() == 0 {
		return "", fmt.Errorf("invalid loopback window address %q", address)
	}
	return address, nil
}

func browserMessage(address string) string {
	return "this build has no native window. open http://" + address + " in your browser."
}
