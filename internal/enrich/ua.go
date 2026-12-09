package enrich

import (
	"strings"
	"sync"

	"github.com/ua-parser/uap-go/uaparser"
)

// UA is the coarse breakdown of a User-Agent used by marketing reports.
//
// OS and browser come from github.com/ua-parser/uap-go, the Go port of
// uap-core: the shared regex database also used by Elasticsearch, Logstash and
// Snowplow. It recognises what matters most for email and SMS clicks: in-app
// browsers (Facebook, Instagram, Google app) and the WebViews of mail apps.
// Bumping the module version is how the rules get updated.
//
// Names are uap-core families, stored as is ("Mobile Safari", "Chrome Mobile",
// "Mac OS X"). Grouping them into coarser buckets belongs in report queries,
// so a regrouping never requires rewriting stored data.
//
// uap-core has no device category (only brand/model), so Device comes from a
// few well-known tokens below. Bots are classified separately by ClassifyBot;
// Enricher.Row sets Device to "bot" for them.
type UA struct {
	Device  string // desktop | mobile | tablet | unknown (Row sets "bot")
	OS      string
	Browser string
}

const (
	DeviceDesktop = "desktop"
	DeviceMobile  = "mobile"
	DeviceTablet  = "tablet"
	DeviceBot     = "bot"
	DeviceUnknown = "unknown"

	// familyOther is what uap-core reports for anything it does not recognise.
	familyOther = "Other"

	// uaCacheSize bounds the parser's ARC caches. Click traffic repeats the
	// same User-Agents heavily, and an uncached lookup runs hundreds of
	// regexes (~0.5 ms), so a warm cache is what keeps parsing cheap.
	uaCacheSize = 10_000
)

// uap compiles the regex database once, on first use (~1k patterns).
var uap = sync.OnceValue(func() *uaparser.Parser {
	p, err := uaparser.New(uaparser.WithCacheSize(uaCacheSize))
	if err != nil {
		// The definitions are embedded in the module: an error is a build problem.
		panic("enrich: init uap-go: " + err.Error())
	}
	return p
})

// Prepare compiles the User-Agent rules now (~30 ms) instead of on the first
// event, so the first batch isn't delayed. Optional and idempotent.
func Prepare() { uap() }

// ParseUA classifies a User-Agent string. Safe for concurrent use.
func ParseUA(ua string) UA {
	if strings.TrimSpace(ua) == "" {
		return UA{Device: DeviceUnknown, OS: familyOther, Browser: familyOther}
	}
	p := uap()
	// ParseUserAgent and ParseOs directly: Parser.Parse spawns three goroutines
	// per call and also runs device regexes we don't use.
	out := UA{
		OS:      family(p.ParseOs(ua).Family),
		Browser: family(p.ParseUserAgent(ua).Family),
		Device:  deviceType(strings.ToLower(ua)),
	}
	return out
}

func family(f string) string {
	if f == "" {
		return familyOther
	}
	return f
}

// deviceType maps well-known User-Agent tokens to a device category.
// Order matters: tablets first (iPad and Android tablets also say "mobile" or
// "linux"), then phones, then desktop platforms.
//
// Known limit: iPadOS 13+ Safari sends a desktop macOS User-Agent and is
// counted as desktop. No server-side signal can tell them apart.
func deviceType(l string) string {
	switch {
	case strings.Contains(l, "ipad") || strings.Contains(l, "tablet") ||
		// Google's guidance: Android without "Mobile" is a tablet.
		(strings.Contains(l, "android") && !strings.Contains(l, "mobile")):
		return DeviceTablet
	case strings.Contains(l, "mobi") || strings.Contains(l, "iphone") || strings.Contains(l, "ipod") ||
		strings.Contains(l, "windows phone"):
		return DeviceMobile
	case strings.Contains(l, "windows nt") || strings.Contains(l, "macintosh") ||
		strings.Contains(l, "cros") || strings.Contains(l, "x11"):
		return DeviceDesktop
	default:
		return DeviceUnknown
	}
}
