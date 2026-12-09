// Package event defines the click event exchanged between the tracker and the
// ingester over RabbitMQ (docs/data-model.md §1).
//
// The tracker emits raw request facts only; everything derivable (device,
// geo, bot flags, truncated IP) is computed by the ingester, keeping the
// redirect path cheap and allowing re-enrichment later.
package event

import "time"

// SchemaVersion is bumped on incompatible payload changes; the ingester
// routes unknown versions to the DLQ instead of guessing.
const SchemaVersion = 1

// Field length caps. Headers are attacker-controlled; caps keep queue
// messages and ClickHouse rows bounded.
const (
	MaxUserAgent      = 512
	MaxReferer        = 1024
	MaxAcceptLanguage = 128
)

// Click is one request to /click that passed link verification.
type Click struct {
	Schema          int        `json:"schema"`
	EventID         string     `json:"event_id"` // UUIDv7, idempotency key
	ReceivedAt      time.Time  `json:"received_at"`
	ContractVersion int        `json:"contract_version"`
	AccountID       uint64     `json:"account_id"`
	ContactID       uint64     `json:"contact_id"`
	MessageID       uint64     `json:"message_id"`
	Channel         string     `json:"channel"`
	LinkGeneratedAt *time.Time `json:"link_generated_at,omitempty"`
	TargetURL       string     `json:"target_url"`
	Method          string     `json:"method"`
	IP              string     `json:"ip"` // full IP: queue only, truncated before storage
	UserAgent       string     `json:"user_agent"`
	Referer         string     `json:"referer"`
	AcceptLanguage  string     `json:"accept_language"`
}

// Clip truncates s to at most n bytes without splitting a UTF-8 sequence.
func Clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 { // continuation byte
		n--
	}
	return s[:n]
}
