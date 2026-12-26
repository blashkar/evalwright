package assert

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// equals passes when the output, ignoring surrounding whitespace, matches exactly.
// Models often add a trailing newline, which should not fail a test.
type equals struct{ want string }

func newEquals(decode func(any) error) (Assertion, error) {
	// A pointer, to tell `equals:` with no value, most likely a mistake,
	// from `equals: ""`, which requires an empty answer.
	var s *string
	if err := decode(&s); err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New(`value is missing; write "" to require an empty answer`)
	}
	return equals{want: strings.TrimSpace(*s)}, nil
}

func (a equals) Name() string { return fmt.Sprintf("equals %q", a.want) }

func (a equals) Check(_ context.Context, out Output) Result {
	if got := strings.TrimSpace(out.Text); got != a.want {
		return fail("output %q does not equal %q", truncate(got, 80), a.want)
	}
	return pass()
}

// contains covers contains, icontains and not_contains.
type contains struct {
	substr     string
	negate     bool
	ignoreCase bool
}

func newContains(negate, ignoreCase bool) builder {
	return func(decode func(any) error) (Assertion, error) {
		var s string
		if err := decode(&s); err != nil {
			return nil, err
		}
		if s == "" {
			return nil, errors.New("value must not be empty")
		}
		return contains{substr: s, negate: negate, ignoreCase: ignoreCase}, nil
	}
}

func (a contains) Name() string {
	switch {
	case a.negate:
		return fmt.Sprintf("not_contains %q", a.substr)
	case a.ignoreCase:
		return fmt.Sprintf("icontains %q", a.substr)
	default:
		return fmt.Sprintf("contains %q", a.substr)
	}
}

func (a contains) Check(_ context.Context, out Output) Result {
	text, substr := out.Text, a.substr
	if a.ignoreCase {
		text, substr = foldCase(text), foldCase(substr)
	}
	found := strings.Contains(text, substr)
	switch {
	case a.negate && found:
		return fail("output contains %q", a.substr)
	case !a.negate && !found:
		return fail("output does not contain %q", a.substr)
	}
	return pass()
}

// foldCase maps each rune of s to the smallest rune that is the same letter
// when case is ignored (simple Unicode case folding), so "S", "s" and "ſ"
// match, as do "Σ", "σ" and the final "ς", which strings.ToLower keeps
// apart. Each rune is lowered first, so what lowering matched still
// matches, such as "İ" and "i", which simple folding doesn't join. Folding
// that changes the length, such as "ß" to "ss", isn't done.
func foldCase(s string) string {
	return strings.Map(func(r rune) rune {
		r = unicode.ToLower(r)
		lowest := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			lowest = min(lowest, f)
		}
		return lowest
	}, s)
}

// regex covers regex and not_regex.
type regex struct {
	re     *regexp.Regexp
	negate bool
}

func newRegex(negate bool) builder {
	return func(decode func(any) error) (Assertion, error) {
		var s string
		if err := decode(&s); err != nil {
			return nil, err
		}
		// An empty pattern matches every answer, so regex would always
		// pass and not_regex always fail.
		if s == "" {
			return nil, errors.New("value must not be empty")
		}
		re, err := regexp.Compile(s)
		if err != nil {
			return nil, err
		}
		return regex{re: re, negate: negate}, nil
	}
}

func (a regex) Name() string {
	if a.negate {
		return fmt.Sprintf("not_regex /%s/", a.re)
	}
	return fmt.Sprintf("regex /%s/", a.re)
}

func (a regex) Check(_ context.Context, out Output) Result {
	// FindStringIndex, not FindString: a pattern like ^$ matches the empty
	// string, and FindString can't tell that match from no match.
	loc := a.re.FindStringIndex(out.Text)
	switch {
	case a.negate && loc != nil:
		if loc[0] == loc[1] {
			return fail("output matches /%s/ with an empty string at offset %d", a.re, loc[0])
		}
		// Quote what matched; with alternations it's not obvious which part did.
		return fail("output matches /%s/ at %q", a.re, out.Text[loc[0]:loc[1]])
	case !a.negate && loc == nil:
		return fail("output does not match /%s/", a.re)
	}
	return pass()
}

// maxLength counts characters (runes), not bytes, so non-English output is measured fairly.
type maxLength struct{ max int }

func newMaxLength(decode func(any) error) (Assertion, error) {
	var n int
	if err := decode(&n); err != nil {
		return nil, err
	}
	if n <= 0 {
		return nil, fmt.Errorf("value must be positive, got %d", n)
	}
	return maxLength{max: n}, nil
}

func (a maxLength) Name() string { return fmt.Sprintf("max_length %d", a.max) }

func (a maxLength) Check(_ context.Context, out Output) Result {
	if n := utf8.RuneCountInString(out.Text); n > a.max {
		return fail("output is %d characters, limit is %d", n, a.max)
	}
	return pass()
}

type maxLatency struct{ max time.Duration }

func newMaxLatency(decode func(any) error) (Assertion, error) {
	var ms int
	if err := decode(&ms); err != nil {
		return nil, err
	}
	if ms <= 0 {
		return nil, fmt.Errorf("value must be positive, got %d", ms)
	}
	return maxLatency{max: time.Duration(ms) * time.Millisecond}, nil
}

func (a maxLatency) Name() string { return fmt.Sprintf("max_latency_ms %d", a.max.Milliseconds()) }

func (a maxLatency) Check(_ context.Context, out Output) Result {
	if out.Latency > a.max {
		return fail("took %s, limit is %s", out.Latency.Round(time.Millisecond), a.max)
	}
	return pass()
}

func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + "…"
}
