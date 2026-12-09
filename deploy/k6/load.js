// k6 load test for /click: a campaign burst up to 2,000 req/s.
//
// Links are signed here, in JavaScript, straight from docs/contract.md, which
// doubles as a cross-language check of the contract: a JS implementation
// produces links the Go tracker accepts.
//
//   make load-test            (stack must be up: make up)
//
// Env: BASE (tracker URL), KEY_ID, KEY (base64 HMAC secret), RATE (peak req/s),
//      HOLD (peak duration), ACCOUNT (first account id, isolates test data).

import http from 'k6/http';
import crypto from 'k6/crypto';
import encoding from 'k6/encoding';
import { check } from 'k6';
import { Counter } from 'k6/metrics';

const BASE = __ENV.BASE || 'http://tracker:8080/click';
const KEY_ID = __ENV.KEY_ID || 'k1';
const KEY = encoding.b64decode(__ENV.KEY || 'E3Ek3P3y4E8Ifx+BECAjjtk/xdz+/XAxaNfpqEOlvC4=', 'std');
const RATE = parseInt(__ENV.RATE || '2000', 10);
const HOLD = __ENV.HOLD || '60s';
const ACCOUNT = parseInt(__ENV.ACCOUNT || '900000', 10);

const redirects = new Counter('redirects_302');

export const options = {
  discardResponseBodies: true,
  maxRedirects: 0, // measure the tracker, not the customer's site
  scenarios: {
    campaign_burst: {
      executor: 'ramping-arrival-rate',
      startRate: 100,
      timeUnit: '1s',
      preAllocatedVUs: 200,
      maxVUs: 1000,
      stages: [
        { target: RATE / 10, duration: '10s' }, // warm-up
        { target: RATE, duration: '20s' },      // send wave lands
        { target: RATE, duration: HOLD },       // peak
        { target: 0, duration: '10s' },
      ],
    },
  },
  thresholds: {
    // The redirect is the product: no failures, fast even at peak.
    http_req_failed: ['rate<0.001'],
    http_req_duration: ['p(99)<20', 'p(95)<10'],
    checks: ['rate>0.999'],
  },
};

http.setResponseCallback(http.expectedStatuses(302));

// ---- link contract v1 (docs/contract.md §2) --------------------------------

function hexToBuffer(hex) {
  const out = new Uint8Array(hex.length / 2);
  for (let i = 0; i < out.length; i++) out[i] = parseInt(hex.substr(i * 2, 2), 16);
  return out.buffer;
}

function signedLink(a, c, m, ch, t, target) {
  const u = encoding.b64encode(target, 'rawurl');
  const canonical = ['v1', KEY_ID, a, c, m, ch, t, u].join('\n');
  const mac = crypto.hmac('sha256', KEY, canonical, 'hex').substring(0, 32); // 128 bits
  const s = encoding.b64encode(hexToBuffer(mac), 'rawurl');
  return `${BASE}?v=1&k=${KEY_ID}&a=${a}&c=${c}&m=${m}&ch=${ch}&t=${t}&u=${u}&s=${s}`;
}

// ---- traffic shape ---------------------------------------------------------

const UAS = [
  'Mozilla/5.0 (iPhone; CPU iPhone OS 18_1 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/18.1 Mobile/15E148 Safari/604.1',
  'Mozilla/5.0 (Linux; Android 14; Pixel 8) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Mobile Safari/537.36',
  'Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/131.0.0.0 Safari/537.36 Edg/131.0.0.0',
  'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/17.1 Safari/605.1.15',
];

const rnd = (n) => Math.floor(Math.random() * n);

// Public-looking client IPs from a 50k pool: a realistic spread of clients.
function clientIP() {
  const n = rnd(50000);
  return `${11 + (n % 200)}.${(n >> 8) % 256}.${n % 256}.${1 + rnd(250)}`;
}

export default function () {
  const a = ACCOUNT + rnd(20);
  const c = rnd(100000);
  const m = a * 100 + rnd(10);
  const t = Math.floor(Date.now() / 1000) - 3600; // sent an hour ago
  const url = signedLink(a, c, m, 'e', t, `https://shop${a}.example/product/${rnd(500)}?utm_source=email`);

  const res = http.get(url, {
    headers: { 'User-Agent': UAS[rnd(UAS.length)], 'X-Forwarded-For': clientIP() },
    tags: { name: '/click' },
  });
  if (check(res, {
    '302': (r) => r.status === 302,
    'location set': (r) => (r.headers['Location'] || '').startsWith('https://shop'),
  })) {
    redirects.add(1);
  }
}
