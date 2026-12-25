package client

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"

	"golang.org/x/term"
)

// statusBoard shows one status line per mapping for the CLI --progress view.
// On a terminal the block is redrawn in place; otherwise each change is a plain line.
type statusBoard struct {
	mu    sync.Mutex
	out   io.Writer
	tty   bool
	ids   []string
	label map[string]string
	text  map[string]string
	drawn int
}

const boardTextWidth = 100 // longer status text is cut so a line never wraps

func newStatusBoard(out io.Writer, ms []Mapping) *statusBoard {
	b := &statusBoard{out: out, label: map[string]string{}, text: map[string]string{}}
	if f, ok := out.(*os.File); ok {
		b.tty = term.IsTerminal(int(f.Fd()))
	}
	for _, m := range ms {
		b.ids = append(b.ids, m.ID)
		b.label[m.ID] = m.RemoteLabel
		b.text[m.ID] = "waiting"
	}
	b.redraw()
	return b
}

// set changes one mapping's status text. Newlines become " · " so each mapping stays one line.
func (b *statusBoard) set(id, text string) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	text = strings.Join(strings.Fields(strings.ReplaceAll(text, "\n", " · ")), " ")
	if r := []rune(text); len(r) > boardTextWidth {
		text = string(r[:boardTextWidth-1]) + "…"
	}
	if b.text[id] == text {
		return
	}
	b.text[id] = text
	if b.tty {
		b.redraw()
		return
	}
	fmt.Fprintf(b.out, "%s: %s\n", b.label[id], text)
}

func (b *statusBoard) redraw() {
	if !b.tty {
		return
	}
	if b.drawn > 0 {
		fmt.Fprintf(b.out, "\x1b[%dA", b.drawn)
	}
	for _, id := range b.ids {
		fmt.Fprintf(b.out, "\r\x1b[2K%s: %s\n", b.label[id], b.text[id])
	}
	b.drawn = len(b.ids)
}
