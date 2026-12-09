// Command linkgen builds signed v1 tracking links. It is a dev/demo tool and
// a reference for the link transformer; production links are built by the
// transformer service itself.
//
//	go run ./cmd/linkgen -url https://some-business.com/my-awesome-product -a 1042 -c 99812331 -m 5510023
//
// The key comes from -key or from TRACKER_HMAC_KEYS (first entry, or -kid).
package main

import (
	"flag"
	"fmt"
	"os"
	"sort"
	"time"

	"github.com/mrsmoking/wxClickTracker/internal/config"
	"github.com/mrsmoking/wxClickTracker/internal/link"
)

func main() {
	var (
		base    = flag.String("base", "http://localhost:8080/click", "tracker base URL")
		target  = flag.String("url", "", "target URL (required)")
		account = flag.Uint64("a", 1, "account id")
		contact = flag.Uint64("c", 1, "contact id")
		message = flag.Uint64("m", 1, "message id")
		channel = flag.String("ch", "email", "channel: email|sms|push|whatsapp|other (or e/s/p/w/o)")
		keys    = flag.String("key", os.Getenv("TRACKER_HMAC_KEYS"), "key ring id:base64secret[,...]; default $TRACKER_HMAC_KEYS")
		kid     = flag.String("kid", "", "key id to sign with (default: first id alphabetically)")
		at      = flag.Int64("t", 0, "generated-at unix time (default: now)")
	)
	flag.Parse()

	if err := run(*base, *target, *account, *contact, *message, *channel, *keys, *kid, *at); err != nil {
		fmt.Fprintln(os.Stderr, "linkgen:", err)
		flag.Usage()
		os.Exit(2)
	}
}

func run(base, target string, a, c, m uint64, chName, keys, kid string, at int64) error {
	if target == "" {
		return fmt.Errorf("-url is required")
	}
	ring, err := config.ParseHMACKeys(keys)
	if err != nil {
		return fmt.Errorf("keys: %w", err)
	}
	if kid == "" {
		ids := make([]string, 0, len(ring))
		for id := range ring {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		kid = ids[0]
	}
	secret, ok := ring[kid]
	if !ok {
		return fmt.Errorf("key id %q not in key ring", kid)
	}
	ch, err := link.ParseChannel(chName)
	if err != nil {
		return err
	}
	gen := time.Now()
	if at > 0 {
		gen = time.Unix(at, 0)
	}
	u, err := link.BuildURL(base, kid, secret, link.Params{
		AccountID: a, ContactID: c, MessageID: m, Channel: ch, GeneratedAt: gen, Target: target,
	})
	if err != nil {
		return err
	}
	fmt.Println(u)
	return nil
}
