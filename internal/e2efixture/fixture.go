// Package e2efixture is a fake SSH server for the end-to-end tests. It answers
// the app's monitoring commands with canned output, serves SFTP from a real
// directory, offers a small echo shell and accepts forwards, so the real backend
// runs without a real server behind it.
package e2efixture

import (
	"bytes"
	"compress/zlib"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"ssh-tunnel-manager/internal/vnc"
)

// Server is a running fixture.
type Server struct {
	config   *ssh.ServerConfig
	listener net.Listener
	hostKey  ssh.PublicKey
	Port     int
	Root     string

	mu    sync.Mutex
	conns map[*ssh.ServerConn]struct{}
	// closeOnHostNames makes a forward to a host name close the whole SSH
	// connection, as macOS sshd does when its session process crashes.
	closeOnHostNames bool
	// forwardHosts lists the target hosts of the forwards opened so far.
	forwardHosts []string
	// os is what `uname -s` prints; "" makes uname fail, like a server
	// without it.
	os string
	// failing lists command fragments whose commands exit with status 1.
	failing []string
	// commands lists the commands run so far, in order.
	commands []string
	// banner is printed before every command's output, like a shell
	// start-up file that echoes.
	banner string
}

// SetBanner makes every command print text before its own output, as a
// server's shell start-up files may.
func (s *Server) SetBanner(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.banner = text
}

// SetOS sets the operating system the server reports with `uname -s` and
// answers monitoring commands for: "Linux" (the default) or "Darwin" get
// their system's output, any other value has no /proc, and "" makes uname
// itself fail.
func (s *Server) SetOS(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.os = name
}

// FailCommands makes every command containing fragment exit with status 1.
func (s *Server) FailCommands(fragment string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.failing = append(s.failing, fragment)
}

// Commands returns the commands run so far, in order.
func (s *Server) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

// CloseOnHostNames makes a forward to a host name, rather than an IP address,
// close the SSH connection instead of being answered, like macOS sshd.
func (s *Server) CloseOnHostNames(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeOnHostNames = on
}

// ForwardHosts returns the target hosts of the forwards requested so far, in
// order.
func (s *Server) ForwardHosts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.forwardHosts...)
}

// New starts a server that accepts the given public key.
func New(root string, authorized ssh.PublicKey) (*Server, error) {
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating host key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		return nil, fmt.Errorf("creating host signer: %w", err)
	}
	config := &ssh.ServerConfig{
		PublicKeyCallback: func(meta ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if meta.User() != PasswordUser && bytes.Equal(key.Marshal(), authorized.Marshal()) {
				return nil, nil
			}
			return nil, fmt.Errorf("unknown key")
		},
		PasswordCallback: func(meta ssh.ConnMetadata, password []byte) (*ssh.Permissions, error) {
			if meta.User() == PasswordUser && string(password) == Password {
				return nil, nil
			}
			return nil, fmt.Errorf("wrong password")
		},
	}
	config.AddHostKey(signer)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("listening: %w", err)
	}
	s := &Server{
		os:       "Linux",
		config:   config,
		listener: listener,
		hostKey:  signer.PublicKey(),
		Port:     listener.Addr().(*net.TCPAddr).Port,
		Root:     root,
		conns:    make(map[*ssh.ServerConn]struct{}),
	}
	go s.acceptLoop()
	return s, nil
}

// KnownHostsLine returns the known_hosts entry of this server.
func (s *Server) KnownHostsLine() string {
	return knownhosts.Line([]string{knownhosts.Normalize(fmt.Sprintf("127.0.0.1:%d", s.Port))}, s.hostKey)
}

// DropConnections closes every SSH connection, like a network failure.
func (s *Server) DropConnections() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for conn := range s.conns {
		conn.Close()
		n++
	}
	return n
}

func (s *Server) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		go s.serve(conn)
	}
}

func (s *Server) serve(raw net.Conn) {
	conn, chans, reqs, err := ssh.NewServerConn(raw, s.config)
	if err != nil {
		raw.Close()
		return
	}
	s.mu.Lock()
	s.conns[conn] = struct{}{}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		conn.Close()
	}()
	go ssh.DiscardRequests(reqs)
	for newChannel := range chans {
		switch newChannel.ChannelType() {
		case "session":
			go s.session(newChannel)
		case "direct-tcpip":
			go s.directTCPIP(conn, newChannel)
		default:
			_ = newChannel.Reject(ssh.UnknownChannelType, "unsupported")
		}
	}
}

func (s *Server) session(newChannel ssh.NewChannel) {
	channel, requests, err := newChannel.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	for req := range requests {
		switch req.Type {
		case "pty-req", "env", "window-change":
			if req.WantReply {
				_ = req.Reply(true, nil)
			}
		case "shell":
			_ = req.Reply(true, nil)
			runShell(channel)
			return
		case "exec":
			var payload struct{ Command string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			_ = req.Reply(true, nil)
			if runScripted(channel, requests, payload.Command) {
				return
			}
			output, status := s.respond(payload.Command)
			s.mu.Lock()
			output = s.banner + output
			s.mu.Unlock()
			_, _ = io.WriteString(channel, output)
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
			return
		case "subsystem":
			var payload struct{ Name string }
			_ = ssh.Unmarshal(req.Payload, &payload)
			if payload.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			_ = req.Reply(true, nil)
			server, err := sftp.NewServer(channel, sftp.WithServerWorkingDirectory(s.Root))
			if err == nil {
				_ = server.Serve()
				server.Close()
			}
			_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return
		default:
			if req.WantReply {
				_ = req.Reply(false, nil)
			}
		}
	}
}

// runScripted runs the commands the Command window and the MCP tests use:
// echo, output on stderr, a large output, a sudo that needs a password, and
// a sleep that ends early on a signal or when the client closes the channel.
// It reports whether it knew the command.
func runScripted(channel ssh.Channel, requests <-chan *ssh.Request, command string) bool {
	exit := func(status uint32) {
		_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return false
	}
	switch fields[0] {
	case "echo":
		_, _ = io.WriteString(channel, strings.Join(fields[1:], " ")+"\n")
		exit(0)
	case "fixture-stderr":
		_, _ = io.WriteString(channel, "out\n")
		_, _ = io.WriteString(channel.Stderr(), strings.Join(fields[1:], " ")+"\n")
		exit(3)
	case "fixture-big":
		n, _ := strconv.Atoi(strings.Join(fields[1:], ""))
		chunk := []byte(strings.Repeat("0123456789abcdef", 4096))
		for n > 0 {
			size := min(n, len(chunk))
			if _, err := channel.Write(chunk[:size]); err != nil {
				return true
			}
			n -= size
		}
		exit(0)
	case "sudo":
		_, _ = io.WriteString(channel.Stderr(), "sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper\n")
		exit(1)
	case "sleep":
		seconds, _ := strconv.Atoi(strings.Join(fields[1:], ""))
		_, _ = io.WriteString(channel, "sleeping\n")
		signalled := make(chan struct{})
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			for req := range requests {
				if req.Type == "signal" {
					close(signalled)
					_, _ = channel.SendRequest("exit-signal", false, ssh.Marshal(struct {
						Signal     string
						CoreDumped bool
						Error      string
						Lang       string
					}{Signal: "TERM"}))
					return
				}
				if req.WantReply {
					_ = req.Reply(false, nil)
				}
			}
		}()
		select {
		case <-signalled:
		case <-gone:
			// The client closed the channel without a signal.
		case <-time.After(time.Duration(seconds) * time.Second):
			exit(0)
		}
	default:
		return false
	}
	return true
}

// runShell is a line-based shell that echoes its input.
func runShell(channel ssh.Channel) {
	_, _ = io.WriteString(channel, "fixture$ ")
	var line []byte
	buf := make([]byte, 1024)
	for {
		n, err := channel.Read(buf)
		if err != nil {
			return
		}
		for _, b := range buf[:n] {
			switch b {
			case '\r', '\n':
				command := strings.TrimSpace(string(line))
				line = line[:0]
				_, _ = io.WriteString(channel, "\r\n")
				if command == "exit" {
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				}
				if command != "" {
					_, _ = io.WriteString(channel, "ran: "+command+"\r\n")
				}
				_, _ = io.WriteString(channel, "fixture$ ")
			default:
				line = append(line, b)
				_, _ = channel.Write([]byte{b})
			}
		}
	}
}

func (s *Server) relayToSelf(channel ssh.Channel) {
	conn, err := net.Dial("tcp", s.listener.Addr().String())
	if err != nil {
		return
	}
	defer conn.Close()
	go func() {
		_, _ = io.Copy(conn, channel)
		_ = conn.Close()
	}()
	_, _ = io.Copy(channel, conn)
}

func (s *Server) directTCPIP(conn *ssh.ServerConn, newChannel ssh.NewChannel) {
	var target struct {
		Host       string
		Port       uint32
		OriginHost string
		OriginPort uint32
	}
	if err := ssh.Unmarshal(newChannel.ExtraData(), &target); err != nil {
		_ = newChannel.Reject(ssh.ConnectionFailed, "bad target")
		return
	}
	s.mu.Lock()
	s.forwardHosts = append(s.forwardHosts, target.Host)
	closeConn := s.closeOnHostNames && net.ParseIP(target.Host) == nil
	s.mu.Unlock()
	if closeConn {
		_ = conn.Close()
		return
	}
	// No VNC server runs on the hosts themselves, so screen sharing is detected
	// only behind forwards.
	if target.Port == vncPort && (target.Host == "127.0.0.1" || target.Host == "localhost") {
		_ = newChannel.Reject(ssh.ConnectionFailed, "connection refused")
		return
	}
	channel, requests, err := newChannel.Accept()
	if err != nil {
		return
	}
	defer channel.Close()
	go ssh.DiscardRequests(requests)
	// A forward to this server itself reaches it for real, which is what a jump
	// host does. Anything else is answered by the fixture below.
	if int(target.Port) == s.Port {
		s.relayToSelf(channel)
		return
	}

	if target.Port == 3389 {
		answerX224(channel)
		return
	}
	if target.Port == vncPort {
		serveRFB(channel)
		return
	}
	// Anything else behaves as an echo service.
	_, _ = io.Copy(channel, channel)
}

// answerX224 replies to the app's RDP probe with a connection confirm, then ends
// the connection: the fixture detects as an RDP server without being one.
func answerX224(channel ssh.Channel) {
	header := make([]byte, 4)
	if _, err := io.ReadFull(channel, header); err != nil {
		return
	}
	length := int(binary.BigEndian.Uint16(header[2:4]))
	if length > 4 {
		if _, err := io.ReadFull(channel, make([]byte, length-4)); err != nil {
			return
		}
	}
	_, _ = channel.Write([]byte{0x03, 0x00, 0x00, 0x0b, 0x06, 0xd0, 0x00, 0x00, 0x12, 0x34, 0x00})
}

const (
	vncPort = 5900
	// VNCDesktopName is what the fake VNC server calls its screen.
	VNCDesktopName = "fixture-mac"
	vncWidth       = 64
	vncHeight      = 48
)

// vncColour is the colour of the fake VNC server's screen.
var vncColour = [3]byte{0x30, 0x90, 0xd0}

// serveRFB is a VNC server that asks for Password, then shows a small screen
// in one colour. It is enough for the web client to connect and draw. It
// announces itself as macOS Screen Sharing does, so the app asks it for
// 16-bit colour unless full colour is chosen.
func serveRFB(channel io.ReadWriter) {
	if _, err := io.WriteString(channel, "RFB 003.889\n"); err != nil {
		return
	}
	version := make([]byte, 12)
	if _, err := io.ReadFull(channel, version); err != nil {
		return
	}
	// VNC authentication only.
	if _, err := channel.Write([]byte{1, 2}); err != nil {
		return
	}
	choice := make([]byte, 1)
	if _, err := io.ReadFull(channel, choice); err != nil || choice[0] != 2 {
		return
	}
	challenge := make([]byte, 16)
	_, _ = rand.Read(challenge)
	if _, err := channel.Write(challenge); err != nil {
		return
	}
	response := make([]byte, 16)
	if _, err := io.ReadFull(channel, response); err != nil {
		return
	}
	expected, err := vnc.ChallengeResponse(Password, challenge)
	if err != nil || !bytes.Equal(response, expected) {
		reason := "Authentication failed"
		failure := binary.BigEndian.AppendUint32(nil, 1)
		failure = binary.BigEndian.AppendUint32(failure, uint32(len(reason)))
		_, _ = channel.Write(append(failure, reason...))
		return
	}
	if _, err := channel.Write(binary.BigEndian.AppendUint32(nil, 0)); err != nil {
		return
	}

	if _, err := io.ReadFull(channel, make([]byte, 1)); err != nil { // ClientInit
		return
	}
	init := binary.BigEndian.AppendUint16(nil, vncWidth)
	init = binary.BigEndian.AppendUint16(init, vncHeight)
	// 32 bits per pixel, depth 24, little endian, true colour, 8 bits per channel.
	init = append(init, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0)
	init = binary.BigEndian.AppendUint32(init, uint32(len(VNCDesktopName)))
	init = append(init, VNCDesktopName...)
	if _, err := channel.Write(init); err != nil {
		return
	}
	answerRFBClient(channel)
}

// answerRFBClient reads the client's messages and answers a request for the
// whole screen with one raw rectangle in the pixel format the client asked for.
func answerRFBClient(channel io.ReadWriter) {
	format := []byte{32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}
	screen := &rfbScreen{}
	for {
		kind := make([]byte, 1)
		if _, err := io.ReadFull(channel, kind); err != nil {
			return
		}
		var skip int
		switch kind[0] {
		case 0: // SetPixelFormat
			body := make([]byte, 19)
			if _, err := io.ReadFull(channel, body); err != nil {
				return
			}
			format = body[3:]
		case 2: // SetEncodings
			header := make([]byte, 3)
			if _, err := io.ReadFull(channel, header); err != nil {
				return
			}
			list := make([]byte, 4*int(binary.BigEndian.Uint16(header[1:])))
			if _, err := io.ReadFull(channel, list); err != nil {
				return
			}
			screen.zrle = false
			for i := 0; i < len(list); i += 4 {
				if binary.BigEndian.Uint32(list[i:]) == rfbEncodingZRLE {
					screen.zrle = true
				}
			}
		case 3: // FramebufferUpdateRequest
			request := make([]byte, 9)
			if _, err := io.ReadFull(channel, request); err != nil {
				return
			}
			if request[0] == 0 && !screen.write(channel, format) {
				return
			}
		case 4: // KeyEvent
			skip = 7
		case 5: // PointerEvent
			skip = 5
		case 6: // ClientCutText
			header := make([]byte, 7)
			if _, err := io.ReadFull(channel, header); err != nil {
				return
			}
			skip = int(binary.BigEndian.Uint32(header[3:]))
		// Apple's own messages, which the app sends macOS Screen Sharing to
		// share its pasteboard. The fixture's pasteboard stays empty.
		case 0x21: // ViewerInfo
			header := make([]byte, 3)
			if _, err := io.ReadFull(channel, header); err != nil {
				return
			}
			skip = int(binary.BigEndian.Uint16(header[1:]))
		case 0x15, 0x0b: // AutoPasteboard, FetchPasteboard
			skip = 7
		case 0x1f: // Pasteboard
			header := make([]byte, 15)
			if _, err := io.ReadFull(channel, header); err != nil {
				return
			}
			skip = int(binary.BigEndian.Uint32(header[11:]))
		default:
			return
		}
		if skip > 0 {
			if _, err := io.CopyN(io.Discard, channel, int64(skip)); err != nil {
				return
			}
		}
	}
}

// rfbPixel encodes vncColour in a true colour pixel format.
func rfbPixel(format []byte) []byte {
	var value uint32
	for i, channel := range vncColour {
		maxValue := uint32(binary.BigEndian.Uint16(format[4+2*i:]))
		value |= (uint32(channel)*maxValue + 127) / 255 << format[10+i]
	}
	size := int(format[0]) / 8
	pixel := binary.LittleEndian.AppendUint32(nil, value)[:size]
	if format[2] != 0 {
		slices.Reverse(pixel)
	}
	return pixel
}

const rfbEncodingZRLE = 16

// rfbScreen sends the screen in one rectangle: ZRLE when the client takes it,
// on a zlib stream kept for the connection as RFB requires, Raw otherwise.
type rfbScreen struct {
	zrle       bool
	compressed bytes.Buffer
	zlib       *zlib.Writer
}

func (s *rfbScreen) write(w io.Writer, format []byte) bool {
	update := []byte{0, 0, 0, 1}
	update = binary.BigEndian.AppendUint16(update, 0)
	update = binary.BigEndian.AppendUint16(update, 0)
	update = binary.BigEndian.AppendUint16(update, vncWidth)
	update = binary.BigEndian.AppendUint16(update, vncHeight)
	pixel := rfbPixel(format)
	if !s.zrle {
		update = binary.BigEndian.AppendUint32(update, 0) // raw encoding
		update = append(update, bytes.Repeat(pixel, vncWidth*vncHeight)...)
		_, err := w.Write(update)
		return err == nil
	}
	// A 32-bit pixel goes as its three colour bytes; the fixture's colours
	// sit in the low three bytes.
	if len(pixel) == 4 {
		if format[2] != 0 {
			pixel = pixel[1:]
		} else {
			pixel = pixel[:3]
		}
	}
	if s.zlib == nil {
		s.zlib = zlib.NewWriter(&s.compressed)
	}
	// The screen fits one 64x64 tile, sent with raw pixels.
	tile := append([]byte{0}, bytes.Repeat(pixel, vncWidth*vncHeight)...)
	if _, err := s.zlib.Write(tile); err != nil || s.zlib.Flush() != nil {
		return false
	}
	update = binary.BigEndian.AppendUint32(update, rfbEncodingZRLE)
	update = binary.BigEndian.AppendUint32(update, uint32(s.compressed.Len()))
	update = append(update, s.compressed.Bytes()...)
	s.compressed.Reset()
	_, err := w.Write(update)
	return err == nil
}

const procStat = `cpu  100 0 100 800 0 0 0 0 0 0
cpu0 50 0 50 400 0 0 0 0 0 0
cpu1 50 0 50 400 0 0 0 0 0 0
`

const procMeminfo = `MemTotal:        8000000 kB
MemFree:         3000000 kB
MemAvailable:    5000000 kB
SwapTotal:       2000000 kB
SwapFree:        2000000 kB
`

const psOutput = `    PID USER     %CPU %MEM COMMAND
   1842 postgres  8.4  2.9 postgres
   2310 www-data  4.1  0.3 nginx
   3055 deploy    2.3  5.2 node
    912 redis     0.7  0.1 redis-server
`

const dfOutput = `Filesystem     1-blocks      Used Available Capacity Mounted on
/dev/sda1   100000000000 40000000000 60000000000      40% /
/dev/sdb1   500000000000 450000000000 50000000000      90% /data
`

// darwinDf is `df -P -k` on macOS: 1024-byte blocks, APFS helper volumes,
// devfs and an automounter map whose name has a space.
const darwinDf = `Filesystem     1024-blocks     Used Available Capacity  Mounted on
/dev/disk3s1s1   971350180  9632112 586130036     2%    /
devfs                  205      205         0   100%    /dev
/dev/disk3s6     971350180  4194324 586130036     1%    /System/Volumes/VM
/dev/disk3s2     971350180  6331596 586130036     2%    /System/Volumes/Preboot
/dev/disk3s4     971350180     3528 586130036     1%    /System/Volumes/Update
/dev/disk3s5     971350180 362947272 586130036    39%    /System/Volumes/Data
map auto_home            0        0         0   100%    /System/Volumes/Data/home
/dev/disk5s1      30298176  1024000  29274176     4%    /Volumes/Backup Disk
`

const dockerPS = `{"ID":"aaa111","Names":"db","Image":"postgres:16","Status":"Up 9 days (healthy)","State":"running","Ports":"5432/tcp"}
{"ID":"bbb222","Names":"web","Image":"nginx:1.27","Status":"Up 9 days","State":"running","Ports":"0.0.0.0:8080->80/tcp"}
{"ID":"ccc333","Names":"worker","Image":"app:1","Status":"Exited (0) 2 days ago","State":"exited","Ports":""}
`

const dockerStats = `{"ID":"aaa111","Name":"db","CPUPerc":"1.80%","MemPerc":"9.40%","MemUsage":"724MiB / 7.7GiB","NetIO":"1.2GB / 980MB","BlockIO":"310MB / 2.1GB","PIDs":"14"}
{"ID":"bbb222","Name":"web","CPUPerc":"0.10%","MemPerc":"0.60%","MemUsage":"46MiB / 7.7GiB","NetIO":"2.4GB / 8.1GB","BlockIO":"12MB / 0B","PIDs":"5"}
`

const dockerInspect = `{"Id":"aaa111","Name":"/db","Created":"2026-10-25T10:00:00Z","Path":"postgres","Args":[],"RestartCount":0,"State":{"Status":"running"},"Config":{"Image":"postgres:16","Env":["POSTGRES_PASSWORD=do-not-show","PGDATA=/data"]},"NetworkSettings":{"Networks":{"backend":{}},"Ports":{"5432/tcp":null}},"Mounts":[{"Source":"/srv/db","Destination":"/data","Mode":"rw"}]}
`

const darwinStats = `17179869184
---
Mach Virtual Memory Statistics: (page size of 16384 bytes)
Pages free:                               50000.
Pages active:                            400000.
Pages inactive:                          200000.
Pages speculative:                        12144.
Pages wired down:                        150000.
---
CPU usage: 9.52% user, 14.28% sys, 76.19% idle
CPU usage: 12.50% user, 12.50% sys, 75.00% idle
`

// respond returns the canned output for a command the app runs.
func (s *Server) respond(command string) (string, uint32) {
	s.mu.Lock()
	s.commands = append(s.commands, command)
	osName, failing := s.os, slices.ContainsFunc(s.failing, func(f string) bool { return strings.Contains(command, f) })
	s.mu.Unlock()
	if failing {
		return "command failed\n", 1
	}
	switch {
	case strings.HasPrefix(command, "uname -s"):
		if osName == "" {
			return "uname: command not found\n", 127
		}
		return osName + "\n", 0
	case strings.Contains(command, "vm_stat") && osName == "Darwin":
		return darwinStats, 0
	case strings.Contains(command, "/proc/") && osName != "Linux":
		return "cat: /proc/stat: No such file or directory\n", 1
	case strings.Contains(command, "command -v docker"):
		return "docker\nhtop\n" + osName + "\n", 0
	case strings.Contains(command, "command -v"):
		return "yes\n", 0
	case strings.Contains(command, "ps -eo"):
		return procStat + "@@@\n" + procStat + "@@@\n" + procMeminfo + "@@@\n0.42 0.38 0.31 1/100 1234\n@@@\n1234567.00 100.00\n@@@\n" + psOutput, 0
	case strings.Contains(command, "/proc/stat"):
		return procStat + "---\n" + procMeminfo, 0
	case strings.HasPrefix(command, "df -P -B1") && osName != "Linux":
		return "df: illegal option -- B\nusage: df [-b | -H | -h | -k | -m | -g | -P] [-ailn] [-T type] [-t] [filesystem ...]\n", 1
	case strings.HasPrefix(command, "df -P -k") && osName == "Darwin":
		return darwinDf, 0
	case strings.HasPrefix(command, "df -P -k") && osName != "Linux":
		return "df: unknown option\n", 1
	case strings.HasPrefix(command, "df "):
		return dfOutput, 0
	case strings.HasPrefix(command, "docker ps"):
		return dockerPS, 0
	case strings.HasPrefix(command, "docker stats"):
		return dockerStats, 0
	case strings.HasPrefix(command, "docker inspect"):
		return dockerInspect, 0
	}
	return "", 127
}

// Setup describes a prepared test home directory.
type Setup struct {
	Home     string
	KeyPath  string
	FilesDir string
	Signer   ssh.Signer
}

// PrepareHome creates a home directory with an SSH key and sample remote files.
func PrepareHome(home string) (*Setup, error) {
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating .ssh: %w", err)
	}
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(private, "")
	if err != nil {
		return nil, fmt.Errorf("encoding key: %w", err)
	}
	keyPath := filepath.Join(sshDir, "id_fixture")
	if err := os.WriteFile(keyPath, pem.EncodeToMemory(block), 0o600); err != nil {
		return nil, fmt.Errorf("writing key: %w", err)
	}
	signer, err := ssh.NewSignerFromKey(private)
	if err != nil {
		return nil, fmt.Errorf("creating signer: %w", err)
	}
	files := filepath.Join(home, "remote")
	for path, content := range map[string]string{
		"app/main.go":        "package main\n",
		"logs/app.log":       "started\n",
		"README.md":          "# Demo\n",
		"deploy.sh":          "#!/bin/sh\necho deploy\n",
		"docker-compose.yml": "services: {}\n",
	} {
		full := filepath.Join(files, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return nil, fmt.Errorf("creating %s: %w", path, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			return nil, fmt.Errorf("writing %s: %w", path, err)
		}
	}
	return &Setup{Home: home, KeyPath: keyPath, FilesDir: files, Signer: signer}, nil
}

// PasswordUser can only log in to the fake server with Password, which proves a
// connection used a saved password and not the scenario's key.
const (
	PasswordUser = "password-user"
	Password     = "fixture-password"
)

// SSHConfig returns the SSH config of the test scenario for a server port. The
// "denied" tunnel's user gets through to a port nothing listens on.
func SSHConfig(port, closedPort int, keyPath string) string {
	host := func(meta []string, name string, serverPort int, forwards ...string) string {
		var b strings.Builder
		for _, line := range meta {
			b.WriteString("# stm:" + line + "\n")
		}
		fmt.Fprintf(&b, "Host %s\n    HostName 127.0.0.1\n    Port %d\n    User demo\n    IdentityFile %s\n", name, serverPort, keyPath)
		for _, forward := range forwards {
			b.WriteString(forward)
		}
		b.WriteString("\n")
		return b.String()
	}
	return host([]string{"group=Production"}, "prod-web", port,
		"    LocalForward 15432 127.0.0.1:5432\n",
		"    # stm:forward-protocol=rdp\n    LocalForward 13389 10.0.0.1:3389\n",
		"    # stm:forward-protocol=rdp\n    LocalForward 13390 10.0.0.2:3389\n",
		"    # stm:forward-protocol=ssh\n    LocalForward 12222 10.0.0.3:22\n",
		"    LocalForward 15900 10.0.0.4:5900\n",
	) + host([]string{"group=Production"}, "prod-db", port) +
		host([]string{"group=Staging"}, "stage-a", port) +
		host(nil, "broken-host", closedPort) +
		host(nil, "laptop", port)
}

// ControlHandler serves the test controls. direct, when set, reports the
// servers reached without SSH.
func ControlHandler(s *Server, direct *Direct) http.Handler {
	mux := http.NewServeMux()
	if direct != nil {
		mux.HandleFunc("/direct", direct.Handler)
	}
	mux.HandleFunc("/drop", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprintf(w, "%d", s.DropConnections())
	})
	mux.HandleFunc("/report", func(w http.ResponseWriter, r *http.Request) {
		fmt.Println("report:", r.URL.Query().Get("m"))
		w.Header().Set("Access-Control-Allow-Origin", "*")
	})
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "ok")
	})
	return mux
}
