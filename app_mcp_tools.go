package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/mcp"
	"ssh-tunnel-manager/internal/prefs"
)

// The MCP tools, in six groups. Each tool is read or write; the settings turn
// single tools on or off, and the ones that can do something irreversible ask
// the user first unless the user turned that off. Passwords, passphrases and
// private keys are never returned, and no tool accepts a host key.

type mcpGroup struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

var mcpGroups = []mcpGroup{
	{"tunnels", "Tunnels"},
	{"files", "Files"},
	{"commands", "Commands"},
	{"monitoring", "Monitoring"},
	{"logs", "Logs"},
	{"desktops", "Remote desktops"},
}

// Consent kinds: whether a tool can open the consent window.
const (
	consentNever     = ""
	consentAlways    = "always"
	consentSometimes = "sometimes"
)

type mcpTool struct {
	Name        string
	Title       string
	Group       string
	Description string
	Write       bool
	DefaultOn   bool
	// Targeted tools act on one tunnel or remote desktop, whose own level
	// decides; the others need the app's level.
	Targeted bool
	// Consent says when the tool asks the user first.
	Consent string
	// ConsentNote explains when, for the settings.
	ConsentNote string
	Destructive bool
	// LocalWrite marks a read of the server that writes a file on this
	// computer, so clients do not take it for read-only.
	LocalWrite bool
	Properties map[string]any
	Required   []string
	Run        func(*mcpCall) (any, error)
}

// needs is the level the tool needs.
func (t *mcpTool) needs() string {
	if t.Write {
		return prefs.MCPReadWrite
	}
	return prefs.MCPRead
}

func (t *mcpTool) describe() mcp.Tool {
	props := t.Properties
	if props == nil {
		props = map[string]any{}
	}
	schema := map[string]any{"type": "object", "properties": props}
	if len(t.Required) > 0 {
		schema["required"] = t.Required
	}
	return mcp.Tool{
		Name:        t.Name,
		Title:       t.Title,
		Description: t.Description,
		InputSchema: schema,
		Annotations: &mcp.ToolAnnotations{
			Title:           t.Title,
			ReadOnlyHint:    !t.Write && !t.LocalWrite,
			DestructiveHint: t.Destructive,
			IdempotentHint:  !t.Write && !t.LocalWrite,
		},
	}
}

func str(desc string) map[string]any { return map[string]any{"type": "string", "description": desc} }
func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}
func boolean(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}
func enum(desc string, values ...string) map[string]any {
	return map[string]any{"type": "string", "description": desc, "enum": values}
}

const tunnelArg = "The tunnel's name, as list_tunnels gives it."

var forwardSchema = map[string]any{
	"type": "object",
	"properties": map[string]any{
		"local_port":  integer("Port on 127.0.0.1 of this computer."),
		"remote_host": str("Host the SSH server connects to, such as 127.0.0.1 for the server itself."),
		"remote_port": integer("Port on the remote host."),
		"description": str("Optional note shown next to the forward."),
		"protocol":    enum("What runs on the remote end; empty infers it from the port.", "", "rdp", "ssh", "vnc", "none"),
	},
	"required": []string{"local_port", "remote_host", "remote_port"},
}

var mcpTools []*mcpTool
var mcpToolByName map[string]*mcpTool

func init() {
	mcpTools = []*mcpTool{
		// Tunnels
		{Name: "list_tunnels", Title: "List tunnels", Group: "tunnels", Targeted: true, DefaultOn: true,
			Description: "Lists the user's SSH tunnels: name, description, group, connection state and who holds it, " +
				"address, port forwards, assigned logins (user names only, never secrets) and the MCP level of each.",
			Run: toolListTunnels},
		{Name: "get_tunnel", Title: "Get a tunnel", Group: "tunnels", Targeted: true, DefaultOn: true,
			Description: "Returns one tunnel with all its details, as list_tunnels does.",
			Properties:  map[string]any{"tunnel": str(tunnelArg)}, Required: []string{"tunnel"},
			Run: toolGetTunnel},
		{Name: "connect_tunnel", Title: "Turn a tunnel on", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Description: "Connects a tunnel. By default the connection is held for this agent session: it closes when the session " +
				"ends or after 30 minutes unused. persistent: true turns the tunnel on like the user's switch, and it stays on.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "persistent": boolean("Keep the tunnel on after this session, like the user's switch.")},
			Required:   []string{"tunnel"}, Run: toolConnectTunnel},
		{Name: "disconnect_tunnel", Title: "Turn a tunnel off", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "when tool windows run over the connection",
			Description: "Disconnects a tunnel. Tool windows that run over its connection close; the user is asked first when there are any.",
			Properties:  map[string]any{"tunnel": str(tunnelArg)}, Required: []string{"tunnel"},
			Run: toolDisconnectTunnel},
		{Name: "add_tunnel", Title: "Add a tunnel", Group: "tunnels", Write: true, DefaultOn: true,
			Description: "Adds a tunnel (a Host block in ~/.ssh/config). The host key is checked on the first connection: " +
				"an unknown key waits for the user, and an agent can never accept one.",
			Properties: map[string]any{
				"name": str("Host alias, unique."), "host": str("Server address."), "port": integer("SSH port, 22 by default."),
				"user": str("User name."), "key_path": str("Path of the private key file; it is never read by this tool."),
				"group": str("Group in the app."), "description": str("Up to 500 characters."),
				"proxy_jump": str("ProxyJump hosts, as in ssh_config."),
				"forwards":   map[string]any{"type": "array", "items": forwardSchema, "description": "Local port forwards."},
			},
			Required: []string{"name", "host"}, Run: toolAddTunnel},
		{Name: "update_tunnel", Title: "Edit a tunnel", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "when it changes the server, port, user, key or jump hosts",
			Description: "Changes a tunnel's settings. Only the fields given change. Changing the connection settings of a connected " +
				"tunnel reconnects it; the description, group and auto-connect do not. Changing the server, port, user, key or jump hosts asks the user first.",
			Properties: map[string]any{
				"tunnel": str(tunnelArg), "new_name": str("New host alias."), "host": str("Server address."), "port": integer("SSH port."),
				"user": str("User name."), "key_path": str("Path of the private key file."), "group": str("Group; empty removes it."),
				"description": str("Up to 500 characters; empty removes it."), "proxy_jump": str("ProxyJump hosts; empty removes them."),
				"auto_connect": boolean("Connect when the app starts."),
			},
			Required: []string{"tunnel"}, Run: toolUpdateTunnel},
		{Name: "set_description", Title: "Set a description", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Description: "Sets the description of a tunnel or of a remote desktop reached without SSH (as list_remote_desktops names it). " +
				"Up to 500 characters over several lines; empty removes it.",
			Properties: map[string]any{"target": str("Tunnel name, or the id of a remote desktop (rd:<name>)."), "description": str("The new description.")},
			Required:   []string{"target", "description"}, Run: toolSetDescription},
		{Name: "delete_tunnel", Title: "Delete a tunnel", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true, Destructive: true,
			Consent: consentAlways, Description: "Deletes a tunnel and its Host block from the SSH config. The user is asked first.",
			Properties: map[string]any{"tunnel": str(tunnelArg)}, Required: []string{"tunnel"}, Run: toolDeleteTunnel},
		{Name: "add_forward", Title: "Add a port forward", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Description: "Adds a local port forward to a tunnel. A connected tunnel reconnects to apply it.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "local_port": forwardSchema["properties"].(map[string]any)["local_port"],
				"remote_host": forwardSchema["properties"].(map[string]any)["remote_host"], "remote_port": forwardSchema["properties"].(map[string]any)["remote_port"],
				"description": forwardSchema["properties"].(map[string]any)["description"], "protocol": forwardSchema["properties"].(map[string]any)["protocol"]},
			Required: []string{"tunnel", "local_port", "remote_host", "remote_port"}, Run: toolAddForward},
		{Name: "update_forward", Title: "Edit a port forward", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true,
			Description: "Changes a port forward, chosen by its index from get_tunnel. Only the fields given change.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "index": integer("The forward's index from get_tunnel."),
				"local_port": integer("Port on 127.0.0.1."), "remote_host": str("Remote host."), "remote_port": integer("Remote port."),
				"description": str("Note."), "protocol": enum("Protocol.", "", "rdp", "ssh", "vnc", "none")},
			Required: []string{"tunnel", "index"}, Run: toolUpdateForward},
		{Name: "delete_forward", Title: "Delete a port forward", Group: "tunnels", Write: true, Targeted: true, DefaultOn: true, Destructive: true,
			Consent: consentAlways, Description: "Deletes a port forward, chosen by its index from get_tunnel. The user is asked first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "index": integer("The forward's index from get_tunnel.")},
			Required:   []string{"tunnel", "index"}, Run: toolDeleteForward},
		{Name: "export_config", Title: "Export the config", Group: "tunnels", DefaultOn: true,
			Description: "Returns the SSH config text of the tunnels and remote desktops agents may see, as the app's Export writes it: " +
				"Host blocks with the app's # stm: comments, and the remote desktops section. No passwords, passphrases, logins or ProxyCommand lines.",
			Run: toolExportConfig},
		{Name: "import_config", Title: "Sync the config from a file", Group: "tunnels", Write: true, DefaultOn: true, Destructive: true,
			Consent: consentAlways, ConsentNote: "always, showing the whole change",
			Description: "Makes the app's tunnels match an SSH config text, such as export_config gave on another computer: " +
				"adds the hosts that are new, changes the ones that differ and deletes the ones the text leaves out. " +
				"Remote desktops are synced only when the text has a remote desktops section. Tunnels the user limited for agents stay " +
				"as they are, and a ProxyCommand cannot be added or changed. dry_run returns the plan without changing anything; otherwise the user is asked first, with the whole change.",
			Properties: map[string]any{"config": str("The SSH config text, at most 1 MB."),
				"dry_run": boolean("Only return what would change.")},
			Required: []string{"config"}, Run: toolImportConfig},

		// Files
		{Name: "list_dir", Title: "List a directory", Group: "files", Targeted: true, DefaultOn: true,
			Description: "Lists a remote directory over SFTP. Paths may be absolute or relative to the remote home directory. " +
				"A tunnel that is off is connected for this session.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "path": str("Directory; the home directory when empty.")},
			Required:   []string{"tunnel"}, Run: toolListDir},
		{Name: "read_file", Title: "Read a file", Group: "files", Targeted: true, DefaultOn: true,
			Description: "Reads a remote text file, at most 1 MB per call; offset and limit are in bytes, and nextOffset says where to go on. " +
				"For a binary file only its type and size are returned.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "path": str("File path."),
				"offset": integer("First byte to read, 0 by default."), "limit": integer("Most bytes to read, at most 1048576 (the default).")},
			Required: []string{"tunnel", "path"}, Run: toolReadFile},
		{Name: "file_info", Title: "File details", Group: "files", Targeted: true, DefaultOn: true,
			Description: "Returns a remote file's or directory's size, mode, type and modification time.",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "path": str("Path.")}, Required: []string{"tunnel", "path"},
			Run: toolFileInfo},
		{Name: "download_file", Title: "Download a file", Group: "files", Targeted: true, DefaultOn: true, LocalWrite: true,
			Consent: consentSometimes, ConsentNote: "when the local file exists",
			Description: "Copies a remote file to a path on this computer, of any size; its content does not pass through the conversation. " +
				"Overwriting an existing local file asks the user first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "remote_path": str("Remote file."), "local_path": str("Absolute path on this computer.")},
			Required:   []string{"tunnel", "remote_path", "local_path"}, Run: toolDownload},
		{Name: "write_file", Title: "Write a file", Group: "files", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "when the file exists",
			Description: "Writes text, at most 1 MB, to a remote file. A new file is created; overwriting an existing one asks the user first.",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "path": str("File path."), "content": str("The whole new content.")},
			Required:    []string{"tunnel", "path", "content"}, Run: toolWriteFile},
		{Name: "upload_file", Title: "Upload a file", Group: "files", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "when the remote file exists",
			Description: "Copies a file from this computer to a remote path, of any size; its content does not pass through the conversation. " +
				"Overwriting an existing remote file asks the user first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "local_path": str("Absolute path on this computer."), "remote_path": str("Remote file path.")},
			Required:   []string{"tunnel", "local_path", "remote_path"}, Run: toolUpload},
		{Name: "make_dir", Title: "Create a directory", Group: "files", Write: true, Targeted: true, DefaultOn: true,
			Description: "Creates a remote directory.",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "path": str("Directory path.")}, Required: []string{"tunnel", "path"},
			Run: toolMakeDir},
		{Name: "rename_path", Title: "Rename or move", Group: "files", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "when the target exists",
			Description: "Renames or moves a remote file or directory. Replacing an existing target asks the user first.",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "from": str("Current path."), "to": str("New path.")},
			Required:    []string{"tunnel", "from", "to"}, Run: toolRename},
		{Name: "delete_path", Title: "Delete a file or directory", Group: "files", Write: true, Targeted: true, DefaultOn: true, Destructive: true,
			Consent: consentAlways, Description: "Deletes a remote file, or a directory with everything in it. The user is asked first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "path": str("Path.")}, Required: []string{"tunnel", "path"},
			Run: toolDelete},

		// Commands
		{Name: "run_command", Title: "Run a command", Group: "commands", Write: true, Targeted: true, Destructive: true,
			Consent: consentAlways,
			Description: "Runs a shell command on the tunnel's server, without a terminal and with no input, and returns its exit code, " +
				"stdout and stderr (each at most 128 KB: the beginning and the end). The time limit is 60 s by default, at most 600 s. " +
				"A command that asks for input, such as a sudo password, cannot get it: use sudo -n. The user is asked first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "command": str("The command line, run by the user's login shell."),
				"timeout_seconds": integer("Time limit in seconds, 60 by default, at most 600.")},
			Required: []string{"tunnel", "command"}, Run: toolRunCommand},

		// Monitoring
		{Name: "get_server_stats", Title: "Server load", Group: "monitoring", Targeted: true, DefaultOn: true,
			Description: "Returns the server's CPU and memory use and its disks.",
			Properties:  map[string]any{"tunnel": str(tunnelArg)}, Required: []string{"tunnel"}, Run: toolServerStats},
		{Name: "list_processes", Title: "List processes", Group: "monitoring", Targeted: true, DefaultOn: true,
			Description: "Lists the server's processes with CPU and memory use, the busiest first (Linux servers).",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "limit": integer("Most processes to return, at most and by default the 40 busiest.")},
			Required:    []string{"tunnel"}, Run: toolListProcesses},
		{Name: "list_containers", Title: "List Docker containers", Group: "monitoring", Targeted: true, DefaultOn: true,
			Description: "Lists the server's Docker containers with their state and resource use.",
			Properties:  map[string]any{"tunnel": str(tunnelArg)}, Required: []string{"tunnel"}, Run: toolListContainers},
		{Name: "container_action", Title: "Start or stop a container", Group: "monitoring", Write: true, Targeted: true, DefaultOn: true,
			Consent: consentSometimes, ConsentNote: "to stop or restart", Destructive: true,
			Description: "Starts, stops or restarts a Docker container. Stopping and restarting ask the user first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "container": str("Container ID or name."),
				"action": enum("What to do.", "start", "stop", "restart")},
			Required: []string{"tunnel", "container", "action"}, Run: toolContainerAction},
		{Name: "kill_process", Title: "Kill a process", Group: "monitoring", Write: true, Targeted: true, DefaultOn: true, Destructive: true,
			Consent: consentAlways, Description: "Sends a signal to a process on the server, TERM by default. The user is asked first.",
			Properties: map[string]any{"tunnel": str(tunnelArg), "pid": integer("Process ID."),
				"signal": enum("Signal, TERM by default.", "TERM", "KILL", "HUP", "INT")},
			Required: []string{"tunnel", "pid"}, Run: toolKillProcess},

		// Logs
		{Name: "get_tunnel_logs", Title: "Tunnel log", Group: "logs", Targeted: true, DefaultOn: true,
			Description: "Returns a tunnel's connection and error log from this run of the app, the newest last.",
			Properties:  map[string]any{"tunnel": str(tunnelArg), "limit": integer("Most entries, 100 by default.")},
			Required:    []string{"tunnel"}, Run: toolTunnelLogs},

		// Remote desktops
		{Name: "list_remote_desktops", Title: "List remote desktops", Group: "desktops", Targeted: true, DefaultOn: true,
			Description: "Lists the remote desktops (RDP, VNC) the app can open: machines reached directly, and those reached through " +
				"a tunnel's host or forwards, with their state.",
			Run: toolListDesktops},
		{Name: "open_remote_desktop", Title: "Open a remote desktop", Group: "desktops", Write: true, Targeted: true, DefaultOn: true,
			Description: "Opens a remote desktop viewer window for the user. The agent does not see or control the screen.",
			Properties: map[string]any{"target": str("A remote desktop id (rd:<name>) or a tunnel name, as list_remote_desktops gives them."),
				"protocol":    enum("rdp or vnc, for a tunnel.", "rdp", "vnc"),
				"remote_host": str("For a forward of a tunnel: its remote host."), "remote_port": integer("For a forward: its remote port.")},
			Required: []string{"target"}, Run: toolOpenDesktop},
	}
	mcpToolByName = make(map[string]*mcpTool, len(mcpTools))
	for _, t := range mcpTools {
		mcpToolByName[t.Name] = t
	}
}

// decode reads the call's arguments into v, and refuses unknown fields so a
// misspelt argument is not silently ignored.
func (call *mcpCall) decode(v any) error {
	raw := call.args
	if len(bytes.TrimSpace(raw)) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		raw = json.RawMessage("{}")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid arguments for %s: %w", call.tool.Name, err)
	}
	return nil
}

// tunnel finds a tunnel the call may use.
func (call *mcpCall) tunnel(name string) (config.TunnelConfig, error) {
	cfg, ok := call.app.store.GetTunnel(name)
	if !ok {
		return config.TunnelConfig{}, fmt.Errorf("no tunnel named %q; call list_tunnels for the names", name)
	}
	if err := call.app.checkMCPAllowed(call, cfg.ID); err != nil {
		return config.TunnelConfig{}, err
	}
	return cfg, nil
}

// connected finds a tunnel and makes sure its connection is up.
func (call *mcpCall) connected(name string) (config.TunnelConfig, error) {
	cfg, err := call.tunnel(name)
	if err != nil {
		return cfg, err
	}
	if err := call.app.ensureAgentConnection(call.ctx, call.session.ID, cfg.ID); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// displayTarget names a tunnel or remote desktop in messages.
func displayTarget(id string) string {
	if id == "" {
		return "the app's tunnels"
	}
	if isRemoteDesktopID(id) {
		return "remote desktop " + strings.TrimPrefix(id, config.RemoteDesktopIDPrefix)
	}
	return "tunnel " + id
}

func keyName(path string) string {
	if path == "" {
		return ""
	}
	return filepath.Base(path)
}
