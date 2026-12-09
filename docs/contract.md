# Link Contract: Proposed Changes

## 1. Current contract (v0)

```
https://tracking.saas-example.com/click?account={accountId}&contact={contactId}&link={base64encodedTargetLink}
```

### Problems

| # | Problem | Impact |
|---|---|---|
| 1 | **No integrity protection.** Anyone can build `…/click?link=base64(https://evil.example)`. | **Open redirect** on our domain: phishing that looks like a legit customer link, and our tracking domain gets blocklisted (Google Safe Browsing, Spamhaus). This hurts deliverability for **all** customers. |
| 2 | `account` and `contact` can be changed freely. | Click fraud and inflated stats; attributing clicks to someone else's account; enumerating contact ids. |
| 3 | Standard base64 (`+`, `/`, `=`) in a query string. | `+` is decoded as a space by many parsers and `=`/`/` get escaped inconsistently, so a share of links break on decode. |
| 4 | No message or campaign id. | You can't answer "which message/campaign was clicked", only "someone from account X clicked URL Y". This is the main analytics question. |
| 5 | No channel. | No breakdown of email vs SMS performance. |
| 6 | No send/generation time. | No time-to-click metric; we can't detect security scanners that "click" seconds after delivery. |
| 7 | No version. | Any future change becomes a breaking change. |
| 8 | Long URLs. | SMS: more segments, so higher cost per message; some carriers filter long or unknown links. |

## 2. Proposed contract (v1)

```
https://tracking.saas-example.com/click?v=1&k={keyId}&a={accountId}&c={contactId}&m={messageId}&ch={channel}&t={generatedAt}&u={base64urlTarget}&s={signature}
```

| Param | Type | Required | Description |
|---|---|---|---|
| `v` | int | yes | Contract version. `1`. |
| `k` | string `[a-z0-9]{1,8}` | yes | Id of the HMAC key used. Allows key rotation without invalidating links already sent. |
| `a` | uint64 | yes | Account id. |
| `c` | uint64 | yes | Contact id. |
| `m` | uint64 | yes | Message id (a single send to a single contact, or the campaign-level message; see the open question below). |
| `ch` | enum | yes | Channel: `e` email, `s` sms, `p` push, `w` whatsapp, `o` other. Short on purpose (SMS length). |
| `t` | uint64 | yes | Unix time (seconds) when the link was generated, about the same as send time. |
| `u` | string | yes | Target URL, **base64url without padding** (RFC 4648 §5). |
| `s` | string | yes | Signature, see below. |

Short names keep the URL compact. The example below is ~230 chars, comparable to v0 with a long target.

```
https://tracking.saas-example.com/click?v=1&k=k1&a=1042&c=99812331&m=5510023&ch=e&t=1796637600&u=aHR0cHM6Ly9zb21lLWJ1c2luZXNzLmNvbS9teS1hd2Vzb21lLXByb2R1Y3Q&s=Yl3n2b8sV0p4Qx1mZk7r9A
```

### 2.1 Signature

```
canonical = "v1\n" + k + "\n" + a + "\n" + c + "\n" + m + "\n" + ch + "\n" + t + "\n" + u
s         = base64url_nopad( HMAC-SHA256(secret[k], canonical)[0:16] )   // 128 bits → 22 chars
```

- Signed over **parameter values in a fixed order**, not over the raw query string, so proxies that reorder or re-encode parameters don't break validation.
- `u` is signed **in its encoded form**. Both sides compare byte-for-byte without normalizing the URL.
- 128-bit truncated HMAC-SHA256: forgery requires ~2^128 attempts. The full 256 bits would add 21 chars to every link for no practical gain.
- Comparison in constant time (`hmac.Equal`).
- Keys: `k → secret` map from the shared secret store. Rotation: add `k2`, switch the transformer to it, keep `k1` for verification for as long as old messages can still be clicked (≥ 12 months), then remove it.

### 2.2 Tracker behavior

| Case | Response | Event |
|---|---|---|
| Valid v1 | `302 → target` | recorded |
| Bad or missing signature, unknown `k` | `400` neutral page, **no redirect** | not recorded, `bad_sig` metric |
| Malformed params, non-http(s) target | `400` | not recorded, `malformed` metric |
| `HEAD` request | `302 → target` | recorded with `is_bot=1, bot_reason=head` |
| v0 (legacy) link | `302` **only if** `TRACKER_LEGACY_ENABLED=true` | recorded with `contract_version=0` |

**Migration:** messages already sent with v0 links stay clickable. Legacy mode stays on during a migration window (defined by product, for example 30–90 days). Its usage is visible in the `legacy` metric. After the window, it is turned off, and v0 links get the 400 page. This is a conscious trade-off: legacy mode is an open redirect for as long as it is enabled.

### 2.3 What v1 does not hide

The signature stops anyone from **changing** a link. It does not stop anyone from **reading** it. `a`, `c` and `m` are still plain numbers in the URL.

Links get forwarded, end up in mail gateway logs, screenshots and browser history. Whoever sees one learns:

- our internal ids. Ids grow one by one, so two links tell roughly how many customers, contacts and messages we have;
- that two emails went to the same person (same `c`).

What they can't do: use these ids. Without the key they can't build a single valid link with other values.

This is a conscious trade-off for the MVP. The fix for v2 is to **encrypt** these values instead of only signing them:

```
/click?v=2&k=k1&d={encrypted a, c, m, ch, t}&u={target}
```

- `d` is one opaque value. Authenticated encryption (AES-GCM or XChaCha20-Poly1305) hides the values and protects them from changes at the same time, so `s` is no longer needed. `u` is included in the check, so it can't be swapped either.
- The link stays about the same length, and the tracker still needs no database.
- Key ids and rotation work the same way as in v1.

Short links for SMS (§4) hide the ids too, but they need a database lookup on every click.

### 2.4 Reference implementation

`internal/link` in this repo has `Sign()` / `BuildURL()` for producers and `NewVerifier(keys).Parse(query)` for the tracker, plus test vectors in `internal/link/testdata/vectors.json`. The transformer team can port them, or import the Go package directly, and check their implementation against the same vectors.

## 3. Open questions for the link-transformation developer

1. Does `m` exist per contact (one row per recipient) or per campaign? Per-recipient is better: it gives exact attribution, and `c` stays for joins.
2. Are ids really numeric? If they are UUIDs, `a`/`c`/`m` become strings, and the signature scheme stays the same.
3. Do we need a link position or link id within the message (`l=`), when a message has several links to the same URL? Proposed as an optional v1 extension.
4. UTM parameters: does the transformer append them to the target, or should the tracker? Proposal: the transformer does it, the tracker never changes the target.

## 4. Future: short links (v2, for SMS)

```
https://trk.saas-example.com/{token}        token = 10–12 chars base62
```

The transformer stores `token → {a, c, m, ch, t, u}` in a KV store (Redis with persistence, plus a ClickHouse/MySQL backup) at send time. The tracker resolves the token. A signature isn't needed, because tokens are random and unguessable (≥ 60 bits). Trade-off: a lookup on the hot path and a new stateful dependency, so this applies to SMS only. Email keeps the stateless v1.
