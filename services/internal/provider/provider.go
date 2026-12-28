// Package provider is the only way the core learns anything from a telecom provider (architecture §6).
package provider

import (
	"context"
	"time"
)

// Target says whom an operation is about. Script is the demo_scenario of a simulated deployment; a real
// adapter ignores it.
type Target struct {
	Tenant, VerificationID, Number, Script string
}

type NetworkOp struct {
	Target
	Authorization string
}

type NetworkResult struct {
	Result      string // confirmed, not_confirmed, not_checked, unavailable
	Reason      string
	Source      string
	Environment string
	ObservedAt  time.Time
}

type SimSwapOp struct {
	Target
	WindowHours int
}

type SimSwapResult struct {
	State       string // detected, not_detected, unavailable
	Reason      string
	Source      string
	Environment string
	ObservedAt  time.Time
	SwappedAt   *time.Time // newest swap date, when the provider knows it
}

type SendOp struct {
	Target
	OperationID, Channel, Code, Locale string
	Attempt                            int // which call of the operation this is, from 1
}

type SendOutcome string

const (
	Accepted  SendOutcome = "accepted"
	Rejected  SendOutcome = "rejected"
	NotSent   SendOutcome = "not_sent" // certainly not accepted: failover is allowed
	Ambiguous SendOutcome = "ambiguous"
)

type Named interface {
	ID() string
	Environment() string
}

type NetworkVerifier interface {
	Named
	VerifyNumber(context.Context, NetworkOp) NetworkResult
}

type SimSwapChecker interface {
	Named
	CheckSimSwap(context.Context, SimSwapOp) SimSwapResult
}

type CodeSender interface {
	Named
	Send(context.Context, SendOp) SendOutcome
}
