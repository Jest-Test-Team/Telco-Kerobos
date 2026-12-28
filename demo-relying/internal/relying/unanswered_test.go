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
	common := []struct {
		name string
		err  error
	}{
		{"nil", nil},
		{"deadline", context.DeadlineExceeded},
		{"canceled", context.Canceled},
		{"eof", io.EOF},
		{"plain error", errors.New("driver gave up")},
		{"local failure", localFailure{errors.New("boom")}},
		{"nonce unused row", errNonceUsed},
		{"missing payment", errNotFound},
		{"unique violation", pg("23505")},
		{"foreign key", pg("23503")},
		{"serialization failure", pg("40001")},
		{"deadlock", pg("40P01")},
		{"statement completion unknown", pg("40003")},
		{"undefined table", pg("42P01")},
		{"connection failure", pg("08006")},
		{"transaction resolution unknown", pg("08007")},
		{"insufficient resources", pg("53000")},
		{"admin shutdown", pg("57P01")},
		{"crash shutdown", pg("57P02")},
		{"system error", pg("58000")},
		{"internal error", pg("XX000")},
	}
	preWant := map[string]bool{
		"nil": false, "deadline": true, "canceled": true, "eof": true, "plain error": true,
		"local failure": false, "nonce unused row": false, "missing payment": false,
		"unique violation": false, "foreign key": false, "serialization failure": false, "deadlock": false,
		"statement completion unknown": true, "undefined table": false,
		"connection failure": true, "transaction resolution unknown": true,
		"insufficient resources": true, "admin shutdown": true, "crash shutdown": true,
		"system error": true, "internal error": true,
	}
	commitWant := map[string]bool{
		"nil": false, "deadline": true, "canceled": true, "eof": true, "plain error": true,
		"local failure": false, "nonce unused row": false, "missing payment": false,
		"unique violation": false, "foreign key": false, "serialization failure": false, "deadlock": false,
		"statement completion unknown": true, "undefined table": true,
		"connection failure": true, "transaction resolution unknown": true,
		"insufficient resources": true, "admin shutdown": true, "crash shutdown": true,
		"system error": true, "internal error": true,
	}
	for _, c := range common {
		t.Run("pre-commit/"+c.name, func(t *testing.T) {
			if got := unanswered(c.err); got != preWant[c.name] {
				t.Fatalf("unanswered(%v)=%v, want %v", c.err, got, preWant[c.name])
			}
		})
		t.Run("commit/"+c.name, func(t *testing.T) {
			err := c.err
			if err != nil {
				err = commitFailure{err}
			}
			if got := unansweredCommit(err); got != commitWant[c.name] {
				t.Fatalf("unansweredCommit(%v)=%v, want %v", c.err, got, commitWant[c.name])
			}
		})
	}
}
