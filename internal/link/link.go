// Package link implements the tracking link contract (docs/contract.md):
// building and signing v1 links, and parsing/verifying incoming links,
// including the legacy unsigned v0 format during the migration window.
//
// This package is the single source of truth for the contract. The link
// transformer can import it directly or port it and check the port against
// testdata/vectors.json.
package link

import (
	"errors"
	"fmt"
	"time"
)

// Errors returned by Verifier.Parse. Callers map them to HTTP responses and
// metric labels; wrapped details are for debug logs only.
var (
	ErrMalformed          = errors.New("malformed link")
	ErrUnsupportedVersion = errors.New("unsupported link version")
	ErrUnknownKey         = errors.New("unknown signing key")
	ErrBadSignature       = errors.New("bad signature")
	ErrLegacyDisabled     = errors.New("legacy links disabled")
)

// Channel is the delivery channel of the message that carried the link.
type Channel string

const (
	ChannelEmail    Channel = "email"
	ChannelSMS      Channel = "sms"
	ChannelPush     Channel = "push"
	ChannelWhatsApp Channel = "whatsapp"
	ChannelOther    Channel = "other"
	ChannelUnknown  Channel = "" // v0 links carry no channel
)

// Short wire codes keep SMS links compact.
var (
	channelByCode = map[string]Channel{
		"e": ChannelEmail, "s": ChannelSMS, "p": ChannelPush, "w": ChannelWhatsApp, "o": ChannelOther,
	}
	codeByChannel = func() map[Channel]string {
		m := make(map[Channel]string, len(channelByCode))
		for code, ch := range channelByCode {
			m[ch] = code
		}
		return m
	}()
)

// Code returns the wire code of the channel ("e", "s", ...).
func (c Channel) Code() (string, error) {
	code, ok := codeByChannel[c]
	if !ok {
		return "", fmt.Errorf("unknown channel %q", string(c))
	}
	return code, nil
}

// ParseChannel accepts a wire code or a full channel name.
func ParseChannel(s string) (Channel, error) {
	if ch, ok := channelByCode[s]; ok {
		return ch, nil
	}
	if _, ok := codeByChannel[Channel(s)]; ok {
		return Channel(s), nil
	}
	return "", fmt.Errorf("unknown channel %q", s)
}

// Link is a parsed and verified tracking link.
type Link struct {
	Version     int    // 0 = legacy unsigned, 1 = signed
	KeyID       string // empty for v0
	AccountID   uint64
	ContactID   uint64
	MessageID   uint64    // 0 for v0
	Channel     Channel   // ChannelUnknown for v0
	GeneratedAt time.Time // zero for v0
	Target      string    // decoded, validated target URL
}
