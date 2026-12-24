package client

import (
	"bytes"
	"strings"
	"testing"
)

func TestStatusBoardPlainLines(t *testing.T) {
	var buf bytes.Buffer
	b := newStatusBoard(&buf, []Mapping{{ID: "a", RemoteLabel: "VM:one"}, {ID: "b", RemoteLabel: "VM:two"}})
	b.set("a", "syncing")
	b.set("a", "syncing")
	b.set("b", "line1\nline2")
	if got := buf.String(); got != "VM:one: syncing\nVM:two: line1 · line2\n" {
		t.Fatalf("got %q", got)
	}
	b.set("a", strings.Repeat("x", 300))
	if n := len([]rune(strings.SplitN(buf.String(), ": ", 3)[1])); n > boardTextWidth+1 {
		t.Fatalf("text not cut: %d runes", n)
	}
	var nilBoard *statusBoard
	nilBoard.set("a", "ignored")
}
