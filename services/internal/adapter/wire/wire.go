// Package wire is the protocol between the core and an adapter process: JSON over mutual TLS on loopback.
package wire

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"
)

// Protocol is the version every message carries.
const Protocol = 1

// MaxBody is the most either side reads of a message.
const MaxBody = 64 << 10

const (
	PathDescriptor = "/v1/descriptor"
	PathSend       = "/v1/send"
	PathSimSwap    = "/v1/sim-swap"
	PathNumber     = "/v1/number"
)

const (
	CapSMS     = "code_delivery:sms"
	CapVoice   = "code_delivery:voice"
	CapSimSwap = "sim_swap"
	CapNetwork = "network_verification"
)

// Reasons an adapter gives for a call it did not make.
const (
	ReasonBusy        = "busy"        // every slot is taken
	ReasonDeadline    = "deadline"    // the time had passed
	ReasonUnsupported = "unsupported" // the capability is not declared
)

type Descriptor struct {
	Protocol      int      `json:"protocol"`
	ID            string   `json:"id"`
	Environment   string   `json:"environment"`
	Capabilities  []string `json:"capabilities"`
	Countries     []string `json:"countries"` // "*": every country
	MaxDeadlineMS int      `json:"max_deadline_ms"`
	Idempotency   bool     `json:"idempotency"`
}

type Send struct {
	Protocol       int       `json:"protocol"`
	OperationID    string    `json:"operation_id"`
	Attempt        int       `json:"attempt"`
	Tenant         string    `json:"tenant"`
	VerificationID string    `json:"verification_id"`
	Channel        string    `json:"channel"`
	Number         string    `json:"number"`
	Code           string    `json:"code"`
	Locale         string    `json:"locale"`
	Script         string    `json:"script,omitempty"`
	Deadline       time.Time `json:"deadline"`
}

type SendReply struct {
	Protocol    int    `json:"protocol"`
	OperationID string `json:"operation_id"`
	Outcome     string `json:"outcome"`
	Reason      string `json:"reason,omitempty"`
}

type SimSwap struct {
	Protocol    int       `json:"protocol"`
	OperationID string    `json:"operation_id"`
	Number      string    `json:"number"`
	WindowHours int       `json:"window_hours"`
	Script      string    `json:"script,omitempty"`
	Deadline    time.Time `json:"deadline"`
}

type Number struct {
	Protocol      int       `json:"protocol"`
	OperationID   string    `json:"operation_id"`
	Number        string    `json:"number"`
	Authorization string    `json:"authorization,omitempty"`
	Script        string    `json:"script,omitempty"`
	Deadline      time.Time `json:"deadline"`
}

// Observation answers SimSwap and Number.
type Observation struct {
	Protocol    int        `json:"protocol"`
	OperationID string     `json:"operation_id"`
	State       string     `json:"state"`
	Reason      string     `json:"reason,omitempty"`
	ObservedAt  *time.Time `json:"observed_at,omitempty"`
	SwappedAt   *time.Time `json:"swapped_at,omitempty"`
}

var (
	ErrTooLarge = errors.New("message too large")
	ErrBad      = errors.New("bad message")
)

// Decode reads one message strictly: at most MaxBody bytes, one JSON value, no unknown member and no member
// twice. Every member name of the protocol is lower case, so a name in another case is an unknown one.
func Decode(r io.Reader, into any) error {
	raw, err := io.ReadAll(io.LimitReader(r, MaxBody+1))
	if err != nil {
		return err
	}
	if len(raw) > MaxBody {
		return ErrTooLarge
	}
	if err := names(json.NewDecoder(bytes.NewReader(raw))); err != nil {
		return ErrBad
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(into); err != nil {
		return ErrBad
	}
	if _, err := d.Token(); !errors.Is(err, io.EOF) {
		return ErrBad
	}
	return nil
}

// names walks one value and refuses a repeated member or a name with a letter that is not lower case.
func names(d *json.Decoder) error {
	t, err := d.Token()
	if err != nil {
		return err
	}
	switch t {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			k, err := d.Token()
			if err != nil {
				return err
			}
			name, _ := k.(string)
			if seen[name] || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789_") != "" {
				return ErrBad
			}
			seen[name] = true
			if err := names(d); err != nil {
				return err
			}
		}
	case json.Delim('['):
		for d.More() {
			if err := names(d); err != nil {
				return err
			}
		}
	default:
		return nil
	}
	_, err = d.Token() // the closing delimiter
	return err
}
