package config

import (
	"encoding/base64"
	"strings"
	"testing"
	"time"
)

var testSecret = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))

func TestParseHMACKeys(t *testing.T) {
	urlSafe := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("\xfb", 32)))
	tests := []struct {
		name    string
		raw     string
		wantIDs []string
		wantErr string
	}{
		{name: "single", raw: "k1:" + testSecret, wantIDs: []string{"k1"}},
		{name: "two with spaces", raw: " k1:" + testSecret + " , k2:" + urlSafe, wantIDs: []string{"k1", "k2"}},
		{name: "empty", raw: "", wantErr: "no keys"},
		{name: "no colon", raw: "k1" + testSecret, wantErr: "want id:base64secret"},
		{name: "bad id", raw: "K_1:" + testSecret, wantErr: "must match"},
		{name: "duplicate", raw: "k1:" + testSecret + ",k1:" + testSecret, wantErr: "duplicate"},
		{name: "short", raw: "k1:" + base64.StdEncoding.EncodeToString([]byte("short")), wantErr: ">= 32 bytes"},
		{name: "not base64", raw: "k1:!!!", wantErr: "not valid base64"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keys, err := ParseHMACKeys(tt.raw)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("err = %v, want containing %q", err, tt.wantErr)
				}
				if strings.Contains(err.Error(), testSecret) {
					t.Fatalf("error leaks secret: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			for _, id := range tt.wantIDs {
				if len(keys[id]) < MinKeyBytes {
					t.Errorf("key %q missing or short", id)
				}
			}
			if len(keys) != len(tt.wantIDs) {
				t.Errorf("got %d keys, want %d", len(keys), len(tt.wantIDs))
			}
		})
	}
}

func TestLoadTrackerDefaults(t *testing.T) {
	t.Setenv("TRACKER_HMAC_KEYS", "k1:"+testSecret)
	c, err := LoadTracker()
	if err != nil {
		t.Fatal(err)
	}
	if c.HTTPAddr != ":8080" || c.ShutdownTimeout != 15*time.Second || c.LegacyEnabled {
		t.Errorf("unexpected defaults: %+v", c)
	}
	if len(c.TrustedProxies) == 0 {
		t.Error("expected default trusted proxies")
	}
}

func TestLoadTrackerCollectsAllErrors(t *testing.T) {
	t.Setenv("TRACKER_HMAC_KEYS", "")
	t.Setenv("TRACKER_BUFFER_SIZE", "abc")
	t.Setenv("TRACKER_SHUTDOWN_TIMEOUT", "-1s")
	t.Setenv("TRACKER_TRUSTED_PROXIES", "10.0.0.0/33")
	t.Setenv("LOG_LEVEL", "loud")
	_, err := LoadTracker()
	if err == nil {
		t.Fatal("expected error")
	}
	for _, key := range []string{"TRACKER_HMAC_KEYS", "TRACKER_BUFFER_SIZE", "TRACKER_SHUTDOWN_TIMEOUT", "TRACKER_TRUSTED_PROXIES", "LOG_LEVEL"} {
		if !strings.Contains(err.Error(), key) {
			t.Errorf("error does not mention %s: %v", key, err)
		}
	}
}

func TestLoadIngesterDefaults(t *testing.T) {
	c, err := LoadIngester()
	if err != nil {
		t.Fatal(err)
	}
	if c.BatchSize != 5000 || c.FlushInterval != time.Second {
		t.Errorf("unexpected defaults: %+v", c)
	}
}
