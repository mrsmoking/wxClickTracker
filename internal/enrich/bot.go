package enrich

import (
	"strings"

	agents "github.com/monperrus/crawler-user-agents"
)

// Bot reasons stored in clicks.bot_reason. Empty means "looks human".
const (
	BotNone        = ""
	BotHead        = "head"         // HEAD request: link checkers, gateways
	BotEmptyUA     = "ua_empty"     // real browsers always send a UA
	BotScanner     = "ua_scanner"   // email security gateways
	BotLinkPreview = "link_preview" // messenger/social unfurlers (WhatsApp, Slack, ...)
	BotUA          = "ua_bot"       // known crawlers, HTTP libraries, headless browsers
	BotTooFast     = "too_fast"     // clicked within seconds of link generation
)

// TooFastSeconds: a human cannot open a message and click within this many
// seconds of the link being generated. Security gateways scan on delivery.
//
// Limitation: `t` is link-generation time, not delivery time. For large
// campaigns delivery lags generation, so this rule misses some scanners
// (false negatives) but does not flag humans. A delivery timestamp from the
// sending pipeline would sharpen it (see README: two more weeks).
const TooFastSeconds = 5

// Generic crawler detection uses github.com/monperrus/crawler-user-agents:
// the most widely used open crawler pattern list (~1.5k patterns, updated
// continuously, ports for Go/JS/Python/PHP). Bumping the module version is
// how the bot rules get updated.
//
// Two small domain-specific lists complement it:
//   - email security gateways, which the library does not cover but which are
//     the main source of fake clicks in email marketing;
//   - link-preview fetchers, which the library does flag as crawlers; we check
//     them first only to report them as a separate category.
var (
	scannerTokens = []string{
		"barracuda", "mimecast", "proofpoint", "ironport", "fortiguard", "sophos",
		"trendmicro", "symantec", "messagelabs", "zscaler", "forcepoint", "safelinks",
		"bitdefender", "kaspersky", "cloudmark", "appriver", "agari",
	}
	previewTokens = []string{
		"whatsapp", "telegrambot", "slackbot", "slack-imgproxy", "discordbot", "skypeuripreview",
		"facebookexternalhit", "facebookcatalog", "twitterbot", "linkedinbot", "pinterest",
		"viber", "snapchat", "redditbot", "embedly", "iframely", "vkshare", "googleimageproxy",
	}
)

// botUA returns a bot reason for a User-Agent, or BotNone.
func botUA(ua string) string {
	lower := strings.ToLower(ua)
	for _, t := range scannerTokens {
		if strings.Contains(lower, t) {
			return BotScanner
		}
	}
	for _, t := range previewTokens {
		if strings.Contains(lower, t) {
			return BotLinkPreview
		}
	}
	if agents.IsCrawler(ua) {
		return BotUA
	}
	return BotNone
}

// ClassifyBot applies the v1 heuristics in order of confidence. secondsToClick
// is negative when unknown (legacy links).
func ClassifyBot(method, userAgent string, secondsToClick int64) string {
	if method == "HEAD" {
		return BotHead
	}
	if strings.TrimSpace(userAgent) == "" {
		return BotEmptyUA
	}
	if r := botUA(userAgent); r != BotNone {
		return r
	}
	if secondsToClick >= 0 && secondsToClick < TooFastSeconds {
		return BotTooFast
	}
	return BotNone
}
