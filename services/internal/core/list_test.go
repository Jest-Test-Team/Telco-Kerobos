//go:build demo

package core_test

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

// reference states the list's order and filters in one statement over every verification: plain, and too dear to
// serve. The pages must give exactly its rows.
const reference = `WITH r AS (
	SELECT v.verification_id AS id, v.created_at,
		coalesce(c.state = 'pending' AND c.expires_at > tg.clock(), false) AS waiting, c.requested_at,
		CASE WHEN v.status IN ('checking_network','code_available','code_sent') AND v.expires_at <= tg.clock() THEN 'expired'
		     WHEN v.status = 'manual_review' AND c.state = 'pending' AND c.expires_at <= tg.clock() THEN 'expired'
		     ELSE v.status END AS status
	FROM tg.verifications v LEFT JOIN tg.review_cases c USING (tenant_id, verification_id) WHERE v.tenant_id = $1)
SELECT id FROM r WHERE ($3 = '' OR status = $3) AND (NOT $4 OR waiting)
ORDER BY CASE WHEN $2 = 'longest_waiting' AND waiting THEN 0 ELSE 1 END,
	CASE WHEN $2 = 'longest_waiting' AND waiting THEN requested_at END,
	CASE WHEN NOT ($2 = 'longest_waiting' AND waiting) THEN created_at END DESC, id`

func TestListPagesMatchTheWholeOrder(t *testing.T) {
	e := testenv.New(t)
	queue := func(i int) {
		name := fmt.Sprint("user-", i)
		e.Queue("", testenv.Number(i), map[string]any{"initiator_ref": name, "session_binding": testenv.Binding(name),
			"end_user_ip": fmt.Sprintf("203.0.113.%d", 20+i)})
	}
	queue(0) // runs out below and is not swept
	queue(1)
	e.Start(testenv.Number(40), []string{"sms_otp"}, nil) // runs out in progress, not swept
	e.Advance(15 * time.Minute)
	for i := 2; i < 8; i++ {
		queue(i)
		if i%3 != 0 {
			e.Advance(time.Duration(i%2) * time.Second) // some share a time
		}
	}
	verified := e.Verified(testenv.Number(41))
	e.Verified(testenv.Number(42))
	e.Start(testenv.Number(43), []string{"sms_otp"}, map[string]any{"demo_scenario": "sim_swap_detected"})
	e.Start(testenv.Number(44), []string{"sms_otp"}, nil)
	// ties in creation time, older than everything waiting and between
	e.Exec(`INSERT INTO tg.verifications SELECT (jsonb_populate_record(v, jsonb_build_object(
		'verification_id', 'vrf_' || md5(i::text), 'created_at', tg.clock() - (i / 4) * interval '4 minutes',
		'status', CASE WHEN i % 3 = 0 THEN 'denied' ELSE 'verified' END))).*
		FROM tg.verifications v, generate_series(1, 24) i WHERE v.verification_id = $1`, verified)
	e.Advance(6 * time.Minute) // the first two cases and the code flows are past their time
	session := e.SignIn("a-reviewer-1")
	o, err := e.Svc.OperatorSession(t.Context(), session.Token, false)
	if err != nil {
		t.Fatal(err)
	}
	ids := func(p *core.Page) (out []string) {
		for _, item := range p.Items {
			out = append(out, item.VerificationID)
		}
		return out
	}
	for _, sort := range []string{"newest", "longest_waiting"} {
		for _, pending := range []bool{false, true} {
			for _, status := range []string{"", "manual_review", "expired", "verified", "denied", "failed", "code_available"} {
				rows, err := e.Admin.Query(t.Context(), reference, e.Tenants[0].TenantID, sort, status, pending)
				if err != nil {
					t.Fatal(err)
				}
				all, err := pgx.CollectRows(rows, pgx.RowTo[string])
				if err != nil {
					t.Fatal(err)
				}
				for _, limit := range []int{1, 3, 7, 100} {
					name := fmt.Sprintf("%s pending=%v status=%q limit=%d", sort, pending, status, limit)
					q := core.ListQuery{Sort: sort, Pending: pending, Status: status, Limit: limit}
					var pages [][]string
					var last *core.Page
					for range len(all) + 2 {
						if last, err = e.Svc.List(t.Context(), o, q); err != nil {
							t.Fatal(name, err)
						}
						pages = append(pages, ids(last))
						if last.NextCursor == nil {
							break
						}
						q.Cursor = *last.NextCursor
					}
					if got := slices.Concat(pages...); !slices.Equal(got, all) {
						t.Errorf("%s forward:\n %v\nwant %v", name, got, all)
						continue
					}
					// back from the last page, the same rows
					back := ids(last)
					for range len(all) + 2 {
						if last.PreviousCursor == nil {
							break
						}
						q.Cursor = *last.PreviousCursor
						if last, err = e.Svc.List(t.Context(), o, q); err != nil {
							t.Fatal(name, err)
						}
						back = append(ids(last), back...)
					}
					if !slices.Equal(back, all) {
						t.Errorf("%s back:\n %v\nwant %v", name, back, all)
					}
				}
			}
		}
	}
}
