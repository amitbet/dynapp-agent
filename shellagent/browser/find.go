package browser

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
)

// ErrNoBrowser is reported when the machine has no Chromium-based browser.
var ErrNoBrowser = errors.New("No Chrome, Chromium, Edge or Brave was found on this machine. Install one, or set DYNAPP_BROWSER_PATH for the agent")

// Supported reports whether this platform can run browser sessions.
func Supported() bool {
	return runtime.GOOS == "darwin" || runtime.GOOS == "linux" || runtime.GOOS == "windows"
}

// Find returns the Chromium-based browser sessions run in.
func Find() (string, error) {
	if path := os.Getenv("DYNAPP_BROWSER_PATH"); path != "" {
		return path, nil
	}
	for _, path := range candidates() {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			return path, nil
		}
	}
	if runtime.GOOS == "linux" {
		for _, name := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser", "microsoft-edge-stable", "microsoft-edge", "brave-browser"} {
			if path, err := exec.LookPath(name); err == nil {
				return path, nil
			}
		}
	}
	return "", ErrNoBrowser
}

func candidates() []string {
	switch runtime.GOOS {
	case "darwin":
		apps := []string{
			"Google Chrome.app/Contents/MacOS/Google Chrome",
			"Chromium.app/Contents/MacOS/Chromium",
			"Microsoft Edge.app/Contents/MacOS/Microsoft Edge",
			"Brave Browser.app/Contents/MacOS/Brave Browser",
		}
		roots := []string{"/Applications"}
		if home, err := os.UserHomeDir(); err == nil {
			roots = append(roots, filepath.Join(home, "Applications"))
		}
		return join(roots, apps)
	case "windows":
		roots := []string{}
		for _, name := range []string{"ProgramFiles", "ProgramFiles(x86)", "LocalAppData"} {
			if root := os.Getenv(name); root != "" {
				roots = append(roots, root)
			}
		}
		return join(roots, []string{
			`Google\Chrome\Application\chrome.exe`,
			`Chromium\Application\chrome.exe`,
			`Microsoft\Edge\Application\msedge.exe`,
			`BraveSoftware\Brave-Browser\Application\brave.exe`,
		})
	}
	return nil
}

// join orders by browser first, so Chrome in any root wins over Edge.
func join(roots, names []string) []string {
	paths := make([]string, 0, len(roots)*len(names))
	for _, name := range names {
		for _, root := range roots {
			paths = append(paths, filepath.Join(root, name))
		}
	}
	return paths
}
