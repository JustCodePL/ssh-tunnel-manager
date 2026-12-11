//go:build windows

package mcp

import (
	"fmt"
	"net"
	"os"
	"time"

	"github.com/Microsoft/go-winio"
	"golang.org/x/sys/windows"
)

// SocketPath returns the app's MCP named pipe, which carries the user's SID
// so every user of the machine has their own.
func SocketPath() (string, error) {
	if path := os.Getenv(SocketEnv); path != "" {
		return path, nil
	}
	sid, err := currentUserSID()
	if err != nil {
		return "", err
	}
	return `\\.\pipe\ssh-tunnel-manager-mcp-` + sid, nil
}

func currentUserSID() (string, error) {
	token := windows.GetCurrentProcessToken()
	user, err := token.GetTokenUser()
	if err != nil {
		return "", fmt.Errorf("reading the current user: %w", err)
	}
	return user.User.Sid.String(), nil
}

// Listen opens the pipe only this user can connect to.
func Listen(path string) (net.Listener, error) {
	sid, err := currentUserSID()
	if err != nil {
		return nil, err
	}
	return winio.ListenPipe(path, &winio.PipeConfig{
		// Full access for the user alone, nothing inherited.
		SecurityDescriptor: "D:P(A;;GA;;;" + sid + ")",
		// Message mode lets the bridge close its writing side alone.
		MessageMode:      true,
		InputBufferSize:  64 << 10,
		OutputBufferSize: 64 << 10,
	})
}

// Dial connects to the app's pipe.
func Dial(path string, timeout time.Duration) (net.Conn, error) {
	return winio.DialPipe(path, &timeout)
}

// closeWrite ends the bridge's side of the conversation and keeps reading.
func closeWrite(conn net.Conn) {
	type halfCloser interface{ CloseWrite() error }
	if c, ok := conn.(halfCloser); ok {
		_ = c.CloseWrite()
		return
	}
	_ = conn.Close()
}
