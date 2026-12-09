package link

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	// sigBytes is the truncated HMAC-SHA256 length: 128 bits, 22 base64url chars.
	sigBytes = 16
	sigChars = 22
)

// Params are the inputs of a v1 link.
type Params struct {
	AccountID   uint64
	ContactID   uint64
	MessageID   uint64
	Channel     Channel
	GeneratedAt time.Time
	Target      string // plain URL; encoded by Sign
}

// canonical builds the string that is signed: parameter values in a fixed
// order, newline-separated. Values never contain '\n' (digits, [a-z0-9],
// base64url), so the encoding is unambiguous.
func canonical(keyID, a, c, m, ch, t, u string) string {
	var b strings.Builder
	b.Grow(len(keyID) + len(a) + len(c) + len(m) + len(ch) + len(t) + len(u) + 10)
	for i, part := range []string{"v1", keyID, a, c, m, ch, t, u} {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(part)
	}
	return b.String()
}

func mac(secret []byte, msg string) []byte {
	h := hmac.New(sha256.New, secret)
	h.Write([]byte(msg))
	return h.Sum(nil)[:sigBytes]
}

// Sign returns the query parameters of a signed v1 link, in contract order.
func Sign(keyID string, secret []byte, p Params) (string, error) {
	if !keyIDOK(keyID) {
		return "", fmt.Errorf("bad key id %q", keyID)
	}
	if len(secret) == 0 {
		return "", fmt.Errorf("empty secret for key %q", keyID)
	}
	if err := ValidateTarget(p.Target); err != nil {
		return "", err
	}
	ch, err := p.Channel.Code()
	if err != nil {
		return "", err
	}
	if p.GeneratedAt.IsZero() || p.GeneratedAt.Unix() < 0 {
		return "", fmt.Errorf("generated-at time is required")
	}

	a := strconv.FormatUint(p.AccountID, 10)
	c := strconv.FormatUint(p.ContactID, 10)
	m := strconv.FormatUint(p.MessageID, 10)
	t := strconv.FormatInt(p.GeneratedAt.Unix(), 10)
	u := EncodeTarget(p.Target)
	s := base64.RawURLEncoding.EncodeToString(mac(secret, canonical(keyID, a, c, m, ch, t, u)))

	// Built by hand: url.Values.Encode sorts keys, and a stable, readable
	// order is nicer for humans debugging links. No value needs escaping.
	return "v=1&k=" + keyID + "&a=" + a + "&c=" + c + "&m=" + m + "&ch=" + ch +
		"&t=" + t + "&u=" + u + "&s=" + s, nil
}

// BuildURL returns base (e.g. https://tracking.saas-example.com/click) with a
// signed v1 query appended.
func BuildURL(base, keyID string, secret []byte, p Params) (string, error) {
	if _, err := url.Parse(base); err != nil {
		return "", fmt.Errorf("bad base URL: %w", err)
	}
	q, err := Sign(keyID, secret, p)
	if err != nil {
		return "", err
	}
	return base + "?" + q, nil
}

func keyIDOK(id string) bool {
	if len(id) == 0 || len(id) > 8 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
