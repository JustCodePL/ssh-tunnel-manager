package sshconfig

import (
	"bufio"
	"strings"
	"testing"
)

func TestDescriptionRoundTrip(t *testing.T) {
	description := "Production web server\n\n  behind the VPN = yes\nowner: ops # team"
	block := RenderHostBlock(HostEntry{Alias: "web", HostName: "10.0.0.1", Port: 22, Group: "Prod", Description: description})
	want := "# stm:group=Prod\n" +
		"# stm:description=Production web server\n" +
		"# stm:description=\n" +
		"# stm:description=  behind the VPN = yes\n" +
		"# stm:description=owner: ops # team\n" +
		"Host web\n"
	if !strings.HasPrefix(block, want) {
		t.Fatalf("block:\n%s\nwant prefix:\n%s", block, want)
	}
	entries, err := Parse(bufio.NewScanner(strings.NewReader(block + RenderHostBlock(HostEntry{Alias: "next", HostName: "n"}))))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 {
		t.Fatalf("entries = %+v", entries)
	}
	if entries[0].Description != description {
		t.Errorf("description = %q, want %q", entries[0].Description, description)
	}
	if entries[1].Description != "" {
		t.Errorf("the next host took the description: %q", entries[1].Description)
	}
}

func TestDescriptionNormalizesLineBreaksAndEnds(t *testing.T) {
	got := NormalizeDescription("\r\n  first  \r\nsecond\rthird\n\n")
	if got != "  first\nsecond\nthird" {
		t.Errorf("normalized = %q", got)
	}
	if lines := DescriptionLines(""); len(lines) != 0 {
		t.Errorf("an empty description has lines %q", lines)
	}
}

func TestDescriptionStaysWithItsHostBlock(t *testing.T) {
	lines := strings.Split("Host a\n    HostName a\n# stm:description=about b\nHost b\n    HostName b", "\n")
	block := FindHostBlock(lines, "b")
	if block == nil || block.StartLine != 2 {
		t.Fatalf("block of b = %+v, want it to start at its description", block)
	}
	blockA := FindHostBlock(lines, "a")
	if blockA == nil || blockA.EndLine != 2 {
		t.Fatalf("block of a = %+v, want it to end before b's description", blockA)
	}
}

func TestRemoteDesktopDescriptionRoundTrip(t *testing.T) {
	want := RemoteDesktopEntry{Name: "office", Address: "10.0.0.9", Port: 3389, Protocol: "rdp",
		Description: `Reception PC "front desk"` + "\nlogin: C:\\Users\\desk\nliteral \\n stays"}
	line := RenderRemoteDesktopLine(want)
	if strings.Contains(line, "\n") {
		t.Fatalf("the line breaks: %q", line)
	}
	if strings.Count(line, " description=") != 3 {
		t.Errorf("not one key per line: %q", line)
	}
	got, ok := ParseRemoteDesktopLine(line)
	if !ok || got.Description != want.Description {
		t.Errorf("%q parsed as %q %v, want %q", line, got.Description, ok, want.Description)
	}
	// An empty description is not written.
	got.Description = ""
	if strings.Contains(RenderRemoteDesktopLine(got), "description") {
		t.Errorf("an empty description is written")
	}
}
