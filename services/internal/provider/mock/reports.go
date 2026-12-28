package mock

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// SignatureHeader carries the simulated providers' callback signature: t=<unix seconds>,v1=<hex>, the HMAC-SHA256
// of "<t>.<body>" under the adapter's callback secret.
const SignatureHeader = "TG-Mock-Signature"

// fresh is how far a callback's time may be from the adapter's clock.
const fresh = 5 * time.Minute

// Reports reads the simulated providers' delivery reports:
//
//	{"events":[{"event_id":"e1","tenant":"…","operation_id":"…","status":"delivered"|"rejected"}]}
type Reports struct {
	Secret []byte           // empty: everything is refused
	Now    func() time.Time // nil: time.Now
}

// Sign is the signature header of a callback, for the simulation and its tests.
func Sign(secret []byte, at time.Time, body []byte) string {
	t := strconv.FormatInt(at.Unix(), 10)
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(t + "."))
	m.Write(body)
	return "t=" + t + ",v1=" + hex.EncodeToString(m.Sum(nil))
}

var errForged = errors.New("not authentic")

func (r *Reports) Parse(headers []provider.Header, body []byte) ([]provider.Report, error) {
	var signature []string
	for _, h := range headers {
		if http.CanonicalHeaderKey(h.Name) == http.CanonicalHeaderKey(SignatureHeader) {
			signature = append(signature, h.Value)
		}
	}
	if len(r.Secret) == 0 || len(signature) != 1 {
		return nil, errForged
	}
	stamp, _, _ := strings.Cut(strings.TrimPrefix(signature[0], "t="), ",")
	seconds, err := strconv.ParseInt(stamp, 10, 64)
	if err != nil || !hmac.Equal([]byte(Sign(r.Secret, time.Unix(seconds, 0), body)), []byte(signature[0])) {
		return nil, errForged
	}
	now := time.Now
	if r.Now != nil {
		now = r.Now
	}
	if d := now().Sub(time.Unix(seconds, 0)); d > fresh || d < -fresh {
		return nil, errors.New("stale")
	}
	var in struct {
		Events []struct {
			EventID     string `json:"event_id"`
			Tenant      string `json:"tenant"`
			OperationID string `json:"operation_id"`
			Status      string `json:"status"`
		} `json:"events"`
	}
	if err := json.Unmarshal(body, &in); err != nil || len(in.Events) == 0 || len(in.Events) > 100 {
		return nil, errors.New("not a report")
	}
	var out []provider.Report
	for _, e := range in.Events {
		outcome := map[string]provider.SendOutcome{"delivered": provider.Accepted, "rejected": provider.Rejected}[e.Status]
		if outcome == "" || e.EventID == "" || len(e.EventID) > 128 || e.Tenant == "" || len(e.OperationID) != 36 {
			return nil, errors.New("not a report")
		}
		out = append(out, provider.Report{EventID: e.EventID, Tenant: e.Tenant, OperationID: e.OperationID, Outcome: outcome})
	}
	return out, nil
}
