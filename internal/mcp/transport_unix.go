//go:build !windows

package mcp

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"time"
)

// maxSocketPath is the longest Unix socket path every supported system takes
// (macOS allows 104 bytes including the terminating zero).
const maxSocketPath = 100

// SocketPath returns the app's MCP socket: mcp.sock in its data directory or,
// when that path is too long for a Unix socket, in the user's runtime
// directory ($XDG_RUNTIME_DIR), else in a directory of this user's in the
// temporary directory.
func SocketPath() (string, error) {
	if path := os.Getenv(SocketEnv); path != "" {
		return path, nil
	}
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "mcp.sock")
	if len(path) <= maxSocketPath {
		return path, nil
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" && len(dir) < maxSocketPath-20 {
		return filepath.Join(dir, "ssh-tunnel-manager-mcp.sock"), nil
	}
	return filepath.Join(os.TempDir(), "stm-"+strconv.Itoa(os.Getuid()), "mcp.sock"), nil
}

// Listen opens the socket only this user can connect to. A socket left behind
// by an app that did not quit cleanly is replaced; one another running app
// still answers on is not.
func Listen(path string) (net.Listener, error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the socket directory: %w", err)
	}
	// A directory someone else made (in a shared /tmp) could hand the
	// socket to them.
	if err := ownedByMe(dir); err != nil {
		return nil, err
	}
	if conn, err := net.DialTimeout("unix", path, time.Second); err == nil {
		conn.Close()
		return nil, errors.New("another instance of the app already serves MCP")
	}
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("removing the old socket: %w", err)
	}
	listener, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		listener.Close()
		return nil, fmt.Errorf("restricting the socket: %w", err)
	}
	return listener, nil
}

// Dial connects to the app's socket.
func Dial(path string, timeout time.Duration) (net.Conn, error) {
	return net.DialTimeout("unix", path, timeout)
}

// closeWrite ends the bridge's side of the conversation and keeps reading.
func closeWrite(conn net.Conn) {
	if unix, ok := conn.(*net.UnixConn); ok {
		_ = unix.CloseWrite()
		return
	}
	_ = conn.Close()
}

// ownedByMe refuses a directory that belongs to another user.
func ownedByMe(dir string) error {
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("checking the socket directory: %w", err)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil
	}
	if int(st.Uid) != os.Getuid() {
		return fmt.Errorf("the socket directory %s belongs to another user", dir)
	}
	return nil
}
