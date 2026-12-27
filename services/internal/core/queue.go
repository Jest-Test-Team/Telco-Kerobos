package core

// The operator's list and single case. Every query runs in the operator's own tenant, under row security, and
// changes nothing.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Jest-Test-Team/Telco-Kerobos/services/internal/evidence"
)

type HistoryActor struct {
	Type        string `json:"type"`
	ID          string `json:"id,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
}

type HistoryEntry struct {
	ID               string       `json:"id"`
	Actor            HistoryActor `json:"actor"`
	Decision         string       `json:"decision"`
	Reason           string       `json:"reason,omitempty"`
	ReasonCodes      []string     `json:"reason_codes,omitempty"`
	AcknowledgedGaps []string     `json:"acknowledged_gaps,omitempty"`
	DecidedAt        time.Time    `json:"decided_at"`
}

type CaseReview struct {
	State             string          `json:"state"`
	Version           int             `json:"version,omitempty"`
	RequestedAt       *time.Time      `json:"requested_at,omitempty"`
	ExpiresAt         *time.Time      `json:"expires_at,omitempty"`
	RequiredApprovals int             `json:"required_approvals,omitempty"`
	AllowedActions    []string        `json:"allowed_actions"`
	UnavailableReason string          `json:"unavailable_reason,omitempty"`
	RequiredGaps      []string        `json:"required_gaps,omitempty"`
	History           *[]HistoryEntry `json:"history,omitempty"`
}

// OperatorView is the OperatorVerification of the contract. Never a full number, a code or a token.
type OperatorView struct {
	VerificationID   string            `json:"verification_id"`
	Status           string            `json:"status"`
	Purpose          string            `json:"purpose"`
	Audience         string            `json:"audience"`
	PhoneMasked      string            `json:"phone_masked"`
	Method           *string           `json:"method"`
	Possession       string            `json:"possession"`
	NetworkCheck     *NetworkCheckView `json:"network_check,omitempty"`
	SystemDecision   *string           `json:"system_decision"`
	Decision         *string           `json:"decision"`
	DecisionReasons  []string          `json:"decision_reasons"`
	Signals          *evidence.Signals `json:"signals,omitempty"`
	Unresolved       int               `json:"unresolved_signal_count"`
	ServerTime       time.Time         `json:"server_time"`
	PolicyVersion    int               `json:"policy_version"`
	CreatedAt        time.Time         `json:"created_at"`
	CompletedAt      *time.Time        `json:"completed_at,omitempty"`
	SupportReference string            `json:"support_reference"`
	ProviderMode     string            `json:"provider_mode"`
	Evidence         EvidenceMeta      `json:"evidence"`
	Review           CaseReview        `json:"review"`
}

// operatorView builds one case as this operator may see it. detail adds signals, the network check and history.
func operatorView(ctx context.Context, tx pgx.Tx, o *Operator, id string, detail bool) (*OperatorView, error) {
	v, err := load(ctx, tx, o.TenantID, id, false)
	if err != nil {
		return nil, err
	}
	at, err := now(ctx, tx)
	if err != nil {
		return nil, err
	}
	r := CaseReview{State: "not_required", AllowedActions: []string{}}
	var endUser *string
	var version, approvals int
	var requested, expires time.Time
	var gaps []string
	var remembered bool
	err = tx.QueryRow(ctx, `SELECT c.version, c.required_approvals, c.requested_at, c.expires_at, v.end_user_ref,
		tg.review_gaps(v.signals), tg.remembered_swap_applies(v.verification_id)
		FROM tg.review_cases c JOIN tg.verifications v USING (tenant_id, verification_id)
		WHERE c.tenant_id=$1 AND c.verification_id=$2`, o.TenantID, id).
		Scan(&version, &approvals, &requested, &expires, &endUser, &gaps, &remembered)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	v.expire(at) // as the sweeper will write it
	if v.review != nil {
		r.State, r.Version, r.RequiredApprovals = v.review.State, version, approvals
		r.RequestedAt, r.ExpiresAt = utc(&requested), utc(&expires)
	}
	pending := r.State == "pending"
	own := o.UserRef != nil && (*o.UserRef == v.InitiatorRef || endUser != nil && *o.UserRef == *endUser)
	if pending {
		r.RequiredGaps = gaps
	}
	switch {
	case !o.Reviewer():
		r.UnavailableReason = "view_only"
	case pending && own:
		r.UnavailableReason = "own_case"
	case pending:
		if v.Possession == "verified" && v.Signals.SimSwap.State != "detected" && !remembered && v.OldestObserved != nil {
			r.AllowedActions = append(r.AllowedActions, "approve")
		}
		r.AllowedActions = append(r.AllowedActions, "reject")
	case v.Status == "approved" && v.BlockedAt == nil:
		r.AllowedActions = append(r.AllowedActions, "block_evidence")
	default:
		r.UnavailableReason = "not_pending"
	}
	out := &OperatorView{VerificationID: v.ID, Status: v.Status, Purpose: v.Purpose, Audience: v.Audience,
		PhoneMasked: v.PhoneMasked, Method: v.Method, Possession: v.Possession, SystemDecision: v.SystemDecision,
		Decision: v.Decision, DecisionReasons: v.Reasons, ServerTime: at, PolicyVersion: v.PolicyVersion,
		CreatedAt: v.Created.UTC(), SupportReference: v.Reference, ProviderMode: v.Mode}
	for _, s := range []evidence.Signal{v.Signals.SimSwap, v.Signals.Mismatch} {
		if s.State == "not_checked" || s.State == "unavailable" {
			out.Unresolved++
		}
	}
	if v.Status != "manual_review" {
		out.CompletedAt = utc(v.Completed)
	}
	if out.Evidence, err = evidenceMeta(ctx, tx, v, at); err != nil {
		return nil, err
	}
	if detail {
		out.NetworkCheck = &NetworkCheckView{v.Network.Result, v.Network.Reason}
		out.Signals = &v.Signals
		if r.State != "not_required" {
			h, err := history(ctx, tx, o.TenantID, id)
			if err != nil {
				return nil, err
			}
			r.History = &h
		}
	}
	out.Review = r
	return out, nil
}

var historyDecisions = map[string]string{"review.queued": "sent_to_review", "review.approved": "approved",
	"review.rejected": "rejected", "review.expired": "expired", "review.closed_sim_swap": "closed_sim_swap",
	"evidence.blocked": "evidence_blocked"}

// history is read from the audit trail, newest first. Entries are numbered within their case, so that nothing
// tells how much happens elsewhere.
func history(ctx context.Context, tx pgx.Tx, tenant, id string) ([]HistoryEntry, error) {
	rows, err := tx.Query(ctx, `SELECT a.action, a.actor_type, a.actor_id, a.occurred_at, coalesce(r.actor_name, ''),
		coalesce(r.reason, ''), a.detail->'reason_codes', a.detail->'acknowledged_gaps'
		FROM tg.audit_events a LEFT JOIN tg.review_reasons r ON r.tenant_id = a.tenant_id
		AND r.reason_id = (a.detail->>'reason_id')::uuid
		WHERE a.tenant_id=$1 AND a.target_id=$2 ORDER BY a.occurred_at, a.event_id`, tenant, id)
	if err != nil {
		return nil, err
	}
	out := []HistoryEntry{}
	var action, actorType, actorID, name, reason string
	var at time.Time
	var codes, gaps []byte
	_, err = pgx.ForEachRow(rows, []any{&action, &actorType, &actorID, &at, &name, &reason, &codes, &gaps}, func() error {
		decision, ok := historyDecisions[action]
		if !ok {
			return nil
		}
		e := HistoryEntry{ID: "h" + strconv.Itoa(len(out)+1), Actor: HistoryActor{Type: "system"}, Decision: decision,
			Reason: reason, DecidedAt: at.UTC()}
		if actorType == "operator" {
			e.Actor = HistoryActor{"operator", actorID, name}
		}
		for _, f := range []struct {
			raw  []byte
			into *[]string
		}{{codes, &e.ReasonCodes}, {gaps, &e.AcknowledgedGaps}} {
			if f.raw != nil {
				if err := json.Unmarshal(f.raw, f.into); err != nil {
					return err
				}
			}
		}
		out = append(out, e)
		return nil
	})
	slices.Reverse(out)
	return out, err
}

// Case is one verification of the operator's tenant; another tenant's is not found.
func (s *Service) Case(ctx context.Context, o *Operator, id string) (out *OperatorView, err error) {
	err = s.tx(ctx, o.TenantID, func(tx pgx.Tx) error {
		out, err = operatorView(ctx, tx, o, id, true)
		return err
	})
	return out, err
}

type ListQuery struct {
	Status, Sort, Cursor string
	Pending              bool
	Limit                int
}

type Page struct {
	Items          []*OperatorView `json:"items"`
	NextCursor     *string         `json:"next_cursor"`
	PreviousCursor *string         `json:"previous_cursor"`
	PendingCount   int             `json:"pending_review_count"`
	PendingLimit   int             `json:"pending_review_limit"`
	ServerTime     time.Time       `json:"server_time"`
	ProviderMode   string          `json:"provider_mode"`
}

// cursor is a place in one ordering: the key of a row, and which side of it is asked for.
type cursor struct {
	Sort  string `json:"s"`
	Back  bool   `json:"b,omitempty"`
	Group int    `json:"g"`
	Key   int64  `json:"k"`
	ID    string `json:"i"`
}

func (c cursor) String() *string {
	b, _ := json.Marshal(c)
	s := base64.RawURLEncoding.EncodeToString(b)
	return &s
}

var statuses = []string{"checking_network", "code_available", "code_sent", "verified", "approved", "manual_review",
	"denied", "failed", "expired", "unavailable"}

// listRows gives each verification its place: (grp, k, id) ascending. Newest first counts time backwards; longest
// waiting puts the cases still waiting first, the oldest of them on top, then the rest newest first. A status is
// the one a reader would be shown, also before the sweeper has written it.
const listRows = `WITH t AS (SELECT tg.clock() AS now), r AS (
	SELECT v.verification_id AS id, v.created_at,
		c.state = 'pending' AND c.expires_at > t.now AS waiting, c.requested_at,
		CASE WHEN v.status IN ('checking_network','code_available','code_sent') AND v.expires_at <= t.now THEN 'expired'
		     WHEN v.status = 'manual_review' AND c.state = 'pending' AND c.expires_at <= t.now THEN 'expired'
		     ELSE v.status END AS status
	FROM t, tg.verifications v LEFT JOIN tg.review_cases c USING (tenant_id, verification_id)
	WHERE v.tenant_id = $1),
p AS (SELECT id,
	CASE WHEN $2 = 'longest_waiting' AND waiting THEN 0 ELSE 1 END AS grp,
	CASE WHEN $2 = 'longest_waiting' AND waiting THEN (extract(epoch FROM requested_at) * 1000000)::bigint
	     ELSE -(extract(epoch FROM created_at) * 1000000)::bigint END AS k
	FROM r WHERE ($3 = '' OR status = $3) AND (NOT $4 OR coalesce(waiting, false)))
SELECT grp, k, id FROM p `

// List is one page of the operator's tenant.
func (s *Service) List(ctx context.Context, o *Operator, q ListQuery) (*Page, error) {
	if q.Sort != "newest" && q.Sort != "longest_waiting" {
		return nil, invalid("sort")
	}
	if q.Status != "" && !slices.Contains(statuses, q.Status) {
		return nil, invalid("status")
	}
	if q.Limit < 1 || q.Limit > 100 {
		return nil, invalid("limit")
	}
	var from *cursor
	if q.Cursor != "" {
		from = &cursor{}
		b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		// anyone can write a cursor: every member must be one this service could have made
		if len(q.Cursor) > 256 || err != nil || json.Unmarshal(b, from) != nil || from.Sort != q.Sort ||
			from.Group < 0 || from.Group > 1 || from.Key < -maxKey || from.Key > maxKey || !vrfID.MatchString(from.ID) {
			return nil, invalid("cursor")
		}
	}
	page := &Page{Items: []*OperatorView{}, ProviderMode: "mock"}
	err := s.tx(ctx, o.TenantID, func(tx pgx.Tx) error {
		query, args := listRows, []any{o.TenantID, q.Sort, q.Status, q.Pending, q.Limit + 1}
		order := "ORDER BY grp, k, id"
		if from != nil {
			compare := ">"
			if from.Back {
				compare, order = "<", "ORDER BY grp DESC, k DESC, id DESC"
			}
			query += fmt.Sprintf("WHERE (grp, k, id) %s ($6::int, $7::bigint, $8::text) ", compare)
			args = append(args, from.Group, from.Key, from.ID)
		}
		rows, err := tx.Query(ctx, query+order+" LIMIT $5", args...)
		if err != nil {
			return err
		}
		found, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (c cursor, err error) {
			c.Sort = q.Sort
			err = r.Scan(&c.Group, &c.Key, &c.ID)
			return c, err
		})
		if err != nil {
			return err
		}
		more := len(found) > q.Limit
		if more {
			found = found[:q.Limit]
		}
		back := from != nil && from.Back
		if back {
			slices.Reverse(found)
		}
		page.Items = page.Items[:0]
		for _, row := range found {
			item, err := operatorView(ctx, tx, o, row.ID, false)
			if err != nil {
				return err
			}
			page.Items = append(page.Items, item)
		}
		page.NextCursor, page.PreviousCursor = nil, nil
		if len(found) > 0 {
			if back || more {
				page.NextCursor = found[len(found)-1].String()
			}
			if back && more || !back && from != nil {
				before := found[0]
				before.Back = true
				page.PreviousCursor = before.String()
			}
		}
		return tx.QueryRow(ctx, `SELECT tg.clock(), t.max_pending_reviews, (SELECT count(*) FROM tg.review_cases c
			WHERE c.tenant_id = t.tenant_id AND c.state = 'pending' AND c.expires_at > tg.clock())
			FROM tg.tenants t WHERE t.tenant_id = $1`, o.TenantID).
			Scan(&page.ServerTime, &page.PendingLimit, &page.PendingCount)
	})
	page.ServerTime = page.ServerTime.UTC()
	return page, err
}

var vrfID = regexp.MustCompile(`^vrf_[0-9a-f]{32}$`)

// maxKey bounds a cursor's key, a time in microseconds: far past any date here and well inside the database's.
const maxKey = 1 << 53
