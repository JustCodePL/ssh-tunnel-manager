package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"ssh-tunnel-manager/internal/config"
	"ssh-tunnel-manager/internal/mcp"
	"ssh-tunnel-manager/internal/prefs"
)

func mcpTestSession() *mcp.Session {
	return &mcp.Session{ID: "mcp-test", Client: mcp.ClientInfo{Name: "test-agent", Version: "1"}}
}

func callMCP(t *testing.T, app *App, tool string, args any) mcp.ToolResult {
	t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	return mcpHandler{app}.CallTool(context.Background(), mcpTestSession(), tool, raw)
}

func resultText(r mcp.ToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text)
	}
	return b.String()
}

func listedTools(app *App) map[string]bool {
	out := map[string]bool{}
	for _, tool := range (mcpHandler{app}).ListTools(mcpTestSession()) {
		out[tool.Name] = true
	}
	return out
}

func setMCPLevel(t *testing.T, app *App, level string) {
	t.Helper()
	if err := app.SetMCPLevel(level); err != nil {
		t.Fatal(err)
	}
}

func setTunnelMCP(t *testing.T, app *App, id, level string) {
	t.Helper()
	settings := app.GetTunnelSettings(id)
	settings.MCP = level
	if err := app.SetTunnelSettings(id, settings); err != nil {
		t.Fatal(err)
	}
}

func TestMCPOffByDefaultListsOnlyStatus(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	tools := listedTools(app)
	if len(tools) != 1 || !tools[mcp.StatusToolName] {
		t.Fatalf("tools with MCP off = %v, want only status", tools)
	}
	r := callMCP(t, app, "list_tunnels", map[string]any{})
	if !r.IsError || !strings.Contains(resultText(r), mcp.DisabledMessage) {
		t.Fatalf("list_tunnels with MCP off = %q", resultText(r))
	}
	status := callMCP(t, app, mcp.StatusToolName, nil)
	if status.IsError || !strings.Contains(resultText(status), `"enabled": false`) {
		t.Fatalf("status = %s", resultText(status))
	}
}

func TestMCPReadOnlyHidesAndRefusesWriteTools(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	setMCPLevel(t, app, prefs.MCPRead)
	tools := listedTools(app)
	if !tools["list_tunnels"] || !tools["read_file"] {
		t.Fatalf("read tools missing: %v", tools)
	}
	for _, name := range []string{"connect_tunnel", "write_file", "delete_tunnel", "run_command"} {
		if tools[name] {
			t.Errorf("%s listed at Read only", name)
		}
	}
	r := callMCP(t, app, "list_tunnels", map[string]any{})
	if r.IsError || !strings.Contains(resultText(r), `"name": "alpha"`) {
		t.Fatalf("list_tunnels = %s", resultText(r))
	}
	r = callMCP(t, app, "add_tunnel", map[string]any{"name": "beta", "host": "example.com"})
	if !r.IsError || !strings.Contains(resultText(r), "Read & write") {
		t.Fatalf("add_tunnel at Read only = %s", resultText(r))
	}
	if _, ok := app.store.GetTunnel("beta"); ok {
		t.Fatal("add_tunnel at Read only added a tunnel")
	}
}

func TestMCPCommandsAreOffByDefaultAtEveryLevel(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	setMCPLevel(t, app, prefs.MCPBypass)
	if listedTools(app)["run_command"] {
		t.Fatal("run_command listed without the user turning it on")
	}
	r := callMCP(t, app, "run_command", map[string]any{"tunnel": "alpha", "command": "true"})
	if !r.IsError || !strings.Contains(resultText(r), "turned the tool run_command off") {
		t.Fatalf("run_command = %s", resultText(r))
	}
	if err := app.SetMCPToolsEnabled([]string{"run_command"}, true); err != nil {
		t.Fatal(err)
	}
	if !listedTools(app)["run_command"] {
		t.Fatal("run_command not listed after the user turned it on")
	}
}

func TestMCPTunnelOverrides(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""), demoTunnel("hidden", ""), demoTunnel("writable", ""))
	setMCPLevel(t, app, prefs.MCPRead)
	setTunnelMCP(t, app, "hidden", prefs.MCPOff)
	setTunnelMCP(t, app, "writable", prefs.MCPReadWrite)

	list := resultText(callMCP(t, app, "list_tunnels", map[string]any{}))
	if strings.Contains(list, `"hidden"`) || !strings.Contains(list, `"writable"`) {
		t.Fatalf("list_tunnels = %s", list)
	}
	if r := callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "hidden"}); !r.IsError {
		t.Fatalf("get_tunnel on a tunnel with MCP off = %s", resultText(r))
	}
	// A tunnel's higher level lists the write tools; they work only there.
	if !listedTools(app)["set_description"] {
		t.Fatal("set_description not listed with a writable tunnel")
	}
	if r := callMCP(t, app, "set_description", map[string]any{"target": "writable", "description": "db\nprimary"}); r.IsError {
		t.Fatalf("set_description on a writable tunnel = %s", resultText(r))
	}
	if got, _ := app.store.GetTunnel("writable"); got.Description != "db\nprimary" {
		t.Fatalf("description = %q", got.Description)
	}
	if r := callMCP(t, app, "set_description", map[string]any{"target": "alpha", "description": "x"}); !r.IsError {
		t.Fatalf("set_description on a read-only tunnel = %s", resultText(r))
	}
	// With the app's level off, a tunnel's override does not turn MCP on.
	setMCPLevel(t, app, prefs.MCPOff)
	if r := callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "writable"}); !r.IsError {
		t.Fatal("a tunnel override worked with MCP off")
	}
	if err := app.SetTunnelSettings("alpha", prefs.TunnelSettings{MCP: "everything"}); err == nil {
		t.Fatal("an unknown MCP level was accepted")
	}
}

func TestMCPRejectsUnknownArguments(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	setMCPLevel(t, app, prefs.MCPRead)
	r := callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "alpha", "tunel": "x"})
	if !r.IsError || !strings.Contains(resultText(r), "unknown field") {
		t.Fatalf("get_tunnel with a misspelt argument = %s", resultText(r))
	}
	if r := callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "nope"}); !r.IsError {
		t.Fatal("get_tunnel found a tunnel that does not exist")
	}
}

func TestMCPListsLoginsWithoutSecrets(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", "", rdpForward("10.0.0.5", 13389)))
	setMCPLevel(t, app, prefs.MCPRead)
	login, err := app.SaveCredential(CredentialInput{Name: "Admin", Username: "administrator", Domain: "CORP",
		Password: "s3cret-value", Protocols: []string{config.ForwardProtocolRDP, config.ForwardProtocolSSH}})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.BindCredential(config.ForwardProtocolSSH, "alpha", ForwardTarget{}, login.ID); err != nil {
		t.Fatal(err)
	}
	if err := app.BindCredential(config.ForwardProtocolRDP, "alpha", ForwardTarget{RemoteHost: "10.0.0.5", RemotePort: 3389}, login.ID); err != nil {
		t.Fatal(err)
	}
	text := resultText(callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "alpha"}))
	if strings.Contains(text, "s3cret-value") {
		t.Fatal("get_tunnel returned a password")
	}
	for _, want := range []string{`"user": "administrator"`, `"domain": "CORP"`, `"target": "10.0.0.5:3389"`, `"login": "Admin"`} {
		if !strings.Contains(text, want) {
			t.Errorf("get_tunnel lacks %s: %s", want, text)
		}
	}
}

// answerNextConsent answers the next consent request the app shows.
func answerNextConsent(t *testing.T, app *App, answer string) <-chan ConsentRequest {
	t.Helper()
	seen := make(chan ConsentRequest, 1)
	go func() {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if reqs := app.GetConsentRequests(); len(reqs) > 0 {
				seen <- reqs[0]
				_ = app.AnswerConsent(reqs[0].ID, answer)
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		close(seen)
	}()
	return seen
}

func TestMCPConsent(t *testing.T) {
	app := newTestApp(t, demoTunnel("one", ""), demoTunnel("two", ""), demoTunnel("three", ""), demoTunnel("four", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)

	seen := answerNextConsent(t, app, ConsentDeny)
	r := callMCP(t, app, "delete_tunnel", map[string]any{"tunnel": "one"})
	req := <-seen
	if !r.IsError || !strings.Contains(resultText(r), "denied") {
		t.Fatalf("denied delete_tunnel = %s", resultText(r))
	}
	if req.Tool != "delete_tunnel" || req.Client != "test-agent" || !strings.Contains(req.Detail, "Host one") {
		t.Fatalf("consent request = %+v", req)
	}
	if _, ok := app.store.GetTunnel("one"); !ok {
		t.Fatal("a denied delete removed the tunnel")
	}

	seen = answerNextConsent(t, app, ConsentAllow)
	if r := callMCP(t, app, "delete_tunnel", map[string]any{"tunnel": "one"}); r.IsError {
		t.Fatalf("allowed delete_tunnel = %s", resultText(r))
	}
	<-seen
	if _, ok := app.store.GetTunnel("one"); ok {
		t.Fatal("an allowed delete kept the tunnel")
	}

	// Allow for this session covers the same tool on the same target only.
	seen = answerNextConsent(t, app, ConsentSession)
	add := map[string]any{"tunnel": "two", "local_port": 15432, "remote_host": "db", "remote_port": 5432}
	if r := callMCP(t, app, "add_forward", add); r.IsError {
		t.Fatalf("add_forward = %s", resultText(r))
	}
	add["local_port"], add["remote_port"] = 16379, 6379
	if r := callMCP(t, app, "add_forward", add); r.IsError {
		t.Fatalf("add_forward = %s", resultText(r))
	}
	if r := callMCP(t, app, "delete_forward", map[string]any{"tunnel": "two", "index": 0}); r.IsError {
		t.Fatalf("delete_forward = %s", resultText(r))
	}
	<-seen
	if r := callMCP(t, app, "delete_forward", map[string]any{"tunnel": "two", "index": 0}); r.IsError {
		t.Fatalf("second delete_forward in the session = %s", resultText(r))
	}
	if got, _ := app.store.GetTunnel("two"); len(got.PortForwards) != 0 {
		t.Fatalf("forwards left = %v", got.PortForwards)
	}

	// Ask first off, and Bypass, skip the window.
	if err := app.SetMCPAskFirst("delete_tunnel", false); err != nil {
		t.Fatal(err)
	}
	if r := callMCP(t, app, "delete_tunnel", map[string]any{"tunnel": "three"}); r.IsError {
		t.Fatalf("delete_tunnel without Ask first = %s", resultText(r))
	}
	if err := app.SetMCPAskFirst("delete_tunnel", true); err != nil {
		t.Fatal(err)
	}
	setTunnelMCP(t, app, "four", prefs.MCPBypass)
	if r := callMCP(t, app, "delete_tunnel", map[string]any{"tunnel": "four"}); r.IsError {
		t.Fatalf("delete_tunnel at Bypass = %s", resultText(r))
	}
	if n := len(app.GetConsentRequests()); n != 0 {
		t.Fatalf("%d consent requests left", n)
	}

	var results []string
	for _, e := range app.GetMCPLog("", "") {
		if e.Tool == "delete_tunnel" {
			results = append(results, e.Result)
		}
	}
	want := []string{mcpResultDenied, mcpResultAllowed, mcpResultOK, mcpResultOK}
	if strings.Join(results, ",") != strings.Join(want, ",") {
		t.Fatalf("logged results = %v, want %v", results, want)
	}
}

func TestMCPConsentEndsWithTheCall(t *testing.T) {
	app := newTestApp(t, demoTunnel("one", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan mcp.ToolResult, 1)
	go func() {
		done <- mcpHandler{app}.CallTool(ctx, mcpTestSession(), "delete_tunnel", json.RawMessage(`{"tunnel":"one"}`))
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(app.GetConsentRequests()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	if r := <-done; !r.IsError {
		t.Fatal("a cancelled call succeeded")
	}
	if n := len(app.GetConsentRequests()); n != 0 {
		t.Fatalf("%d consent requests left after the call ended", n)
	}
	if _, ok := app.store.GetTunnel("one"); !ok {
		t.Fatal("a cancelled call deleted the tunnel")
	}
}

func TestMCPLogSummarizesContent(t *testing.T) {
	got := summarizeArgs(json.RawMessage(`{"tunnel":"a","path":"/x","content":"` + strings.Repeat("y", 5000) + `"}`))
	if strings.Contains(got, "yyyy") || !strings.Contains(got, "5000 bytes") {
		t.Fatalf("summarizeArgs = %q", got)
	}
}

func TestMCPClientConfig(t *testing.T) {
	command, jsonConfig := mcpClientConfig("/Applications/SSH Tunnel Manager.app/Contents/MacOS/ssh-tunnel-manager")
	if command != `claude mcp add stm -- "/Applications/SSH Tunnel Manager.app/Contents/MacOS/ssh-tunnel-manager" mcp` {
		t.Fatalf("command = %s", command)
	}
	var parsed struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(jsonConfig), &parsed); err != nil {
		t.Fatal(err)
	}
	if s := parsed.MCPServers["stm"]; s.Args[0] != "mcp" || !strings.HasSuffix(s.Command, "ssh-tunnel-manager") {
		t.Fatalf("json = %s", jsonConfig)
	}
}

func TestMCPToolCatalogIsConsistent(t *testing.T) {
	groups := map[string]bool{}
	for _, g := range mcpGroups {
		groups[g.ID] = true
	}
	for _, tool := range mcpTools {
		if !groups[tool.Group] {
			t.Errorf("%s has unknown group %q", tool.Name, tool.Group)
		}
		if tool.Run == nil || tool.Description == "" || tool.Title == "" {
			t.Errorf("%s is incomplete", tool.Name)
		}
		if tool.Consent != consentNever && !tool.Write && tool.Name != "download_file" {
			t.Errorf("%s asks first but is a read tool", tool.Name)
		}
		for _, req := range tool.Required {
			if _, ok := tool.Properties[req]; !ok {
				t.Errorf("%s requires %s, which it does not describe", tool.Name, req)
			}
		}
		if tool.Group == "commands" && tool.DefaultOn {
			t.Errorf("%s is on by default", tool.Name)
		}
	}
}

func TestMCPKeepsKeysOnThisComputer(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	home, _ := os.UserHomeDir()
	sshDir := filepath.Join(home, ".ssh")
	if err := os.MkdirAll(sshDir, 0o700); err != nil {
		t.Fatal(err)
	}
	key := filepath.Join(t.TempDir(), "deploy-key")
	if err := os.WriteFile(key, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plain := filepath.Join(t.TempDir(), "notes.txt")
	if err := os.WriteFile(plain, []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := app.refuseSecretFile(key); err == nil {
		t.Error("a private key may be uploaded")
	}
	if err := app.refuseSecretFile(filepath.Join(sshDir, "config")); err == nil {
		t.Error("~/.ssh/config may be uploaded")
	}
	if err := app.refuseSecretFile(plain); err != nil {
		t.Errorf("a plain file is refused: %v", err)
	}
	if !insideSSHDir(filepath.Join(sshDir, "new-file")) || insideSSHDir(plain) {
		t.Error("insideSSHDir is wrong")
	}
}

func TestMCPRefusesFieldsThatBreakTheSSHConfig(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	bad := []map[string]any{
		{"name": "evil", "host": "h\n  ProxyCommand touch /tmp/x"},
		{"name": "evil", "host": "h", "user": "u ProxyCommand"},
		{"name": "evil", "host": "h", "proxy_jump": "j\rx"},
		{"name": "evil", "host": "h", "key_path": "/k\nLocalCommand x"},
		{"name": "evil", "host": "h", "group": "g x"},
		{"name": "evil", "host": "h", "port": 70000},
		{"name": "evil", "host": "h", "forwards": []map[string]any{{"local_port": 1, "remote_host": "db x", "remote_port": 5}}},
		{"name": "evil", "host": "h", "forwards": []map[string]any{{"local_port": 1, "remote_host": "db", "remote_port": 5, "description": "a\nProxyCommand x"}}},
	}
	for _, args := range bad {
		if r := callMCP(t, app, "add_tunnel", args); !r.IsError {
			t.Errorf("add_tunnel %v was accepted", args)
		}
	}
	if _, ok := app.store.GetTunnel("evil"); ok {
		t.Fatal("a refused tunnel was saved")
	}
	if r := callMCP(t, app, "update_tunnel", map[string]any{"tunnel": "alpha", "host": "h\nProxyCommand x"}); !r.IsError {
		t.Error("update_tunnel accepted a line break in host")
	}
	if r := callMCP(t, app, "add_forward", map[string]any{"tunnel": "alpha", "local_port": 15432, "remote_host": "db", "remote_port": 5432, "description": "x\nHost *"}); !r.IsError {
		t.Error("add_forward accepted a line break in the description")
	}
	// A description is free text: line breaks are written as separate
	// comment lines.
	if r := callMCP(t, app, "set_description", map[string]any{"target": "alpha", "description": "line one\nline two"}); r.IsError {
		t.Errorf("set_description = %s", resultText(r))
	}
	if r := callMCP(t, app, "add_tunnel", map[string]any{"name": "good", "host": "db.example.com", "port": 2222, "user": "deploy"}); r.IsError {
		t.Errorf("a valid add_tunnel = %s", resultText(r))
	}
}

func TestMCPProtectedLocalPaths(t *testing.T) {
	newTestApp(t)
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".ssh"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		filepath.Join(home, ".ssh", "authorized_keys"),
		filepath.Join(home, ".ssh", "new", "deeper"),
		filepath.Join(home, ".ssh", ".", "config"),
		filepath.Join(home, ".zshrc"),
		filepath.Join(home, ".config", "ssh-tunnel-manager", "prefs.json"),
	} {
		if protectedLocalPath(p) == "" {
			t.Errorf("%s is not protected", p)
		}
	}
	// On a case-insensitive file system (macOS) ~/.SSH is ~/.ssh.
	upper := filepath.Join(home, ".SSH", "authorized_keys")
	if _, err := os.Stat(filepath.Join(home, ".SSH")); err == nil && protectedLocalPath(upper) == "" {
		t.Errorf("%s is not protected", upper)
	}
	for _, p := range []string{filepath.Join(home, ".bash_aliases"), filepath.Join(home, ".config", "git", "config"),
		filepath.Join(home, "Library", "LaunchAgents", "x.plist"), filepath.Join(home, "Documents", "PowerShell", "profile.ps1")} {
		if protectedLocalPath(p) == "" {
			t.Errorf("%s is not protected", p)
		}
	}
	// A symbolic link into a hidden folder counts as the folder.
	if err := os.MkdirAll(filepath.Join(home, ".config", "git"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, ".config"), filepath.Join(home, "cfg")); err != nil {
		t.Fatal(err)
	}
	if protectedLocalPath(filepath.Join(home, "cfg", "git", "config")) == "" {
		t.Error("a link into ~/.config is not protected")
	}
	for _, p := range []string{filepath.Join(home, "Downloads", "dump.sql"), filepath.Join(home, "Documents", "notes.txt"), filepath.Join(t.TempDir(), "x")} {
		if why := protectedLocalPath(p); why != "" {
			t.Errorf("%s is protected as %s", p, why)
		}
	}
}

func TestTrimPartialRune(t *testing.T) {
	full := []byte("zażółć")
	for _, tc := range []struct {
		in   []byte
		want string
	}{
		{full, "zażółć"},
		{full[:len(full)-1], "zażół"},
		{[]byte("ab\xff\xfecd"), "ab\xff\xfecd"},
		{[]byte("abc\xe2\x82"), "abc"},
		{[]byte(""), ""},
	} {
		if got := string(trimPartialRune(tc.in)); got != tc.want {
			t.Errorf("trimPartialRune(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestAgentHoldsSurviveATunnelRename(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	since := time.Now()
	app.holdMu.Lock()
	app.agentHeld["alpha"] = map[string]time.Time{"s1": since}
	app.agentOpened["alpha"] = true
	app.holdMu.Unlock()

	holds := app.takeAgentHolds("alpha")
	if len(holds) != 1 || app.isAgentHeld("alpha") {
		t.Fatalf("takeAgentHolds = %v, still held %v", holds, app.isAgentHeld("alpha"))
	}
	app.restoreAgentHolds("beta", holds)
	if !app.isAgentHeld("beta") || app.isAgentHeld("alpha") {
		t.Fatal("the holds did not move to the new name")
	}

	// A connection the user turned on stays the user's.
	app.holdMu.Lock()
	app.userOn["beta"] = true
	app.holdMu.Unlock()
	if holds := app.takeAgentHolds("beta"); holds != nil {
		t.Fatalf("took the holds of a tunnel the user turned on: %v", holds)
	}
}

func TestMCPSessionAllowanceIsPerClient(t *testing.T) {
	app := newTestApp(t, demoTunnel("two", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	add := func(port int) {
		args := map[string]any{"tunnel": "two", "local_port": port, "remote_host": "db", "remote_port": port}
		if r := callMCP(t, app, "add_forward", args); r.IsError {
			t.Fatalf("add_forward = %s", resultText(r))
		}
	}
	add(15001)
	add(15002)
	add(15003)

	seen := answerNextConsent(t, app, ConsentSession)
	if r := callMCP(t, app, "delete_forward", map[string]any{"tunnel": "two", "index": 0}); r.IsError {
		t.Fatalf("delete_forward = %s", resultText(r))
	}
	<-seen

	// Another client asks again.
	other := &mcp.Session{ID: "mcp-other", Client: mcp.ClientInfo{Name: "other-agent"}}
	seen = answerNextConsent(t, app, ConsentDeny)
	r := mcpHandler{app}.CallTool(context.Background(), other, "delete_forward", json.RawMessage(`{"tunnel":"two","index":0}`))
	if req := <-seen; req.Client != "other-agent" || !r.IsError {
		t.Fatalf("another client was not asked: %+v, %s", req, resultText(r))
	}

	// A changed setting asks the first client again.
	if err := app.SetMCPToolsEnabled([]string{"run_command"}, true); err != nil {
		t.Fatal(err)
	}
	seen = answerNextConsent(t, app, ConsentDeny)
	if r := callMCP(t, app, "delete_forward", map[string]any{"tunnel": "two", "index": 0}); !r.IsError {
		t.Fatalf("delete_forward after a settings change was not asked: %s", resultText(r))
	}
	if req := <-seen; req.Tool != "delete_forward" {
		t.Fatalf("consent request = %+v", req)
	}
}

func TestMCPDownloadIsNotReadOnly(t *testing.T) {
	for _, tool := range mcpTools {
		if tool.Name == "download_file" {
			if d := tool.describe(); d.Annotations.ReadOnlyHint {
				t.Fatal("download_file is annotated read-only although it writes a local file")
			}
			return
		}
	}
	t.Fatal("no download_file tool")
}

func TestMCPRetargetingATunnelAsksFirst(t *testing.T) {
	app := newTestApp(t, demoTunnel("staging", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)

	// The description changes nothing about the server: no window.
	if r := callMCP(t, app, "update_tunnel", map[string]any{"tunnel": "staging", "description": "test box"}); r.IsError {
		t.Fatalf("update_tunnel description = %s", resultText(r))
	}
	if n := len(app.GetConsentRequests()); n != 0 {
		t.Fatalf("%d consent requests for a description", n)
	}

	seen := answerNextConsent(t, app, ConsentDeny)
	r := callMCP(t, app, "update_tunnel", map[string]any{"tunnel": "staging", "host": "prod.example.com"})
	req := <-seen
	if !r.IsError || !strings.Contains(req.Detail, "Host: 127.0.0.1 → prod.example.com") {
		t.Fatalf("retarget = %s, request %+v", resultText(r), req)
	}
	if got, _ := app.store.GetTunnel("staging"); got.Host != "127.0.0.1" {
		t.Fatalf("a denied retarget changed the host to %s", got.Host)
	}

	// A wildcard name would apply the block to every server.
	if r := callMCP(t, app, "update_tunnel", map[string]any{"tunnel": "staging", "new_name": "*"}); !r.IsError {
		t.Error("update_tunnel accepted the name *")
	}
}

func TestMCPHidesTunnelsTurnedOff(t *testing.T) {
	app := newTestApp(t, demoTunnel("secret", ""))
	setMCPLevel(t, app, prefs.MCPRead)
	setTunnelMCP(t, app, "secret", prefs.MCPOff)
	hidden := resultText(callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "secret"}))
	missing := resultText(callMCP(t, app, "get_tunnel", map[string]any{"tunnel": "nothing"}))
	if strings.ReplaceAll(hidden, "secret", "X") != strings.ReplaceAll(missing, "nothing", "X") {
		t.Fatalf("a hidden tunnel answers %q, a missing one %q", hidden, missing)
	}
}

func TestAgentHoldsMergeAndComeBackAfterAFailedConnect(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""))
	app.restoreAgentHolds("alpha", map[string]time.Time{"s1": time.Now()})
	app.restoreAgentHolds("alpha", map[string]time.Time{"s2": time.Now()})
	app.holdMu.Lock()
	n := len(app.agentHeld["alpha"])
	app.holdMu.Unlock()
	if n != 2 {
		t.Fatalf("holds after two restores = %d, want 2", n)
	}

	prior := app.claimForUser("alpha")
	if !prior.held() || app.isAgentHeld("alpha") {
		t.Fatal("the user did not take the connection over")
	}
	app.restoreOwner("alpha", prior)
	app.holdMu.Lock()
	on := app.userOn["alpha"]
	app.holdMu.Unlock()
	if !app.isAgentHeld("alpha") || on {
		t.Fatal("a failed connect did not give the connection back to the agents")
	}
}

func TestMCPExportAndSyncConfig(t *testing.T) {
	app := newTestApp(t, demoTunnel("alpha", ""), demoTunnel("beta", ""), demoTunnel("secret", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	setTunnelMCP(t, app, "secret", prefs.MCPOff)

	exported := callMCP(t, app, "export_config", nil)
	var out struct {
		Config string `json:"config"`
		Hosts  int    `json:"hosts"`
	}
	if err := json.Unmarshal([]byte(resultText(exported)), &out); err != nil {
		t.Fatalf("export_config = %s", resultText(exported))
	}
	if out.Hosts != 2 || !strings.Contains(out.Config, "Host alpha") || strings.Contains(out.Config, "secret") {
		t.Fatalf("export = %d hosts:\n%s", out.Hosts, out.Config)
	}

	// The export reads back as no change.
	same := resultText(callMCP(t, app, "import_config", map[string]any{"config": out.Config, "dry_run": true}))
	if !strings.Contains(same, `"changeHosts": null`) || !strings.Contains(same, `"deleteHosts": null`) {
		t.Fatalf("importing the export changes something:\n%s", same)
	}

	// The file keeps alpha with another user, adds gamma, leaves beta out and
	// names the hidden tunnel.
	file := strings.Replace(out.Config, "User demo", "User deploy", 1)
	file = file[:strings.Index(file, "Host beta")] +
		"Host gamma\n    HostName 10.0.0.3\n    User demo\n\nHost secret\n    HostName 10.9.9.9\n"
	plan := callMCP(t, app, "import_config", map[string]any{"config": file, "dry_run": true})
	text := resultText(plan)
	for _, want := range []string{`"addHosts": [`, `"gamma"`, `"changeHosts": [`, `"alpha"`, `"deleteHosts": [`, `"beta"`} {
		if !strings.Contains(text, want) {
			t.Errorf("dry run lacks %s:\n%s", want, text)
		}
	}
	if len(app.GetConsentRequests()) != 0 || len(app.store.GetTunnels()) != 3 {
		t.Fatal("a dry run asked or changed something")
	}
	if strings.Contains(text, "secret") {
		t.Errorf("the plan names the hidden tunnel:\n%s", text)
	}

	seen := answerNextConsent(t, app, ConsentAllow)
	if r := callMCP(t, app, "import_config", map[string]any{"config": file}); r.IsError {
		t.Fatalf("import_config = %s", resultText(r))
	}
	req := <-seen
	if !strings.Contains(req.Detail, "- Host beta") || !strings.Contains(req.Detail, "+ Host gamma") {
		t.Fatalf("consent detail = %q", req.Detail)
	}
	if _, ok := app.store.GetTunnel("beta"); ok {
		t.Error("beta was not deleted")
	}
	if g, ok := app.store.GetTunnel("gamma"); !ok || g.Host != "10.0.0.3" {
		t.Errorf("gamma = %+v, %v", g, ok)
	}
	if a, _ := app.store.GetTunnel("alpha"); a.User != "deploy" {
		t.Errorf("alpha user = %s", a.User)
	}
	if s, _ := app.store.GetTunnel("secret"); s.Host != "127.0.0.1" {
		t.Errorf("the hidden tunnel was changed to %s", s.Host)
	}

	// A text without hosts would delete everything: refused.
	if r := callMCP(t, app, "import_config", map[string]any{"config": "# nothing\n"}); !r.IsError {
		t.Error("an empty config was accepted")
	}
}

func TestMCPCannotReachALimitedServerThroughANewTunnel(t *testing.T) {
	prod := demoTunnel("prod", "")
	prod.Host = "prod.example.com"
	app := newTestApp(t, prod, demoTunnel("dev", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	setTunnelMCP(t, app, "prod", prefs.MCPRead)
	for _, args := range []map[string]any{
		{"name": "prod2", "host": "PROD.example.com"},
		{"name": "via", "host": "10.0.0.9", "proxy_jump": "admin@prod:22"},
	} {
		if r := callMCP(t, app, "add_tunnel", args); !r.IsError {
			t.Errorf("add_tunnel %v was accepted", args)
		}
	}
	if r := callMCP(t, app, "update_tunnel", map[string]any{"tunnel": "dev", "proxy_jump": "prod.example.com"}); !r.IsError {
		t.Error("update_tunnel may jump through a limited server")
	}
	if r := callMCP(t, app, "add_tunnel", map[string]any{"name": "other", "host": "10.0.0.10"}); r.IsError {
		t.Errorf("an unrelated add_tunnel = %s", resultText(r))
	}
}

func TestMCPProtectsHomeUnderAnotherSpelling(t *testing.T) {
	newTestApp(t)
	home, _ := os.UserHomeDir()
	upper := strings.ToUpper(home)
	if _, err := os.Stat(upper); err != nil {
		t.Skip("the file system is case-sensitive")
	}
	if protectedLocalPath(filepath.Join(upper, ".zshenv")) == "" {
		t.Errorf("%s/.zshenv is not protected", upper)
	}
	if protectedLocalPath(filepath.Join(home, "Library", "Mobile Documents", "notes.txt")) != "" {
		t.Error("iCloud Drive is refused")
	}
}

func TestMCPSyncRefusesWhatTheAppWouldNot(t *testing.T) {
	web := demoTunnel("web", "", config.PortForward{LocalPort: 18080, RemoteHost: "app.internal", RemotePort: 80,
		Portless: true, HostHeaderOn: true, HostHeader: "app.example.com"})
	app := newTestApp(t, web, demoTunnel("keep", ""))
	setMCPLevel(t, app, prefs.MCPReadWrite)
	export := func() string {
		var out struct {
			Config string `json:"config"`
		}
		_ = json.Unmarshal([]byte(resultText(callMCP(t, app, "export_config", nil))), &out)
		return out.Config
	}
	base := export()

	// A forward's Host header settings survive the round trip.
	same := resultText(callMCP(t, app, "import_config", map[string]any{"config": base, "dry_run": true}))
	if !strings.Contains(same, `"changeHosts": null`) {
		t.Fatalf("the export does not read back unchanged:\n%s", same)
	}

	for name, file := range map[string]string{
		"a ProxyCommand":      strings.Replace(base, "Host keep\n", "Host keep\n    ProxyCommand sh -c id\n", 1),
		"a bad portless name": base + "\n# stm:portless-suffix=BAD SUFFIX\nHost newhost\n    HostName 10.0.0.5\n",
		"a port out of range": base + "\nHost newhost\n    HostName 10.0.0.5\n    LocalForward 70000 db:5432\n",
	} {
		r := callMCP(t, app, "import_config", map[string]any{"config": file})
		if !r.IsError {
			t.Errorf("an import with %s was accepted: %s", name, resultText(r))
		}
	}
	if len(app.store.GetTunnels()) != 2 || len(app.GetConsentRequests()) != 0 {
		t.Fatal("a refused import changed something or asked")
	}

	// At Bypass the import asks anyway while it touches a tunnel the user
	// keeps at Read & write.
	setMCPLevel(t, app, prefs.MCPBypass)
	setTunnelMCP(t, app, "keep", prefs.MCPReadWrite)
	without := base[:strings.Index(base, "Host keep")]
	seen := answerNextConsent(t, app, ConsentDeny)
	if r := callMCP(t, app, "import_config", map[string]any{"config": without}); !r.IsError {
		t.Fatalf("the import did not ask: %s", resultText(r))
	}
	if req := <-seen; !strings.Contains(req.Detail, "- Host keep") {
		t.Fatalf("consent detail = %q", req.Detail)
	}
	if _, ok := app.store.GetTunnel("keep"); !ok {
		t.Fatal("a denied import deleted the tunnel")
	}
}
