// Copyright 2026, Jamf Software LLC

package commands

import (
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// rawQueryExample is a spec's URL-shaped example (`section=A&section=B`).
var rawQueryExample = regexp.MustCompile(`\b([A-Za-z][\w-]*)=[^\s&=]+&[A-Za-z][\w-]*=`)

// bareFilterExample is `filter=<rsql>` written without the dashes.
var bareFilterExample = regexp.MustCompile(`(^|[\s(])filter=`)

// TestNoFlagUsageTeachesAQueryString holds issue 484: `--section` help said
// "e.g. section=GENERAL&section=HARDWARE", the user passed that as the flag's
// value, and the server answered 400 INVALID_REQUEST_PARAMETER_TYPE. A flag's
// usage describes the flag, not the URL the spec author had in mind. The
// generators rewrite such text (parser.FlagUsageFor); this fails when a new
// spec description slips past it, and on the Swagger UI aside that means
// nothing in a terminal.
func TestNoFlagUsageTeachesAQueryString(t *testing.T) {
	root := NewRootCmd("test", "none", "none", "none")
	var flags int
	walkCommands(root, func(cmd *cobra.Command) {
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) {
			flags++
			if rawQueryExample.MatchString(f.Usage) {
				t.Errorf("%s --%s: usage shows a raw query string: %q", cmd.CommandPath(), f.Name, f.Usage)
			}
			if f.Name == "filter" && bareFilterExample.MatchString(f.Usage) {
				t.Errorf("%s --%s: usage example is not in flag form: %q", cmd.CommandPath(), f.Name, f.Usage)
			}
			if strings.Contains(f.Usage, "URI-encoded") {
				t.Errorf("%s --%s: usage tells the caller to pre-encode, which double-encodes: %q", cmd.CommandPath(), f.Name, f.Usage)
			}
			if strings.Contains(f.Usage, "Swagger") {
				t.Errorf("%s --%s: usage addresses Swagger UI: %q", cmd.CommandPath(), f.Name, f.Usage)
			}
		})
	})
	if flags < 3000 {
		t.Fatalf("walk saw %d flags; it stopped reaching the tree", flags)
	}
}

// TestNoSortUsageAdvertisesTheCommaForm holds the wire fact behind the history
// commands: their specs document `--sort name,asc` and the server answers it
// 400 while `name:asc` returns 200 (wire-checked on mobile-device-prestages
// history), and a StringSlice flag would split `name,asc` in two anyway.
func TestNoSortUsageAdvertisesTheCommaForm(t *testing.T) {
	root := NewRootCmd("test", "none", "none", "none")
	var sorts int
	walkCommands(root, func(cmd *cobra.Command) {
		f := cmd.LocalNonPersistentFlags().Lookup("sort")
		if f == nil {
			return
		}
		sorts++
		if strings.Contains(f.Usage, "property,asc") || regexp.MustCompile(`--sort \w+,(asc|desc)`).MatchString(f.Usage) {
			t.Errorf("%s: --sort usage advertises the comma form: %q", cmd.CommandPath(), f.Usage)
		}
	})
	if sorts < 50 {
		t.Fatalf("walk saw %d --sort flags", sorts)
	}
}
