package core

// The sweeper's part in the audit archive: export often, verify now and then, and say when either falls behind.

import (
	"context"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

const (
	exportEvery = 10        // sweeper seconds
	verifyEvery = 24 * 3600 // the first one a minute after start
	exportLag   = 5 * time.Minute
)

// ExportAudit copies new audit rows to the archive. Decisions do not wait for it: when it has failed for 5 minutes
// an alarm says so.
func (s *Service) ExportAudit(ctx context.Context) error {
	var at time.Time
	if err := s.DB.Worker.QueryRow(ctx, "SELECT tg.clock()").Scan(&at); err != nil {
		return err
	}
	err := s.Trail.Export(ctx)
	if err == nil {
		s.exported = at
		_, err = s.DB.Worker.Exec(ctx, "UPDATE tg.alarms SET cleared_at = tg.clock() WHERE kind = 'audit_lag' AND cleared_at IS NULL")
		return err
	}
	if s.exported.IsZero() {
		s.exported = at
	}
	if at.Sub(s.exported) >= exportLag {
		if alarm := s.Trail.Alarm(ctx, "*", "audit_lag"); alarm != nil {
			return alarm
		}
	}
	return err
}

// VerifyAudit compares the trail with the archive and raises an alarm for each disagreement.
func (s *Service) VerifyAudit(ctx context.Context) error {
	found, err := s.Trail.Check(ctx)
	for _, f := range found {
		s.Log.Error("audit integrity", "tenant", f.Tenant, "kind", f.Kind, "ref", f.Ref)
	}
	return err
}

// trail does what of this is due in the sweeper's n-th second.
func (s *Service) trail(ctx context.Context, n int) {
	if s.Trail == nil {
		return
	}
	if n%exportEvery == 0 {
		if err := s.ExportAudit(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("audit export failed", "error", db.Safe(err))
		}
	}
	if n%verifyEvery == 60 {
		if err := s.VerifyAudit(ctx); err != nil && ctx.Err() == nil {
			s.Log.Error("audit check failed", "error", db.Safe(err))
		}
	}
}
