package seed

import (
	"context"
	"crypto/sha256"
	"encoding/hex"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Operator is a made-up person who can sign in at the test provider.
type Operator struct {
	Tenant, Subject, Name, Role string
	UserRef                     string // the tenant's own id for this person: a case that names it is their own
	Disabled                    bool
}

// ID is the operator id the seeded account gets.
func (o Operator) ID() string {
	sum := sha256.Sum256([]byte("telcoguard-demo-operator:" + o.Subject))
	return "opr_" + hex.EncodeToString(sum[:16])
}

// Operators are the demo accounts: each role in both tenants, a second reviewer so that two can compete, and one
// account that is disabled.
var Operators = []Operator{
	{Tenant: "demo-a", Subject: "a-reviewer-1", Name: "Test Reviewer A", Role: "reviewer", UserRef: "staff_reviewer_a"},
	{Tenant: "demo-a", Subject: "a-reviewer-2", Name: "Test Reviewer B", Role: "reviewer", UserRef: "staff_reviewer_b"},
	{Tenant: "demo-a", Subject: "a-viewer", Name: "Test Viewer", Role: "viewer", UserRef: "staff_viewer"},
	{Tenant: "demo-a", Subject: "a-disabled", Name: "Test Disabled Reviewer", Role: "reviewer", UserRef: "staff_disabled", Disabled: true},
	{Tenant: "demo-b", Subject: "b-reviewer-1", Name: "Test Reviewer (tenant B)", Role: "reviewer", UserRef: "staff_reviewer_a"},
	{Tenant: "demo-b", Subject: "b-viewer", Name: "Test Viewer (tenant B)", Role: "viewer", UserRef: "staff_viewer"},
}

// SeedOperators creates or refreshes the demo operators for one issuer, as the administrator. tenants are those
// Run made.
func SeedOperators(ctx context.Context, admin *pgxpool.Config, issuer string, tenants []Tenant) error {
	conn, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return err
	}
	defer conn.Close(ctx)
	ids := map[string]string{}
	for _, t := range tenants {
		ids[t.Name] = t.TenantID
	}
	return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SET LOCAL ROLE tg_admin"); err != nil {
			return err
		}
		for _, o := range Operators {
			if ids[o.Tenant] == "" {
				continue
			}
			if _, err := tx.Exec(ctx, `INSERT INTO tg.operators (tenant_id, operator_id, idp_issuer, idp_subject,
				display_name, role, tenant_user_ref, disabled_at)
				VALUES ($1,$2,$3,$4,$5,$6,$7, CASE WHEN $8 THEN tg.clock() END)
				ON CONFLICT (tenant_id, operator_id) DO UPDATE SET idp_issuer = excluded.idp_issuer,
				role = excluded.role, display_name = excluded.display_name, disabled_at = excluded.disabled_at`,
				ids[o.Tenant], o.ID(), issuer, o.Subject, o.Name, o.Role, o.UserRef, o.Disabled); err != nil {
				return err
			}
		}
		return nil
	})
}
