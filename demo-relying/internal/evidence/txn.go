package evidence

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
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

// UnverifiedExpiry reads exp without checking anything, or returns the zero
// time. It is only for deciding how long retrying a key fetch is worthwhile.
func UnverifiedExpiry(token []byte) time.Time {
	var t struct{ Payload string }
	var c struct{ Exp int64 }
	if json.Unmarshal(token, &t) != nil {
		return time.Time{}
	}
	payload, err := decodeB64(t.Payload)
	if err != nil || json.Unmarshal(payload, &c) != nil || c.Exp <= 0 {
		return time.Time{}
	}
	return time.Unix(c.Exp, 0)
}
