package evidence

import (
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// TransactionDigest builds the canonical bytes of evidence spec section 3.1 and
// returns their digest.
func TransactionDigest(txnID, purpose string, lines ...string) (string, error) {
	var b strings.Builder
	for _, l := range append([]string{"tg-txn-v1", txnID, purpose}, lines...) {
		if strings.ContainsAny(l, "\r\n") {
			return "", errors.New("a transaction line contains a line break")
		}
		b.WriteString(l)
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return base64.RawURLEncoding.EncodeToString(sum[:]), nil
}
