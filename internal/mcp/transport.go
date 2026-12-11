package mcp

import (
	"os"
	"path/filepath"
)

// SocketEnv overrides where the app listens and the bridge connects. The
// end-to-end tests use it to keep the path short in a deep temporary home.
const SocketEnv = "STM_MCP_SOCKET"

// configDir is the app's data directory, where prefs.json and app.log live.
func configDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".config", "ssh-tunnel-manager"), nil
}
