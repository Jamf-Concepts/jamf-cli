// Copyright 2026, Jamf Software LLC

package commands

import (
	"errors"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/registry"
)

// timeoutNarrowers are the flags that narrow what a request asks for, in the
// order the hint names them. A command is offered one only when it declares it:
// `pro patch-software-title-configurations list` has none, and was told to pass
// a smaller --page-size anyway (issue 476). --page-size is separate because it
// shrinks the page rather than the result set.
var timeoutNarrowers = []string{"section", "filter"}

// RefineTimeoutHint replaces the generic server-timeout hint with one naming
// only the narrowing flags cmd declares.
//
// The layers that raise registry.ErrServerTimeout — the Pro HTTP client and the
// Platform SDK paging helper — see a request, not a cobra command, so they
// cannot know which flags exist. Doing it here, once, after Execute returns,
// covers every namespace (pro, platform, security gateway-served commands,
// handwritten and generated alike) without a per-command table that the next
// generated command would miss.
//
// Only the hint that registry.ServerTimeoutHint stamped is replaced. A write's
// "may have been applied" hint and any hint a command set itself pass through.
func RefineTimeoutHint(cmd *cobra.Command, err error) error {
	if err == nil || !errors.Is(err, registry.ErrServerTimeout) {
		return err
	}
	var e *exitcode.Error
	if !errors.As(err, &e) || e.Hint != registry.ServerTimeoutHint {
		return err
	}
	e.Hint = timeoutHintFor(cmd)
	return err
}

// timeoutHintFor builds the hint for a command from the narrowing flags it
// declares, local or inherited.
func timeoutHintFor(cmd *cobra.Command) string {
	const lead = "the server did not answer in time"
	if cmd == nil {
		return lead + "; retry later"
	}
	var advice []string
	if cmd.Flags().Lookup("page-size") != nil {
		advice = append(advice, "pass a smaller --page-size")
	}
	var narrowers []string
	for _, name := range timeoutNarrowers {
		if cmd.Flags().Lookup(name) != nil {
			narrowers = append(narrowers, "--"+name)
		}
	}
	if len(narrowers) > 0 {
		advice = append(advice, "narrow it with "+strings.Join(narrowers, " or "))
	}
	// --timeout is a root flag, but only the Jamf Pro and Platform clients read
	// it: a hint that sent a Protect user to a flag that does nothing for them
	// would be worse than none.
	raise := ""
	if honoursTimeoutFlag(cmd) {
		raise = "raise --timeout"
	}
	if len(advice) == 0 {
		if raise != "" {
			return lead + "; this command has no flag that narrows the request, so " + raise + " or retry later"
		}
		return lead + "; this command has no flag that narrows the request, so retry later"
	}
	if raise != "" {
		advice = append(advice, raise)
	}
	return lead + "; " + strings.Join(advice, ", or ") + ", or retry later"
}

// honoursTimeoutFlag reports whether cmd runs on a client that reads --timeout:
// the pro and platform namespaces, whose requests go through the Jamf Pro
// client or the Platform SDK client. Protect, School and the Security Cloud
// Radar commands keep their own limits.
func honoursTimeoutFlag(cmd *cobra.Command) bool {
	if cmd.Flags().Lookup("timeout") == nil {
		return false
	}
	for c := cmd; c != nil && c.HasParent(); c = c.Parent() {
		if !c.Parent().HasParent() {
			return c.Name() == "pro" || c.Name() == "platform"
		}
	}
	return false
}
