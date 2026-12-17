//go:build !webview

package shell

import (
	"fmt"
	"io"
)

const hasWindow = false

// Window gives a browser address in builds without the native window.
func Window(out io.Writer) error {
	address, err := windowAddress()
	if err != nil {
		return fmt.Errorf("this build has no native window: %w", err)
	}
	_, err = fmt.Fprintln(out, browserMessage(address))
	return err
}
