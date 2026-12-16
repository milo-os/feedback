// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// terminal is the person at the keyboard, when there is one. Questions and
// notes go to stderr, so piped output stays clean.
type terminal struct {
	// interactive is false when stdin or stdout isn't a terminal: a script,
	// a pipe or an agent is running the command, and nothing can be asked.
	interactive bool
	in          *bufio.Reader
	err         io.Writer
}

func newTerminal() *terminal {
	return &terminal{
		interactive: term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())),
		in:          bufio.NewReader(os.Stdin),
		err:         os.Stderr,
	}
}

// note tells the person something that isn't the command's result.
func (t *terminal) note(format string, args ...any) {
	_, _ = fmt.Fprintf(t.err, format+"\n", args...)
}

// ask prints a question and reads a line. ok is false when nothing could be
// read, which counts as no answer.
func (t *terminal) ask(question string) (answer string, ok bool) {
	_, _ = fmt.Fprint(t.err, question)
	line, err := t.in.ReadString('\n')
	if err != nil && line == "" {
		_, _ = fmt.Fprintln(t.err)
		return "", false
	}
	return strings.TrimSpace(line), true
}

// confirm asks a yes or no question; anything but y or yes is no.
func (t *terminal) confirm(question string) bool {
	answer, _ := t.ask(question + " [y/N] ")
	switch strings.ToLower(answer) {
	case "y", "yes":
		return true
	}
	return false
}
