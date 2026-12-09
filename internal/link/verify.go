package link

import (
	"crypto/hmac"
	"encoding/base64"
	"fmt"
	"net/url"
	"strconv"
	"time"
)

// Verifier parses and authenticates incoming tracking links.
// It is safe for concurrent use.
type Verifier struct {
	keys   map[string][]byte
	legacy bool
}

// NewVerifier returns a Verifier for the given key ring. legacy enables
// unsigned v0 links (an open redirect: migration window only).
func NewVerifier(keys map[string][]byte, legacy bool) *Verifier {
	cp := make(map[string][]byte, len(keys))
	for id, k := range keys {
		cp[id] = append([]byte(nil), k...)
	}
	return &Verifier{keys: cp, legacy: legacy}
}

func malformed(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrMalformed, fmt.Sprintf(format, args...))
}

// Parse parses a raw query string (without '?') and verifies it.
func (v *Verifier) Parse(rawQuery string) (Link, error) {
	q, err := url.ParseQuery(rawQuery)
	if err != nil {
		return Link{}, malformed("bad query encoding")
	}
	// Parameter pollution: a second `u` or `a` appended by an attacker must
	// not be silently preferred or ignored by different parsers.
	for k, vals := range q {
		if len(vals) > 1 {
			return Link{}, malformed("duplicate parameter %q", k)
		}
	}

	switch {
	case q.Has("v"):
		if q.Get("v") != "1" {
			return Link{}, fmt.Errorf("%w: %q", ErrUnsupportedVersion, q.Get("v"))
		}
		return v.parseV1(q)
	case q.Has("link"):
		if !v.legacy {
			return Link{}, ErrLegacyDisabled
		}
		return parseV0(q)
	default:
		return Link{}, malformed("no version and no legacy link parameter")
	}
}

func (v *Verifier) parseV1(q url.Values) (Link, error) {
	keyID, a, c, m := q.Get("k"), q.Get("a"), q.Get("c"), q.Get("m")
	ch, t, u, s := q.Get("ch"), q.Get("t"), q.Get("u"), q.Get("s")
	for name, val := range map[string]string{"k": keyID, "a": a, "c": c, "m": m, "ch": ch, "t": t, "u": u, "s": s} {
		if val == "" {
			return Link{}, malformed("missing %q", name)
		}
	}

	// Authenticate first: nothing else from an unsigned link is trusted.
	secret, ok := v.keys[keyID]
	if !ok {
		return Link{}, fmt.Errorf("%w: %q", ErrUnknownKey, keyID)
	}
	if len(s) != sigChars {
		return Link{}, ErrBadSignature
	}
	got, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil || !hmac.Equal(got, mac(secret, canonical(keyID, a, c, m, ch, t, u))) {
		return Link{}, ErrBadSignature
	}

	// Signed by us, but still validated: a transformer bug must not turn
	// into a broken redirect or a poisoned row.
	l := Link{Version: 1, KeyID: keyID}
	if l.AccountID, err = strconv.ParseUint(a, 10, 64); err != nil {
		return Link{}, malformed("bad account id")
	}
	if l.ContactID, err = strconv.ParseUint(c, 10, 64); err != nil {
		return Link{}, malformed("bad contact id")
	}
	if l.MessageID, err = strconv.ParseUint(m, 10, 64); err != nil {
		return Link{}, malformed("bad message id")
	}
	chv, ok := channelByCode[ch]
	if !ok {
		return Link{}, malformed("bad channel")
	}
	l.Channel = chv
	ts, err := strconv.ParseInt(t, 10, 64)
	if err != nil || ts < 0 {
		return Link{}, malformed("bad generated-at time")
	}
	l.GeneratedAt = time.Unix(ts, 0).UTC()
	if l.Target, err = decodeTarget(u, false); err != nil {
		return Link{}, malformed("%v", err)
	}
	if err := ValidateTarget(l.Target); err != nil {
		return Link{}, malformed("%v", err)
	}
	return l, nil
}

func parseV0(q url.Values) (Link, error) {
	var (
		l   = Link{Version: 0}
		err error
	)
	if l.AccountID, err = strconv.ParseUint(q.Get("account"), 10, 64); err != nil {
		return Link{}, malformed("bad account id")
	}
	if l.ContactID, err = strconv.ParseUint(q.Get("contact"), 10, 64); err != nil {
		return Link{}, malformed("bad contact id")
	}
	if l.Target, err = decodeTarget(q.Get("link"), true); err != nil {
		return Link{}, malformed("%v", err)
	}
	if err := ValidateTarget(l.Target); err != nil {
		return Link{}, malformed("%v", err)
	}
	return l, nil
}
