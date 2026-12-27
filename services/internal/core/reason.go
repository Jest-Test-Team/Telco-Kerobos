package core

import (
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"strings"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
)

// CheckReason judges an operator's reason exactly as the request gave it, nil when it was absent (contract,
// ReviewReason), and returns the text to keep. The answers never quote it.
func CheckReason(raw jsontext.Value) (string, error) {
	if len(raw) == 0 || raw.Kind() == 'n' {
		return "", Fail(422, "reason_required")
	}
	var text string
	if raw.Kind() != '"' || jsonv2.Unmarshal(raw, &text) != nil {
		return "", invalid("reason")
	}
	// what the screens' trim() removes: Unicode spaces and the byte order mark, but not U+0085
	text = strings.TrimFunc(text, func(r rune) bool { return r != 0x85 && unicode.IsSpace(r) || r == 0xfeff })
	if text == "" {
		return "", Fail(422, "reason_required")
	}
	if n := utf8.RuneCountInString(text); n < 5 || n > 200 || strings.ContainsRune(text, 0) || personal(text) {
		return "", Fail(422, "reason_invalid")
	}
	return text, nil
}

// personal reports an "@" or a run of six digits. Spaces, punctuation, symbols and control characters do not end
// a run; anything else, a letter above all, does.
func personal(text string) bool {
	run := 0
	for _, r := range norm.NFKC.String(text) {
		switch {
		case r == '@':
			return true
		case unicode.IsDigit(r):
			if run++; run == 6 {
				return true
			}
		case !unicode.In(r, unicode.Z, unicode.P, unicode.S, unicode.C):
			run = 0
		}
	}
	return false
}
