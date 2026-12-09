// Package tracker implements the public HTTP surface of the edge service.
package tracker

import (
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"time"

	"github.com/google/uuid"

	"github.com/mrsmoking/wxClickTracker/internal/clientip"
	"github.com/mrsmoking/wxClickTracker/internal/event"
	"github.com/mrsmoking/wxClickTracker/internal/link"
)

// Emitter accepts click events. Implementations must never block the
// request: the redirect has priority over analytics.
type Emitter interface {
	Emit(event.Click)
}

// Outcome labels one request; used for metrics and debug logs.
type Outcome string

const (
	OutcomeRedirect         Outcome = "redirect"
	OutcomeLegacy           Outcome = "legacy_redirect"
	OutcomeBadSignature     Outcome = "bad_signature"
	OutcomeUnknownKey       Outcome = "unknown_key"
	OutcomeMalformed        Outcome = "malformed"
	OutcomeBadVersion       Outcome = "unsupported_version"
	OutcomeLegacyOff        Outcome = "legacy_disabled"
	OutcomeMethodNotAllowed Outcome = "method_not_allowed"
)

// ClickHandler serves GET/HEAD /click.
type ClickHandler struct {
	Verifier *link.Verifier
	IPs      clientip.Resolver
	Emitter  Emitter
	Log      *slog.Logger

	// Optional hooks; nil means default.
	Now     func() time.Time
	NewID   func() string
	Observe func(Outcome) // metrics hook
}

func (h *ClickHandler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *ClickHandler) newID() string {
	if h.NewID != nil {
		return h.NewID()
	}
	id, err := uuid.NewV7()
	if err != nil {
		return uuid.NewString()
	}
	return id.String()
}

func (h *ClickHandler) observe(o Outcome) {
	if h.Observe != nil {
		h.Observe(o)
	}
}

func (h *ClickHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		h.observe(OutcomeMethodNotAllowed)
		errorPage(w, r, http.StatusMethodNotAllowed)
		return
	}
	received := h.now()

	l, err := h.Verifier.Parse(r.URL.RawQuery)
	if err != nil {
		o := outcomeFor(err)
		h.observe(o)
		// Debug only: invalid links are expected noise (scanners, truncated
		// SMS, attackers) and must not flood logs. Metrics carry the rate.
		h.Log.Debug("rejected link", "outcome", o, "err", err)
		errorPage(w, r, http.StatusBadRequest)
		return
	}

	// Redirect first. Nothing below may fail or block the response.
	hdr := w.Header()
	hdr.Set("Location", l.Target)
	hdr.Set("Cache-Control", "no-store, private")
	hdr.Set("X-Robots-Tag", "noindex, nofollow")
	w.WriteHeader(http.StatusFound)

	if l.Version == 0 {
		h.observe(OutcomeLegacy)
	} else {
		h.observe(OutcomeRedirect)
	}
	h.Emitter.Emit(h.buildEvent(r, l, h.IPs.ClientIP(r), received))
}

func (h *ClickHandler) buildEvent(r *http.Request, l link.Link, ip netip.Addr, received time.Time) event.Click {
	ev := event.Click{
		Schema:          event.SchemaVersion,
		EventID:         h.newID(),
		ReceivedAt:      received.UTC(),
		ContractVersion: l.Version,
		AccountID:       l.AccountID,
		ContactID:       l.ContactID,
		MessageID:       l.MessageID,
		Channel:         string(l.Channel),
		TargetURL:       l.Target,
		Method:          r.Method,
		UserAgent:       event.Clip(r.UserAgent(), event.MaxUserAgent),
		Referer:         event.Clip(r.Referer(), event.MaxReferer),
		AcceptLanguage:  event.Clip(r.Header.Get("Accept-Language"), event.MaxAcceptLanguage),
	}
	if !l.GeneratedAt.IsZero() {
		t := l.GeneratedAt
		ev.LinkGeneratedAt = &t
	}
	if ip.IsValid() {
		ev.IP = ip.String()
	}
	return ev
}

func outcomeFor(err error) Outcome {
	switch {
	case errors.Is(err, link.ErrBadSignature):
		return OutcomeBadSignature
	case errors.Is(err, link.ErrUnknownKey):
		return OutcomeUnknownKey
	case errors.Is(err, link.ErrUnsupportedVersion):
		return OutcomeBadVersion
	case errors.Is(err, link.ErrLegacyDisabled):
		return OutcomeLegacyOff
	default:
		return OutcomeMalformed
	}
}
