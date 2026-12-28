//go:build demo && listperf

// The cost of one page of the operator's list on a large tenant. Not part of the test script:
//
//	go test -tags 'demo listperf' -run ListPerf -v ./internal/core
package core_test

import (
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/testenv"
)

func TestListPerf(t *testing.T) {
	const rows = 200000
	e := testenv.New(t)
	for i := range 20 { // a full queue
		name := fmt.Sprint("user-", i)
		e.Queue("", testenv.Number(i), map[string]any{"initiator_ref": name, "session_binding": testenv.Binding(name),
			"end_user_ip": fmt.Sprintf("203.0.113.%d", 20+i)})
	}
	verified := e.Verified(testenv.Number(100))
	// 90 days of finished verifications, copies of one; one in 10,000 failed, for a rare filter
	e.Exec(`INSERT INTO tg.verifications SELECT (jsonb_populate_record(v, jsonb_build_object(
		'verification_id', 'vrf_' || md5(i::text), 'created_at', tg.clock() - i * interval '38 seconds',
		'status', CASE WHEN i % 10000 = 0 THEN 'failed' WHEN i % 7 = 0 THEN 'denied' WHEN i % 5 = 0 THEN 'expired'
			ELSE 'verified' END))).* FROM tg.verifications v, generate_series(1, $2::int) i WHERE v.verification_id = $1`, verified, rows)
	e.Exec("ANALYZE")
	o, err := e.Svc.OperatorSession(t.Context(), e.SignIn("a-reviewer-1").Token, false)
	if err != nil {
		t.Fatal(err)
	}
	measure := func(name string, q core.ListQuery) {
		var took []time.Duration
		var page *core.Page
		for range 40 {
			start := time.Now()
			if page, err = e.Svc.List(t.Context(), o, q); err != nil {
				t.Fatal(err)
			}
			took = append(took, time.Since(start))
		}
		slices.Sort(took)
		t.Logf("%-45s %2d items  p50 %6.1f ms  p95 %6.1f ms", name, len(page.Items),
			float64(took[20].Microseconds())/1000, float64(took[37].Microseconds())/1000)
	}
	if os.Getenv("TG_EXPLAIN") != "" { // the plans of the default page go to the server's log
		database := testenv.One[string](e, "SELECT current_database()")
		for _, set := range []string{"session_preload_libraries = 'auto_explain'", "auto_explain.log_min_duration = 0",
			"auto_explain.log_analyze = on", "auto_explain.log_buffers = on"} {
			e.Exec("ALTER DATABASE " + database + " SET " + set)
		}
		e.Restart()
		if _, err := e.Svc.List(t.Context(), o, core.ListQuery{Sort: "newest", Limit: 25}); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, sort := range []string{"newest", "longest_waiting"} {
		for _, pending := range []bool{false, true} {
			measure(fmt.Sprintf("%s pending=%v", sort, pending), core.ListQuery{Sort: sort, Pending: pending, Limit: 25})
		}
		first, err := e.Svc.List(t.Context(), o, core.ListQuery{Sort: sort, Limit: 25})
		if err != nil {
			t.Fatal(err)
		}
		measure(sort+" second page", core.ListQuery{Sort: sort, Limit: 25, Cursor: *first.NextCursor})
		for _, status := range []string{"manual_review", "verified", "failed", "unavailable"} {
			measure(sort+" status="+status, core.ListQuery{Sort: sort, Status: status, Limit: 25})
		}
	}
	// a small tenant beside the large one
	if o, err = e.Svc.OperatorSession(t.Context(), e.SignIn("b-reviewer-1").Token, false); err != nil {
		t.Fatal(err)
	}
	e.Queue(e.Tenants[1].Keys[0].Key, testenv.Number(101), nil)
	measure("small tenant, newest", core.ListQuery{Sort: "newest", Limit: 25})
}
