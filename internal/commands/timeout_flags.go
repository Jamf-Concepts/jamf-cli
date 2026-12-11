// Copyright 2026, Jamf Software LLC

package commands

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Jamf-Concepts/jamf-cli/internal/client"
	"github.com/Jamf-Concepts/jamf-cli/internal/exitcode"
	"github.com/Jamf-Concepts/jamf-cli/internal/httptransport"
)

// --timeout and --timeout-retries (issue 487). The values are package state,
// read by every client constructor, because those run from several places —
// PersistentPreRunE, the dashboard, `pro diff` — that have no cobra command in
// hand.
var (
	timeoutFlag        time.Duration
	timeoutRetriesFlag int

	// activeTimeouts is what the flags and environment resolved to. The default
	// stands until PersistentPreRunE replaces it, so a client built before that
	// (a test, a command that skips it) still gets a sane bound.
	activeTimeouts = httptransport.Defaults()
)

const (
	envTimeout        = "JAMF_CLI_TIMEOUT"
	envTimeoutRetries = "JAMF_CLI_TIMEOUT_RETRIES"
)

func registerTimeoutFlags(cmd *cobra.Command) {
	cmd.PersistentFlags().DurationVar(&timeoutFlag, "timeout", httptransport.DefaultReadTimeout,
		fmt.Sprintf("how long to wait for the server to start answering a read, %s to %s (or %s env, in seconds or as a duration); a write waits %s, or this value when it is longer. Applies to pro and platform commands; protect, school and security keep their own 60s limit",
			httptransport.MinTimeout, httptransport.MaxTimeout, envTimeout, httptransport.DefaultWriteTimeout))
	cmd.PersistentFlags().IntVar(&timeoutRetriesFlag, "timeout-retries", httptransport.DefaultTimeoutRetries,
		fmt.Sprintf("how many times a read that timed out is sent again, 0 to %d, 0 turns it off (or %s env); a write is never sent again. Applies to pro and platform commands",
			httptransport.MaxTimeoutRetries, envTimeoutRetries))
}

// resolveTimeouts folds the flags and the environment into one answer: an
// explicit flag, then the environment, then the default.
func resolveTimeouts(cmd *cobra.Command) (httptransport.Timeouts, error) {
	t := httptransport.Defaults()

	read, set, err := timeoutSetting(cmd, "timeout", envTimeout, timeoutFlag)
	if err != nil {
		return t, err
	}
	if set {
		t = t.WithRead(read)
	}

	retries := t.Retries
	if cmd.Flags().Changed("timeout-retries") {
		retries = timeoutRetriesFlag
	} else if raw := strings.TrimSpace(os.Getenv(envTimeoutRetries)); raw != "" {
		n, convErr := strconv.Atoi(raw)
		if convErr != nil {
			return t, exitcode.New(exitcode.Usage, fmt.Sprintf("%s=%q is not a whole number", envTimeoutRetries, raw))
		}
		retries = n
	}
	t.Retries = retries

	if err := t.Validate(); err != nil {
		return t, exitcode.New(exitcode.Usage, err.Error())
	}
	return t, nil
}

// timeoutSetting returns the duration the flag or, failing that, the
// environment asks for, and whether either did.
func timeoutSetting(cmd *cobra.Command, flagName, env string, flagValue time.Duration) (time.Duration, bool, error) {
	if cmd.Flags().Changed(flagName) {
		return flagValue, true, nil
	}
	raw := strings.TrimSpace(os.Getenv(env))
	if raw == "" {
		return 0, false, nil
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		return time.Duration(secs) * time.Second, true, nil
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		return 0, false, exitcode.New(exitcode.Usage, fmt.Sprintf("%s=%q is not a number of seconds or a duration such as 300s", env, raw))
	}
	return d, true, nil
}

// timeoutClientOpts are the Pro client options for the resolved timeouts.
func timeoutClientOpts() []client.Option {
	return []client.Option{
		client.WithTimeouts(activeTimeouts),
		client.WithTimeoutRetryNotice(noteTimeoutRetry),
	}
}

// noteTimeoutRetry tells the operator why a read has gone quiet for another
// wait. --quiet silences it with the rest of the progress output.
func noteTimeoutRetry(n httptransport.RetryNotice) {
	if quiet {
		return
	}
	fmt.Fprintf(os.Stderr, "no answer to %s %s after %s; sending it again in %s (retry %d of %d)\n",
		n.Method, termSafe(n.URL), n.After.Round(time.Second), n.Wait.Round(time.Second), n.Attempt, n.Of)
}
