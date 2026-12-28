package core

// The sweeper's part in the audit archive: export often, verify now and then, and say when either falls behind.

import (
	"context"
	"encoding/hex"
	"sync"
	"time"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

const (
	exportEvery = 10 * time.Second
	verifyEvery = 24 * time.Hour // the first one a minute after start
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
	marks, err := s.Trail.Marks(ctx)
	if err != nil {
		return err
	}
	for _, m := range marks {
		s.Log.Info("audit mark", "tenant", m.Tenant, "seq", m.Seq, "mac", hex.EncodeToString(m.MAC))
	}
	found, err := s.Trail.CheckWithin(ctx)
	for _, f := range found {
		s.Log.Error("audit integrity", "tenant", f.Tenant, "kind", f.Kind, "ref", f.Ref)
	}
	return err
}

// runTrail exports and checks beside the sweeper, so that an archive that is slow or silent holds up nothing else.
func (s *Service) runTrail(ctx context.Context) {
	if s.Trail == nil {
		return
	}
	s.Trail.Archived = func() { crashPoint("export.archived") }
	var wg sync.WaitGroup
	every := func(first, period time.Duration, what string, job func(context.Context) error) {
		wg.Go(func() {
			t := time.NewTimer(first)
			defer t.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
				if err := job(ctx); err != nil && ctx.Err() == nil {
					s.Log.Error(what, "error", db.Safe(err))
				}
				t.Reset(period)
			}
		})
	}
	every(time.Second, exportEvery, "audit export failed", s.ExportAudit)
	every(time.Minute, verifyEvery, "audit check failed", s.VerifyAudit)
	wg.Wait()
}
