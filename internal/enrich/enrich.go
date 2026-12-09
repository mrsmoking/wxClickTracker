// Package enrich turns a raw click event into a ClickHouse row: device/OS/
// browser from the User-Agent, bot classification, geo, target URL parts,
// time-to-click and an anonymised IP.
//
// Enrichment lives in the ingester, not the tracker, so that the redirect
// path stays trivial and rules can change (and be re-run) independently.
package enrich

import (
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/clientip"
	"github.com/mrsmoking/wxClickTracker/internal/event"
)

// GeoResolver maps an IP to an ISO-3166 alpha-2 country code ("" if unknown).
// It receives the full IP; only the truncated one is stored.
type GeoResolver interface {
	Country(netip.Addr) string
}

// NoGeo is the MVP stub. Production: MaxMind GeoLite2/GeoIP2 country DB
// (github.com/oschwald/geoip2-golang), reloaded on file change.
type NoGeo struct{}

func (NoGeo) Country(netip.Addr) string { return "" }

// Row is one row of clicks (deploy/clickhouse/migrations/000001_init.up.sql).
type Row struct {
	EventID         string
	ReceivedAt      time.Time
	ContractVersion uint8
	AccountID       uint64
	ContactID       uint64
	MessageID       uint64
	Channel         string
	LinkGeneratedAt *time.Time
	SecondsToClick  *uint32 // used for bot rules; not inserted (ALIAS column in ClickHouse)
	TargetURL       string
	TargetHost      string
	TargetPath      string
	Method          string
	IPTrunc         netip.Addr // invalid → stored as ::
	Country         string
	UserAgent       string
	DeviceType      string
	OS              string
	Browser         string
	Referer         string
	AcceptLanguage  string
	IsBot           uint8
	BotReason       string
}

// Enricher builds rows. It is safe for concurrent use if Geo is.
type Enricher struct {
	Geo GeoResolver
}

// Row enriches one event.
func (e Enricher) Row(ev event.Click) Row {
	r := Row{
		EventID:         ev.EventID,
		ReceivedAt:      ev.ReceivedAt.UTC(),
		ContractVersion: uint8(ev.ContractVersion), // #nosec G115 -- 0 or 1
		AccountID:       ev.AccountID,
		ContactID:       ev.ContactID,
		MessageID:       ev.MessageID,
		Channel:         ev.Channel,
		TargetURL:       ev.TargetURL,
		Method:          ev.Method,
		UserAgent:       ev.UserAgent,
		Referer:         ev.Referer,
		AcceptLanguage:  primaryLanguage(ev.AcceptLanguage),
	}

	secs := int64(-1)
	if ev.LinkGeneratedAt != nil {
		t := ev.LinkGeneratedAt.UTC()
		r.LinkGeneratedAt = &t
		// Clock skew between hosts can make this slightly negative: clamp.
		secs = max(int64(ev.ReceivedAt.Sub(t)/time.Second), 0)
		s := uint32(min(secs, int64(^uint32(0)))) // #nosec G115 -- clamped
		r.SecondsToClick = &s
	}

	if u, err := url.Parse(ev.TargetURL); err == nil {
		r.TargetHost = strings.ToLower(u.Hostname())
		r.TargetPath = u.EscapedPath()
		if r.TargetPath == "" {
			r.TargetPath = "/"
		}
	}

	if ip, err := netip.ParseAddr(ev.IP); err == nil {
		ip = ip.Unmap()
		if e.Geo != nil {
			r.Country = e.Geo.Country(ip)
		}
		r.IPTrunc = clientip.Truncate(ip)
	}

	ua := ParseUA(ev.UserAgent)
	r.DeviceType, r.OS, r.Browser = ua.Device, ua.OS, ua.Browser
	r.BotReason = ClassifyBot(ev.Method, ev.UserAgent, secs)
	if r.BotReason != BotNone {
		r.IsBot = 1
		r.DeviceType = DeviceBot
	}
	return r
}

// primaryLanguage keeps the first language tag ("en-US,en;q=0.9" → "en-US"):
// enough for reports, and a LowCardinality column stays low-cardinality.
func primaryLanguage(h string) string {
	first, _, _ := strings.Cut(h, ",")
	first, _, _ = strings.Cut(first, ";")
	first = strings.TrimSpace(first)
	if len(first) > 35 || first == "*" {
		return ""
	}
	return first
}
