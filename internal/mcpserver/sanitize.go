package mcpserver

import (
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Seller content (the body, the headers, and the reasons the gateway quotes
// from a seller's payment requirements) is untrusted text that ends up in the
// model's context and, in some clients, on the user's terminal. cleanText
// removes what a model reads but a human does not see, or what a terminal
// executes:
//   - C0 and C1 control characters except tab, newline and carriage return
//     (ANSI escape sequences start with ESC or CSI);
//   - format characters (Unicode Cf): bidi overrides and isolates,
//     zero-width characters, the BOM, soft hyphens;
//   - the tag block U+E0000–U+E007F: invisible look-alikes of ASCII used to
//     smuggle instructions;
//   - the variation selectors supplement U+E0100–U+E01EF, which can encode
//     arbitrary bytes after a visible character.
//
// Invalid UTF-8 becomes U+FFFD. It returns the clean text and the number of
// characters removed.
func cleanText(s string) (string, int) {
	if utf8.ValidString(s) && strings.IndexFunc(s, hidden) < 0 {
		return s, 0
	}
	s = strings.ToValidUTF8(s, "�")
	var b strings.Builder
	b.Grow(len(s))
	removed := 0
	for _, r := range s {
		if hidden(r) {
			removed++
			continue
		}
		b.WriteRune(r)
	}
	return b.String(), removed
}

func hidden(r rune) bool {
	switch {
	case r == '\t' || r == '\n' || r == '\r':
		return false
	case unicode.Is(unicode.Cc, r), unicode.Is(unicode.Cf, r):
		return true
	case r >= 0xE0000 && r <= 0xE007F, r >= 0xE0100 && r <= 0xE01EF:
		return true
	}
	return false
}

// cleanValue cleans every string (and object key) of a decoded JSON value.
func cleanValue(v any) any {
	switch x := v.(type) {
	case string:
		s, _ := cleanText(x)
		return s
	case []any:
		for i := range x {
			x[i] = cleanValue(x[i])
		}
		return x
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, e := range x {
			ck, _ := cleanText(k)
			out[ck] = cleanValue(e)
		}
		return out
	}
	return v
}

// Bounds of error details. The gateway's details can quote a seller's
// requirements (payment_refused: one reason per entry of its accepts list),
// so their size is the seller's choice.
const (
	maxDetailString = 256
	maxDetailItems  = 10
	maxDetailDepth  = 4
)

// boundValue bounds a decoded JSON value: strings to maxDetailString bytes,
// arrays and objects to maxDetailItems entries, nesting to maxDetailDepth.
// Every string is passed through prep (clean, then scrub) before it is cut,
// so that a cut never leaves a partial key.
func boundValue(v any, depth int, prep func(string) string) any {
	switch x := v.(type) {
	case string:
		s := prep(x)
		if cut, truncated := cutUTF8(s, maxDetailString); truncated {
			return cut + "…(truncated)"
		}
		return s
	case []any:
		if depth >= maxDetailDepth {
			return fmt.Sprintf("(%d items omitted)", len(x))
		}
		n := min(len(x), maxDetailItems)
		out := make([]any, 0, n+1)
		for _, e := range x[:n] {
			out = append(out, boundValue(e, depth+1, prep))
		}
		if len(x) > n {
			out = append(out, fmt.Sprintf("(%d more omitted)", len(x)-n))
		}
		return out
	case map[string]any:
		if depth >= maxDetailDepth {
			return fmt.Sprintf("(%d fields omitted)", len(x))
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		out := make(map[string]any, min(len(keys), maxDetailItems)+1)
		for _, k := range keys[:min(len(keys), maxDetailItems)] {
			ck, _ := cutUTF8(prep(k), 64)
			out[ck] = boundValue(x[k], depth+1, prep)
		}
		if len(keys) > maxDetailItems {
			out["omitted_fields"] = len(keys) - maxDetailItems
		}
		return out
	}
	return v
}

// cutUTF8 cuts s to at most n bytes on a rune boundary.
func cutUTF8(s string, n int) (string, bool) {
	if len(s) <= n {
		return s, false
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n], true
}
