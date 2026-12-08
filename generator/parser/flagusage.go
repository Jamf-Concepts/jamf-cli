// Copyright 2026, Jamf Software LLC

package parser

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

var htmlBreak = regexp.MustCompile(`(?i)<\s*/?\s*br\s*/?\s*>`)

// FlagUsage turns a spec's parameter description into a flag usage string.
//
// Two things in the specs' markup break `--help`. An HTML line break (`<br>`,
// `<br/>`, `</br>`) is printed literally. And pflag reads the first
// backquoted word of a usage string as the flag's value placeholder
// (pflag.UnquoteUsage): a filter description listing "`name`, `description`"
// rendered as `--filter name`, naming a placeholder that is not what the flag
// takes. Breaks become spaces, backquotes become single quotes, and runs of
// whitespace collapse, since a usage string is one line in the flag table.
func FlagUsage(desc string) string {
	s := htmlBreak.ReplaceAllString(desc, " ")
	s = strings.ReplaceAll(s, "`", "'")
	return strings.Join(strings.Fields(s), " ")
}

// queryRun matches a raw query-string fragment as a spec writes an example:
// `section=GENERAL&section=HARDWARE`, optionally led by `...&`.
var queryRun = regexp.MustCompile(`(?:\.\.\.)?&?[A-Za-z][\w-]*=[^\s&]+(?:&[A-Za-z][\w-]*=[^\s&]+)*`)

// sortColon matches a `property,direction` sort criterion. A few specs write
// that Spring form (`name,asc`); the endpoints behind them answer it 400 and
// take `name:asc`, as every other Jamf Pro sort does (wire-checked on
// mobile-device-prestages history).
var sortColon = regexp.MustCompile(`^([\w.]+),(asc|desc)$`)

// encodeSentence is a spec telling the caller to percent-encode a value. The
// CLI encodes every query value itself, so doing it twice sends `%257C` and
// matches nothing: `platform audit list --actor 'auth0%7Cabc'` answered 200
// with an empty list, where `--actor 'auth0|abc'` is the form that works.
var encodeSentence = regexp.MustCompile(`\s*[^.]*\bURI-encoded\b[^.]*\.`)

// quotedRSQL is `'filter=<expr>'` (or `'search=<expr>'`, which one spec writes
// for a filter parameter), the single-quoted form a few specs use.
var quotedRSQL = regexp.MustCompile(`'(?:filter|search)=([^']+)'`)

// siblingFlags are the sibling flags a spec names by their query-parameter
// spelling in another flag's help (`export-fields=id,username`).
var siblingFlags = map[string]bool{"export-fields": true, "export-labels": true}

// rsqlExample finds `filter=<expression>` running to the next "Example:" or the
// end of the text. An RSQL expression holds spaces, so the generic query-string
// pass leaves it alone and this one renders it shell-quoted.
func rsqlExample(flag string) *regexp.Regexp {
	return regexp.MustCompile(`(^|[\s(])(?:` + regexp.QuoteMeta(flag) + `|search)=([^']+?)(\.?)(\s+Example:|\s+-\s|$)`)
}

// swaggerSentence is the one sentence the specs address to Swagger UI users.
var swaggerSentence = regexp.MustCompile(`\s*[^.]*\bSwagger UI\.`)

// FlagUsageFor is FlagUsage for the flag called flag. It also rewrites the
// query-string examples the specs carry into the form the flag takes.
//
// A spec describes a parameter for someone writing a URL: "Multiple section
// parameters are supported, e.g. section=GENERAL&section=HARDWARE". Copied
// into a flag (`--section 'section=GENERAL&section=HARDWARE'`) it is sent as
// one value and the server answers 400 (issue 484). Every fragment whose keys
// all name this flag becomes `--flag value` pairs, percent-escapes decoded
// (`name%2Casc` is `name,asc`, then `name:asc` for a sort). A fragment naming any other key, or carrying
// RSQL (a value with `=`, `<`, `>`, `!`, quotes and the like, which a shell
// would need quoted), is left alone. The sentence aimed at Swagger UI is dropped.
func FlagUsageFor(flag, desc string) string {
	s := FlagUsage(desc)
	s = swaggerSentence.ReplaceAllString(s, "")
	s = encodeSentence.ReplaceAllString(s, " Pass the value as is; the CLI URI-encodes it.")
	if flag == "sort" {
		s = strings.ReplaceAll(s, "property,asc/desc", "property:asc/desc")
	}
	s = queryRun.ReplaceAllStringFunc(s, func(run string) string {
		body := strings.TrimLeft(strings.TrimPrefix(run, "..."), "&")
		trail := ""
		if t := strings.TrimRight(body, ".,;:)"); t != body {
			trail, body = body[len(t):], t
		}
		var out []string
		for _, tok := range strings.Split(body, "&") {
			k, v, ok := strings.Cut(tok, "=")
			if !ok || !(k == flag || siblingFlags[k]) || v == "" || strings.ContainsAny(v, `=<>!;"*()`) {
				return run
			}
			if dec, err := url.QueryUnescape(v); err == nil {
				v = dec
			}
			if flag == "sort" {
				v = sortColon.ReplaceAllString(v, "$1:$2")
			}
			out = append(out, "--"+k+" "+v)
		}
		return strings.Join(out, " ") + trail
	})
	if flag == "filter" {
		// `'filter=name=="x"'`: a quoted example, already shell-safe.
		s = quotedRSQL.ReplaceAllString(s, "--filter '$1'")
		re := rsqlExample(flag)
		// A terminator is consumed by its match, so the next example in a list
		// is reached on the following pass.
		for range 50 {
			next := re.ReplaceAllString(s, "${1}--"+flag+" '${2}'${3}${4}")
			if next == s {
				break
			}
			s = next
		}
	}
	if s != desc {
		s = strings.ReplaceAll(s, "In the URI the", "On the wire the")
	}
	return strings.Join(strings.Fields(s), " ")
}

// arrayFlagUsage is FlagUsageFor plus the values an enum-valued array takes.
// The server matches them case-sensitively and answers a wrong one with a bare
// "Required type: java.util.Set" (issue 484), so the help has to name them.
func arrayFlagUsage(flag, desc string, enum []string) string {
	u := FlagUsageFor(flag, desc)
	if len(enum) == 0 {
		return u
	}
	return u + " Allowed values (case-sensitive): " + strings.Join(enum, ", ") + "."
}

// enumCompletions renders a Go slice literal of an array flag's values for the
// shell-completion function, or "" when the flag takes free text.
func enumCompletions(enum []string) string {
	if len(enum) == 0 {
		return ""
	}
	q := make([]string, len(enum))
	for i, v := range enum {
		q[i] = strconv.Quote(v)
	}
	return "[]string{" + strings.Join(q, ", ") + "}"
}
