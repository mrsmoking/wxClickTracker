package link

import (
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"strings"
)

// MaxTargetLen bounds the decoded target URL. Real product links are far
// shorter; the limit keeps queue payloads and stored rows bounded.
const MaxTargetLen = 4096

// ValidateTarget checks that s is an absolute http(s) URL safe to put into a
// Location header. The signature already proves we issued the link; this is
// defence in depth against a buggy transformer and against legacy links.
func ValidateTarget(s string) error {
	if s == "" {
		return errors.New("empty target")
	}
	if len(s) > MaxTargetLen {
		return fmt.Errorf("target longer than %d bytes", MaxTargetLen)
	}
	for i := 0; i < len(s); i++ {
		// Control characters and spaces enable header injection and
		// browser-specific URL parsing quirks.
		if c := s[i]; c <= 0x20 || c == 0x7f {
			return errors.New("target contains whitespace or control characters")
		}
	}
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("target is not a URL: %w", err)
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https":
	default:
		return fmt.Errorf("target scheme %q not allowed", u.Scheme)
	}
	if u.Opaque != "" || u.Host == "" || u.Hostname() == "" {
		return errors.New("target must be an absolute URL with a host")
	}
	if u.User != nil {
		// https://trusted.com@evil.example/ is a classic phishing disguise.
		return errors.New("target must not contain userinfo")
	}
	return nil
}

// EncodeTarget encodes a target URL for the `u` parameter (base64url, no padding).
func EncodeTarget(target string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(target))
}

// decodeTarget decodes base64url without padding (v1). With lenient set it
// also accepts standard base64 and padding, as produced by v0 links, where a
// literal '+' may have been turned into a space by form decoding.
func decodeTarget(enc string, lenient bool) (string, error) {
	if !lenient {
		b, err := base64.RawURLEncoding.DecodeString(enc)
		if err != nil {
			return "", errors.New("target is not base64url")
		}
		return string(b), nil
	}
	enc = strings.TrimRight(strings.ReplaceAll(enc, " ", "+"), "=")
	if b, err := base64.RawStdEncoding.DecodeString(enc); err == nil {
		return string(b), nil
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", errors.New("target is not base64")
	}
	return string(b), nil
}
