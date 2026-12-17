package shell

import (
	"embed"
	"fmt"
	"strings"

	"github.com/openziti/llm-gateway/desktop/client"
)

// the page's door mark, rendered at desktop sizes and tinted for the tray.
//
//go:embed icons/*.png
var icons embed.FS

func appIcon(size int) []byte {
	return icon(fmt.Sprintf("door-%d", size))
}

func stateIcon(state client.State) []byte {
	return icon(strings.ReplaceAll(string(state), " ", "-"))
}

func icon(name string) []byte {
	png, err := icons.ReadFile("icons/" + name + ".png")
	if err != nil {
		panic(err) // each icon ships in the binary
	}
	return png
}
