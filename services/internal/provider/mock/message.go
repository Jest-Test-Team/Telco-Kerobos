package mock

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/provider"
)

// Delivery is where a fake message provider "delivers". Builds without the demo tag have no inbox.
type Delivery func(ctx context.Context, op provider.SendOp) error

// Discard delivers nowhere.
func Discard(context.Context, provider.SendOp) error { return nil }

// Inbox stores messages in the mock schema, readable for 10 minutes.
func Inbox(pool *pgxpool.Pool) Delivery {
	return func(ctx context.Context, op provider.SendOp) error {
		return db.InTenant(ctx, pool, op.Tenant, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `INSERT INTO mock.demo_messages (tenant_id, verification_id, channel, code,
				sent_at, expires_at) VALUES ($1,$2,$3,$4, tg.clock(), tg.clock() + interval '10 minutes')`,
				op.Tenant, op.VerificationID, op.Channel, op.Code)
			return err
		})
	}
}

// Messenger is a fake SMS or voice provider.
type Messenger struct {
	Name    string
	Deliver Delivery
}

func (m *Messenger) ID() string          { return m.Name }
func (m *Messenger) Environment() string { return "mock" }

func (m *Messenger) Send(ctx context.Context, op provider.SendOp) provider.SendOutcome {
	switch {
	case op.Script == "sms_unavailable" && op.Channel == "sms", op.Script == "voice_unavailable" && op.Channel == "voice":
		return provider.NotSent
	case op.Script == "send_ambiguous":
		return provider.Ambiguous
	}
	if err := m.Deliver(ctx, op); err != nil {
		return provider.Ambiguous
	}
	return provider.Accepted
}
