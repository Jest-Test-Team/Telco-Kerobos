package relying

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestUnansweredWriteAndCommitDecision(t *testing.T) {
	pg := func(code string) error {
		return &pgconn.PgError{Code: code, Message: "from the server"}
	}
	for _, c := range []struct {
		name string
		err  error
		want bool
	}{
		{"nil", nil, false},
		{"deadline", context.DeadlineExceeded, true},
		{"canceled", context.Canceled, true},
		{"eof", io.EOF, true},
		{"plain error", errors.New("driver gave up"), true},
		{"local failure", localFailure{errors.New("boom")}, false},
		{"nonce unused row", errNonceUsed, false},
		{"unique violation", pg("23505"), false},
		{"serialization failure", pg("40001"), false},
		{"deadlock", pg("40P01"), false},
		{"undefined table", pg("42P01"), false},
		{"connection failure", pg("08006"), true},
		{"connection does not exist", pg("08003"), true},
		{"transaction resolution unknown", pg("08007"), true},
		{"statement completion unknown", pg("40003"), true},
		{"admin shutdown", pg("57P01"), true},
		{"crash shutdown", pg("57P02"), true},
		{"cannot connect now", pg("57P03"), true},
		{"query canceled", pg("57014"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := unanswered(c.err); got != c.want {
				t.Fatalf("unanswered(%v)=%v, want %v", c.err, got, c.want)
			}
		})
	}
}
