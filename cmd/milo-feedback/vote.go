// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
)

// postAction is a command that does one thing to one post, named by its
// argument.
func postAction(out io.Writer, newAPI func() (api, error), cmd *cobra.Command, run func(ctx context.Context, client api, name, title string) (string, error)) *cobra.Command {
	cmd.Args = cobra.ExactArgs(1)
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		client, err := newAPI()
		if err != nil {
			return err
		}
		name := postName(args[0])
		// Reading the post first says its title, and says a missing post is
		// missing rather than that the vote was refused.
		post, err := client.getPost(cmd.Context(), name)
		if errors.Is(err, errNotFound) {
			return noPost(name)
		}
		if err != nil {
			return err
		}
		msg, err := run(cmd.Context(), client, name, post.Status.Title)
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintln(out, msg)
		return nil
	}
	return cmd
}

func newVoteCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	return postAction(out, newAPI, &cobra.Command{
		Use:   "vote <post>",
		Short: "Vote for a post, and follow its progress",
		Long: `Vote for a roadmap post. You have one vote per post, and voting also follows
the post, so you are told when it is picked up and when it ships.

Name the post as list and search print it, or by its GitHub issue.`,
		Example: `  datumctl feedback vote datum-cloud.enhancements.913
  datumctl feedback vote datum-cloud/enhancements#913`,
	}, vote)
}

// vote casts the caller's vote and says what happened.
func vote(ctx context.Context, client api, name, title string) (string, error) {
	err := client.createVote(ctx, name)
	if errors.Is(err, errExists) {
		return fmt.Sprintf("You've already voted for %s: %s", name, title), nil
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("Voted for %s: %s\nYou now follow it too. `datumctl feedback mine` shows how it's going.", name, title), nil
}

func newUnvoteCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	return postAction(out, newAPI, &cobra.Command{
		Use:     "unvote <post>",
		Short:   "Take back your vote for a post",
		Long:    `Take back your vote for a roadmap post. You keep following it until you unfollow it.`,
		Example: `  datumctl feedback unvote datum-cloud.enhancements.913`,
	}, func(ctx context.Context, client api, name, title string) (string, error) {
		err := client.deleteVote(ctx, name)
		if errors.Is(err, errNotFound) {
			return fmt.Sprintf("You haven't voted for %s: %s", name, title), nil
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Removed your vote for %s: %s\nYou still follow it; `datumctl feedback unfollow %s` stops that.", name, title, name), nil
	})
}

func newFollowCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	return postAction(out, newAPI, &cobra.Command{
		Use:     "follow <post>",
		Short:   "Follow a post without voting for it",
		Long:    `Follow a roadmap post, so you are told when it is picked up and when it ships, without voting for it.`,
		Example: `  datumctl feedback follow datum-cloud.enhancements.913`,
	}, func(ctx context.Context, client api, name, title string) (string, error) {
		err := client.createSubscription(ctx, name)
		if errors.Is(err, errExists) {
			return fmt.Sprintf("You already follow %s: %s", name, title), nil
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Following %s: %s", name, title), nil
	})
}

func newUnfollowCommand(out io.Writer, newAPI func() (api, error)) *cobra.Command {
	return postAction(out, newAPI, &cobra.Command{
		Use:     "unfollow <post>",
		Short:   "Stop following a post",
		Long:    `Stop following a roadmap post. Your vote, if you have one, stays.`,
		Example: `  datumctl feedback unfollow datum-cloud.enhancements.913`,
	}, func(ctx context.Context, client api, name, title string) (string, error) {
		err := client.deleteSubscription(ctx, name)
		if errors.Is(err, errNotFound) {
			return fmt.Sprintf("You don't follow %s: %s", name, title), nil
		}
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Stopped following %s: %s", name, title), nil
	})
}
