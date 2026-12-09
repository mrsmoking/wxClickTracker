package tracker

import (
	"net/http"
	"strconv"
)

// The error page is deliberately neutral: no customer branding, no echo of
// any request data (no reflected XSS surface), no hint why the link failed.
const errorHTML = `<!doctype html>
<html lang="en"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta name="robots" content="noindex">
<title>Link unavailable</title>
<style>body{font:16px/1.5 system-ui,sans-serif;max-width:32rem;margin:15vh auto;padding:0 1rem;color:#222}
h1{font-size:1.25rem}@media(prefers-color-scheme:dark){body{background:#111;color:#ddd}}</style>
</head><body><h1>This link is not available</h1>
<p>The link may be incomplete or has expired. If you copied it, make sure the whole address was copied.</p>
</body></html>
`

func errorPage(w http.ResponseWriter, r *http.Request, status int) {
	h := w.Header()
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Length", strconv.Itoa(len(errorHTML)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	h.Set("X-Robots-Tag", "noindex, nofollow")
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = w.Write([]byte(errorHTML))
	}
}

// NewMux returns the public router. HAProxy only forwards /click, but the
// service must behave sanely if hit directly.
func NewMux(click http.Handler) *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/click", click)
	mux.HandleFunc("/robots.txt", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("User-agent: *\nDisallow: /\n"))
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		errorPage(w, r, http.StatusNotFound)
	})
	return mux
}
