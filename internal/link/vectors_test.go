package link

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"
)

// Test vectors let the link transformer (possibly another language) verify
// its implementation against ours: same inputs → same canonical string,
// signature and URL. Regenerate with: go test ./internal/link -run TestVectors -update
var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

type vector struct {
	Name        string `json:"name"`
	KeyID       string `json:"key_id"`
	KeyBase64   string `json:"key_base64"`
	AccountID   uint64 `json:"account_id"`
	ContactID   uint64 `json:"contact_id"`
	MessageID   uint64 `json:"message_id"`
	Channel     string `json:"channel"`
	GeneratedAt int64  `json:"generated_at_unix"`
	Target      string `json:"target"`

	Canonical string `json:"expected_canonical"`
	Signature string `json:"expected_signature"`
	Query     string `json:"expected_query"`
}

type vectorFile struct {
	Comment string   `json:"comment"`
	Vectors []vector `json:"vectors"`
}

func vectorInputs() []vector {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef0123456789abcdef"))
	return []vector{
		{Name: "basic email", KeyID: "k1", KeyBase64: key, AccountID: 1042, ContactID: 99812331, MessageID: 5510023,
			Channel: "email", GeneratedAt: 1796637600, Target: "https://some-business.com/my-awesome-product"},
		{Name: "sms with query and fragment", KeyID: "k1", KeyBase64: key, AccountID: 1, ContactID: 2, MessageID: 3,
			Channel: "sms", GeneratedAt: 1796637600, Target: "https://some-business.com/p?utm_source=sms&q=a%20b#x"},
		{Name: "non-ascii path, max ids", KeyID: "k2", KeyBase64: key, AccountID: 18446744073709551615,
			ContactID: 18446744073709551615, MessageID: 0, Channel: "whatsapp", GeneratedAt: 0,
			Target: "https://some-business.com/товар?x=ü"},
	}
}

func TestVectors(t *testing.T) {
	path := filepath.Join("testdata", "vectors.json")

	if *update {
		out := vectorFile{
			Comment: "Link contract v1 test vectors. See docs/contract.md. The key is a TEST key.",
		}
		for _, v := range vectorInputs() {
			ch := Channel(v.Channel)
			code, err := ch.Code()
			if err != nil {
				t.Fatal(err)
			}
			v.Canonical = canonical(v.KeyID, u64(v.AccountID), u64(v.ContactID), u64(v.MessageID), code,
				i64(v.GeneratedAt), EncodeTarget(v.Target))
			v.Query, err = Sign(v.KeyID, mustB64(t, v.KeyBase64), paramsOf(v))
			if err != nil {
				t.Fatal(err)
			}
			v.Signature = v.Query[len(v.Query)-sigChars:]
			out.Vectors = append(out.Vectors, v)
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false) // keep '&' readable for other-language implementers
		enc.SetIndent("", "  ")
		if err := enc.Encode(out); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to generate)", err)
	}
	var f vectorFile
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			key := mustB64(t, v.KeyBase64)
			code, err := Channel(v.Channel).Code()
			if err != nil {
				t.Fatal(err)
			}
			if c := canonical(v.KeyID, u64(v.AccountID), u64(v.ContactID), u64(v.MessageID), code,
				i64(v.GeneratedAt), EncodeTarget(v.Target)); c != v.Canonical {
				t.Fatalf("canonical mismatch\n got  %q\n want %q", c, v.Canonical)
			}
			q, err := Sign(v.KeyID, key, paramsOf(v))
			if err != nil {
				t.Fatal(err)
			}
			if q != v.Query {
				t.Fatalf("query mismatch\n got  %s\n want %s", q, v.Query)
			}
			l, err := NewVerifier(map[string][]byte{v.KeyID: key}, false).Parse(v.Query)
			if err != nil {
				t.Fatal(err)
			}
			if l.Target != v.Target || l.AccountID != v.AccountID || string(l.Channel) != v.Channel {
				t.Fatalf("parsed %+v", l)
			}
		})
	}
}

func paramsOf(v vector) Params {
	return Params{
		AccountID: v.AccountID, ContactID: v.ContactID, MessageID: v.MessageID,
		Channel: Channel(v.Channel), GeneratedAt: time.Unix(v.GeneratedAt, 0), Target: v.Target,
	}
}

func mustB64(t *testing.T, s string) []byte {
	t.Helper()
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func u64(v uint64) string { return strconv.FormatUint(v, 10) }
func i64(v int64) string  { return strconv.FormatInt(v, 10) }
