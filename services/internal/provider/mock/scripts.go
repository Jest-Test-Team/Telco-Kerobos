// Package mock is the simulated telecom world: a fake mobile operator, the CAMARA adapter in front of it and
// fake message providers. It keeps its own state and is reached only through the provider interfaces.
package mock

// Authorization is the only network_authorization value v1 accepts.
const Authorization = "mock-network-authorization"

// Phase of every demo_scenario in the contract that this build cannot yet honour.
var Later = map[string]string{
	"rate_limited":          "phase 2 (rate limits)",
	"code_cooldown":         "phase 2 (cooldowns)",
	"review_queue_full":     "phase 3 (review queue)",
	"check_outcome_unknown": "a later phase (provider-checked codes)",
}

var Known = map[string]bool{
	"network_confirms": true, "network_not_confirmed": true, "network_unavailable": true,
	"unsupported_connection": true, "code_expires_quickly": true, "verification_expires_quickly": true,
	"sms_unavailable": true, "voice_unavailable": true, "send_ambiguous": true, "sim_swap_detected": true,
	"sim_swap_insufficient_history": true, "sim_swap_unavailable": true, "manual_review": true,
	"review_missing_signals": true, "denied": true, "review_expires_quickly": true,
}
