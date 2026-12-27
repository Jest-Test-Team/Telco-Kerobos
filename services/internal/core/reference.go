package core

import (
	"crypto/rand"
	"strings"
)

// newSupportReference is TG- and eight characters. The fifth is always a letter, so no reference has more than
// four digits in a row and none can be taken for a phone number or a code.
func newSupportReference() string {
	var b [1]byte
	rand.Read(b[:])
	s := strings.ToUpper(randomHex(4))
	return "TG-" + s[:4] + string(rune('A'+b[0]%6)) + s[5:]
}
