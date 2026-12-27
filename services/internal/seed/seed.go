// Package seed creates the two demo tenants, through the administrator's database role.
package seed

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/keys"
)

var (
	Audiences = []string{"routekit", "demo-shop"}
	// Scopes is every tenant scope in the contract.
	Scopes = []string{"verifications:write", "verifications:read", "results:read", "evidence:issue",
		"evidence:verify", "sim_swap:check", "demo:inbox"}
	purposes = []string{"signup", "login", "transaction", "account_recovery", "number_change"}
)

type Key struct {
	Name      string   `json:"name"`
	Key       string   `json:"key"`
	Scopes    []string `json:"scopes"`
	Audiences []string `json:"audiences"`
}

type Tenant struct {
	Name     string `json:"name"`
	TenantID string `json:"tenant_id"`
	Keys     []Key  `json:"keys"`
}

// File is services/.local/demo-keys.json.
type File struct {
	Version int      `json:"version"`
	BaseURL string   `json:"base_url"`
	Tenants []Tenant `json:"tenants"`
}

// Run creates or refreshes the tenants. Old keys of a tenant are revoked.
func Run(ctx context.Context, admin *pgxpool.Config, ring *keys.Ring, names ...string) ([]Tenant, error) {
	conn, err := pgx.ConnectConfig(ctx, admin.ConnConfig.Copy())
	if err != nil {
		return nil, err
	}
	defer conn.Close(ctx)
	var out []Tenant
	err = pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
		exec := func(sql string, args ...any) error {
			_, err := tx.Exec(ctx, sql, args...)
			return err
		}
		if err := exec("SET LOCAL ROLE tg_admin"); err != nil {
			return err
		}
		for _, name := range names {
			sum := sha256.Sum256([]byte("telcoguard-demo-tenant:" + name))
			t := Tenant{Name: name, TenantID: "ten_" + hex.EncodeToString(sum[:16])}
			if err := exec(`INSERT INTO tg.tenants (tenant_id, name) VALUES ($1,$2) ON CONFLICT DO NOTHING`, t.TenantID, name); err != nil {
				return err
			}
			for _, a := range Audiences {
				if err := exec(`INSERT INTO tg.audiences (tenant_id, audience) VALUES ($1,$2) ON CONFLICT DO NOTHING`, t.TenantID, a); err != nil {
					return err
				}
			}
			for _, p := range purposes {
				if err := exec(`INSERT INTO tg.policies (tenant_id, purpose, version, allowed_methods, allowed_countries)
					VALUES ($1,$2,1,'{number_verification,sms_otp,voice_otp}','{GB,TW}') ON CONFLICT DO NOTHING`, t.TenantID, p); err != nil {
					return err
				}
			}
			if err := exec(`UPDATE tg.api_keys SET revoked_at = tg.clock() WHERE tenant_id=$1 AND revoked_at IS NULL`, t.TenantID); err != nil {
				return err
			}
			for _, k := range []Key{{Name: "full", Scopes: Scopes}, {Name: "no-results", Scopes: without(Scopes, "results:read")}} {
				id, secret := make([]byte, 6), make([]byte, 32)
				rand.Read(id)
				rand.Read(secret)
				k.Key = fmt.Sprintf("tg_%x_%x", id, secret)
				k.Audiences = Audiences
				if err := exec(`INSERT INTO tg.api_keys (key_id, tenant_id, secret_hmac, scopes, audiences) VALUES ($1,$2,$3,$4,$5)`,
					hex.EncodeToString(id), t.TenantID, ring.MAC("apikey", hex.EncodeToString(secret)), k.Scopes, k.Audiences); err != nil {
					return err
				}
				t.Keys = append(t.Keys, k)
			}
			if err := exec(`INSERT INTO tg.audit_events (tenant_id, actor_type, actor_id, action, target_id)
				VALUES ($1,'admin','demo-seed','tenant.seeded',$1)`, t.TenantID); err != nil {
				return err
			}
			out = append(out, t)
		}
		return nil
	})
	return out, err
}

func without(list []string, x string) (out []string) {
	for _, s := range list {
		if s != x {
			out = append(out, s)
		}
	}
	return out
}
