// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"io"

	"github.com/spf13/cobra"
	"go.datum.net/datumctl/plugin"
)

// newRootCommand builds `datumctl feedback`. plugin.NewRootCmd adds the
// --org, --project and --output flags, pre-filled from the datumctl context,
// for every subcommand. The organization and project only say where feedback
// was sent from: posts, votes and feedback belong to the person, not to an
// organization.
func newRootCommand(out io.Writer, newAPI func() (api, error), t *terminal) *cobra.Command {
	root := plugin.NewRootCmd(pluginName, pluginDescription)
	root.Long = `Give Datum feedback, and see what others have asked for.

Datum Cloud's roadmap is a list of public posts. Each one is something people
want: search and list them, vote for the ones you want too, and follow them
to hear when they are picked up and when they ship.

If nobody has asked yet, send your own feedback. It is private until Datum
staff review it; if they accept it, it becomes a post you already vote for.

Security problems have their own, private track: "datumctl feedback security".`
	root.Example = `  # Has anyone asked for this already?
  datumctl feedback search wildcard hostnames

  # The most wanted posts, and one in full
  datumctl feedback list
  datumctl feedback show datum-cloud.enhancements.913

  # Vote for it, which also follows it
  datumctl feedback vote datum-cloud.enhancements.913

  # Send your own
  datumctl feedback submit --title "..." --body-file notes.md --attach err.log

  # What happened to everything you sent or follow
  datumctl feedback mine

  # Report a security issue privately
  datumctl feedback security report --title "..." --body-file report.md`
	root.Args = cobra.NoArgs
	root.SilenceUsage = true
	root.SilenceErrors = true
	root.SetOut(out)

	root.AddCommand(
		newSearchCommand(out, newAPI),
		newListCommand(out, newAPI),
		newShowCommand(out, newAPI),
		newVoteCommand(out, newAPI),
		newUnvoteCommand(out, newAPI),
		newFollowCommand(out, newAPI),
		newUnfollowCommand(out, newAPI),
		newSubmitCommand(out, newAPI, t),
		newMineCommand(out, newAPI),
		newSecurityCommand(out, newAPI, t),
		newStaffCommand(out, newAPI),
	)
	return root
}
