package shell

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/openziti/llm-gateway/desktop/client"
)

const desktopFilename = appID + ".desktop"

// DesktopIntegration supplies the Linux desktop settings to the window's server.
func DesktopIntegration() client.Desktop {
	if runtime.GOOS == "linux" {
		return desktopEntry{}
	}
	return nil
}

type desktopEntry struct{}

func (desktopEntry) Integrated() bool {
	paths, err := desktopPaths()
	if err != nil {
		return false
	}
	for _, path := range paths {
		if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
			return false
		}
	}
	return true
}

// Integrate adds the desktop launcher and icons, or removes those files.
func Integrate(enabled bool) error {
	if runtime.GOOS != "linux" {
		return fmt.Errorf("desktop integration is not built for %s", runtime.GOOS)
	}
	return desktopEntry{}.SetIntegrated(enabled)
}

func (desktopEntry) SetIntegrated(enabled bool) error {
	paths, err := desktopPaths()
	if err != nil {
		return err
	}
	if !enabled {
		var removed error
		for _, path := range paths {
			removed = errors.Join(removed, removeDesktopFile(path))
		}
		return removed
	}
	entry, err := launcher()
	if err != nil {
		return err
	}
	for i, size := range iconSizes {
		if err := writeDesktopFile(paths[i+1], appIcon(size)); err != nil {
			return err
		}
	}
	return writeDesktopFile(paths[0], entry)
}

func (desktopEntry) SetStartAtLogin(enabled bool) error {
	configHome, err := os.UserConfigDir()
	if err != nil {
		return err
	}
	path := filepath.Join(configHome, "autostart", desktopFilename)
	if !enabled {
		return removeDesktopFile(path)
	}
	entry, err := launcher()
	if err != nil {
		return err
	}
	return writeDesktopFile(path, entry)
}

var iconSizes = []int{32, 48, 192, 512}

// desktopPaths puts the launcher first, followed by its hicolor PNGs.
func desktopPaths() ([]string, error) {
	dataHome := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(dataHome) {
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, err
		}
		dataHome = filepath.Join(home, ".local", "share")
	}
	paths := []string{filepath.Join(dataHome, "applications", desktopFilename)}
	for _, size := range iconSizes {
		folder := fmt.Sprintf("%dx%d", size, size)
		paths = append(paths, filepath.Join(dataHome, "icons", "hicolor", folder, "apps", appID+".png"))
	}
	return paths, nil
}

func launcher() ([]byte, error) {
	path, err := os.Executable()
	if err != nil {
		return nil, err
	}
	// Exec has a quoting layer inside the desktop entry's string escaping.
	quoted := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "`", "\\`", `$`, `\$`, `%`, `%%`).Replace(path)
	value := strings.NewReplacer(`\`, `\\`, "\n", `\n`, "\r", `\r`, "\t", `\t`).Replace(quoted)
	return []byte(fmt.Sprintf(`[Desktop Entry]
Type=Application
Name=%s
Comment=Use a lab's models on localhost
Exec="%s" daemon
Icon=%s
Terminal=false
Categories=Utility;
`, appTitle, value, appID)), nil
}

func writeDesktopFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".llm-gateway-desktop-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Chmod(0o644), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func removeDesktopFile(path string) error {
	if err := os.Remove(path); !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}
