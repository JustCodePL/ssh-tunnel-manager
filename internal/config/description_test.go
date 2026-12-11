package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestValidateDescription(t *testing.T) {
	if err := ValidateDescription(strings.Repeat("ą", MaxDescriptionLength)); err != nil {
		t.Errorf("500 characters refused: %v", err)
	}
	if err := ValidateDescription(strings.Repeat("a", MaxDescriptionLength+1)); err == nil {
		t.Error("501 characters accepted")
	}
	if err := ValidateDescription("line\r\nline\twith tab"); err != nil {
		t.Errorf("line breaks and tabs refused: %v", err)
	}
	if err := ValidateDescription("bell\a"); err == nil {
		t.Error("a control character accepted")
	}
}

func TestDescriptionPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	store, err := NewStoreWithPath(path)
	if err != nil {
		t.Fatal(err)
	}
	tunnel := TunnelConfig{Name: "web", Host: "10.0.0.1", Port: 22, User: "deploy", Description: "First line\nsecond line"}
	if err := store.AddTunnel(tunnel); err != nil {
		t.Fatal(err)
	}
	desktop := RemoteDesktop{Name: "office", Address: "10.0.0.2", Port: 3389, Protocol: ForwardProtocolRDP, Description: "Reception\nfront desk"}
	if err := store.AddRemoteDesktop(desktop); err != nil {
		t.Fatal(err)
	}
	reloaded, err := NewStoreWithPath(path)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := reloaded.GetTunnel("web")
	if !ok || got.Description != tunnel.Description {
		t.Errorf("tunnel description = %q, want %q", got.Description, tunnel.Description)
	}
	gotDesktop, ok := reloaded.GetRemoteDesktop("office")
	if !ok || gotDesktop.Description != desktop.Description {
		t.Errorf("desktop description = %q, want %q", gotDesktop.Description, desktop.Description)
	}
}
