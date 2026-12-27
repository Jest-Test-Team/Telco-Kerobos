//go:build demo

package api

import (
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/core"
	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/db"
)

type demoMessage struct {
	Channel    string    `json:"channel"`
	Code       string    `json:"code"`
	SentAt     time.Time `json:"sent_at"`
	Superseded bool      `json:"superseded"`
}

// demoRoutes exists only in builds with the demo tag.
func (a *API) demoRoutes(mux *http.ServeMux) {
	mux.Handle("GET /v1/demo/inbox", a.handle(op{scope: "demo:inbox", run: func(c call) (answer, error) {
		return a.inbox(c)
	}}))
}

func (a *API) inbox(c call) (answer, error) {
	messages := []demoMessage{}
	err := db.InTenant(c.ctx, a.Core.DB.App, c.p.TenantID, func(tx pgx.Tx) error {
		var found bool
		if err := tx.QueryRow(c.ctx, `SELECT EXISTS (SELECT 1 FROM tg.verifications WHERE tenant_id=$1 AND verification_id=$2)`,
			c.p.TenantID, c.query).Scan(&found); err != nil {
			return err
		}
		if !found {
			return core.Fail(404, "not_found")
		}
		rows, err := tx.Query(c.ctx, `SELECT m.channel, m.code, m.sent_at, EXISTS (SELECT 1 FROM tg.code_sends s
				WHERE s.tenant_id = m.tenant_id AND s.verification_id = m.verification_id
				  AND s.state IN ('accepted','ambiguous','rejected') AND s.created_at > m.sent_at)
			FROM mock.demo_messages m WHERE m.tenant_id=$1 AND m.verification_id=$2 AND m.expires_at > tg.clock()
			ORDER BY m.sent_at DESC`, c.p.TenantID, c.query)
		if err != nil {
			return err
		}
		messages, err = pgx.CollectRows(rows, func(r pgx.CollectableRow) (m demoMessage, err error) {
			err = r.Scan(&m.Channel, &m.Code, &m.SentAt, &m.Superseded)
			m.SentAt = m.SentAt.UTC()
			return m, err
		})
		return err
	})
	return ok(200, map[string]any{"messages": messages}, err)
}
