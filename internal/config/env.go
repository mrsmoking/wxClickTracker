// Package config loads service configuration from environment variables (12-factor).
//
// Every setting has a sane default for local development except secrets, which
// must be provided explicitly. All validation errors are collected and reported
// together so a misconfigured deployment fails fast with one readable message.
package config

import (
	"errors"
	"fmt"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"time"
)

// env reads typed values from the environment and accumulates errors.
type env struct {
	errs []error
}

func (e *env) fail(key string, err error) {
	e.errs = append(e.errs, fmt.Errorf("%s: %w", key, err))
}

func (e *env) err() error { return errors.Join(e.errs...) }

func (e *env) str(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

func (e *env) required(key string) string {
	v := os.Getenv(key)
	if v == "" {
		e.fail(key, errors.New("is required"))
	}
	return v
}

func (e *env) int(key string, def, min int) int {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		e.fail(key, fmt.Errorf("not an integer: %q", raw))
		return def
	}
	if v < min {
		e.fail(key, fmt.Errorf("must be >= %d, got %d", min, v))
	}
	return v
}

func (e *env) bool(key string, def bool) bool {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	v, err := strconv.ParseBool(raw)
	if err != nil {
		e.fail(key, fmt.Errorf("not a boolean: %q", raw))
		return def
	}
	return v
}

func (e *env) duration(key string, def time.Duration) time.Duration {
	raw := e.str(key, "")
	if raw == "" {
		return def
	}
	v, err := time.ParseDuration(raw)
	if err != nil || v <= 0 {
		e.fail(key, fmt.Errorf("not a positive duration: %q", raw))
		return def
	}
	return v
}

// prefixes parses a comma-separated list of CIDRs or single IPs.
func (e *env) prefixes(key, def string) []netip.Prefix {
	raw := e.str(key, def)
	var out []netip.Prefix
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "/") {
			addr, err := netip.ParseAddr(part)
			if err != nil {
				e.fail(key, fmt.Errorf("bad IP %q", part))
				continue
			}
			out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(part)
		if err != nil {
			e.fail(key, fmt.Errorf("bad CIDR %q", part))
			continue
		}
		out = append(out, p.Masked())
	}
	return out
}
