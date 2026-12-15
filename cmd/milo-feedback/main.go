// SPDX-License-Identifier: AGPL-3.0-only

// Command milo-feedback is the feedback plugin for datumctl. `datumctl
// feedback` searches and lists the public roadmap posts, votes on and follows
// them, sends feedback for staff to review, and shows what happened to
// everything the user sent or follows. `datumctl feedback security` sends a
// private vulnerability report to the Security Team.
//
// Everything runs as the user's own datumctl session, in their user context
// in Milo, so they only ever see their own votes, submissions and reports.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"go.datum.net/datumctl/plugin"
)

func main() {
	// Serve --plugin-manifest before cobra runs, so the manifest is emitted even
	// if flag parsing would fail.
	plugin.ServeManifest(pluginManifest())

	// The SDK's root command carries no context, so without this Ctrl-C
	// wouldn't stop an upload or a request that is waiting.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	root := newRootCommand(os.Stdout, newDatumClient, newTerminal())
	root.SetContext(ctx)
	err := root.Execute()
	if ctx.Err() != nil {
		fmt.Fprintln(os.Stderr, "\nAborted.")
		os.Exit(130)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		var usageErr *usageError
		if errors.As(err, &usageErr) {
			os.Exit(2)
		}
		os.Exit(1)
	}
}

// usageError is a mistake in how the command was invoked (exit code 2).
type usageError struct{ msg string }

func (e *usageError) Error() string { return e.msg }

func usageErrorf(format string, args ...any) error {
	return &usageError{msg: fmt.Sprintf(format, args...)}
}
