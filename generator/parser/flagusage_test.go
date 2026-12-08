// Copyright 2026, Jamf Software LLC

package parser

import (
	"testing"

	"github.com/spf13/pflag"
)

func TestFlagUsage(t *testing.T) {
	const in = "Fields to sort by.</br> Fields allowed for sorting: `name`, `description`.<br/>\n  Example: `name==\"x\"`<BR>"
	got := FlagUsage(in)
	want := "Fields to sort by. Fields allowed for sorting: 'name', 'description'. Example: 'name==\"x\"'"
	if got != want {
		t.Fatalf("FlagUsage = %q\nwant        %q", got, want)
	}
	// The property that matters: pflag no longer finds a placeholder in it.
	fs := pflag.NewFlagSet("t", pflag.ContinueOnError)
	fs.String("sort", "", got)
	if name, _ := pflag.UnquoteUsage(fs.Lookup("sort")); name != "string" {
		t.Errorf("placeholder = %q, want the type name", name)
	}
}

func TestFlagUsageFor(t *testing.T) {
	cases := []struct{ name, flag, in, want string }{
		{
			"issue 484 repeated section", "section",
			"Multiple section parameters are supported, e.g. section=GENERAL&section=HARDWARE",
			"Multiple section parameters are supported, e.g. --section GENERAL --section HARDWARE",
		},
		{
			"trailing full stop kept", "section", "e.g. section=general&section=hardware.",
			"e.g. --section general --section hardware.",
		},
		{
			"percent escapes decoded, sort takes a colon", "sort",
			"format: property,asc/desc, duplicated, e.g., ...&sort=name%2Casc&sort=date%2Cdesc",
			"format: property:asc/desc, duplicated, e.g., --sort name:asc --sort date:desc",
		},
		{"comma stays for a non-sort flag", "label", "e.g. label=a%2Cb", "e.g. --label a,b"},
		{"single example", "sort", "Example: sort=date:desc,name:asc", "Example: --sort date:desc,name:asc"},
		{
			"URI wording", "sort", "In the URI the 'sort' query param is duplicated, e.g., ...&sort=a:asc",
			"On the wire the 'sort' query param is duplicated, e.g., --sort a:asc",
		},
		{
			"swagger sentence dropped", "sort", "Sort. Entered on separate lines in Swagger UI. Fields: a, b",
			"Sort. Fields: a, b",
		},
		{
			"pre-encoding advice replaced", "actor",
			"Actor id. The '|' in auth0 identifiers must be URI-encoded as '%7C'.",
			"Actor id. Pass the value as is; the CLI URI-encodes it.",
		},
		{
			"RSQL example becomes a quoted flag", "filter",
			"Combine with paging. Example: filter=username!=admin and date<2019-12-15",
			"Combine with paging. Example: --filter 'username!=admin and date<2019-12-15'",
		},
		{
			"quoted RSQL example", "filter", "Example: 'filter=categoryName==\"Category\"'",
			"Example: --filter 'categoryName==\"Category\"'",
		},
		{
			"search key on a filter flag", "filter", "Example: search=username!=admin and id>5",
			"Example: --filter 'username!=admin and id>5'",
		},
		{
			"sibling export flag", "export-labels", "with matching: export-fields=id,username",
			"with matching: --export-fields id,username",
		},
		{"flag-form RSQL untouched", "filter", "Example: --filter name==\"x\" and id>5", "Example: --filter name==\"x\" and id>5"},
		{"RSQL left alone off the filter flag", "sort", "Example: sort=username!=admin and id==3", "Example: sort=username!=admin and id==3"},
		{"other key left alone", "section", "e.g. page=1&page-size=2", "e.g. page=1&page-size=2"},
		{"mixed keys left alone", "section", "e.g. section=A&page=1", "e.g. section=A&page=1"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := FlagUsageFor(c.flag, c.in); got != c.want {
				t.Errorf("FlagUsageFor(%q, %q)\n got %q\nwant %q", c.flag, c.in, got, c.want)
			}
		})
	}
}

func TestArrayFlagUsage_NamesEnumValues(t *testing.T) {
	got := arrayFlagUsage("section", "Sections.", []string{"GENERAL", "HARDWARE"})
	if want := "Sections. Allowed values (case-sensitive): GENERAL, HARDWARE."; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	if got := arrayFlagUsage("x", "d", nil); got != "d" {
		t.Errorf("no enum: got %q", got)
	}
}
