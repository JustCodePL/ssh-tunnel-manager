package main

import (
	"strings"
	"sync"
	"testing"
)

func TestOutputBatcherKeepsOrderAndWholeCharacters(t *testing.T) {
	var mu sync.Mutex
	var got []CommandOutput
	b := newOutputBatcher(func(stream, data string) {
		mu.Lock()
		got = append(got, CommandOutput{Stream: stream, Data: data})
		mu.Unlock()
	})
	word := []byte("zażółć")
	b.add("stdout", word[:3]) // cuts "ż" in half
	b.add("stdout", word[3:])
	b.add("stderr", []byte("err"))
	b.add("stdout", []byte("!"))
	b.close()
	b.add("stdout", []byte("late"))
	mu.Lock()
	defer mu.Unlock()
	var joined []string
	for _, out := range got {
		joined = append(joined, out.Stream+":"+out.Data)
	}
	if strings.Join(joined, "|") != "stdout:zażółć|stderr:err|stdout:!" {
		t.Errorf("events = %q", joined)
	}
}

func TestCompleteUTF8(t *testing.T) {
	ż := []byte("ż")
	if n := completeUTF8(append([]byte("a"), ż[0])); n != 1 {
		t.Errorf("cut = %d, want 1", n)
	}
	if n := completeUTF8([]byte("aż")); n != 3 {
		t.Errorf("cut = %d, want 3", n)
	}
}

func TestValidateCommand(t *testing.T) {
	if validateCommand("  ") == nil || validateCommand(strings.Repeat("a", maxCommandLength+1)) == nil {
		t.Error("an empty or huge command passed")
	}
	if err := validateCommand("ping -c 1 127.0.0.1"); err != nil {
		t.Error(err)
	}
}
