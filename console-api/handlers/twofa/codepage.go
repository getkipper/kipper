package twofa

import (
	"context"
	stderrors "errors"
	"fmt"
	"hash/fnv"
	"html/template"
	"io"
	"log"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/getkipper/kipper/console-api/security"
)

const (
	codePagePath  = "/dex/mfa"
	codeEntryPath = "/dex/mfa/totp"
	loginFormPath = "/dex/auth/local/login"
	maxFormLength = 4 << 10
)

// codePageTimeout bounds sign-in processing. Tests shorten it to simulate timeouts.
var codePageTimeout = 15 * time.Second

var errSignInRefused = stderrors.New("the accepted code could not be recorded")

var errRepeatedField = stderrors.New("a field appears more than once")

// CodePage proxies the in-cluster Dex password and code forms. It binds each
// sign-in to one account and limits code attempts because Dex accepts
// unlimited retries. Users without an enrolled device are redirected to
// SetupURL.
type CodePage struct {
	Handler  *Handler
	Dex      *url.URL
	SetupURL string

	passwords [64]sync.Mutex
}

// ServeHTTP forwards only validated fields to Dex. Dex prioritizes body fields
// over query parameters, so forwarding both unchanged could let the two
// services check different accounts.
func (p *CodePage) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == loginFormPath {
		p.servePassword(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), codePageTimeout)
	defer cancel()

	required, err := p.Handler.SignIn.Required(ctx)
	if err != nil {
		log.Printf("twofa: reading the sign-in settings: %v", err)
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}
	if !required {
		p.message(w, http.StatusNotFound, "Two-factor sign-in is off for this cluster. Start again from the login page.")
		return
	}
	entry := r.URL.Path == codeEntryPath
	post := r.Method == http.MethodPost
	if r.URL.RawPath != "" || (!entry && r.URL.Path != codePagePath) || (post && !entry) || (!post && r.Method != http.MethodGet) {
		http.NotFound(w, r)
		return
	}
	query, err := singleValues(r.URL.RawQuery, "req", "hmac", "authenticator")
	if err != nil {
		p.message(w, http.StatusBadRequest, "This sign-in link is not valid. Start again from the login page.")
		return
	}
	request, found, err := p.Handler.SignIn.Dex.FindRequest(ctx, query.Get("req"))
	if err != nil {
		log.Printf("twofa: looking up a sign-in: %v", err)
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}
	if !found || !request.LoggedIn {
		p.message(w, http.StatusBadRequest, "This sign-in has expired. Start again from the login page.")
		return
	}
	if !request.Local {
		// Dex sends single sign-on through this page too and goes on without a code.
		if entry {
			http.NotFound(w, r)
			return
		}
		p.forward(ctx, w, r, query, nil, new(int), func() error { return nil })
		return
	}
	account := request.Account
	key, err := userKey(p.Handler.SignIn.claims(account))
	if err != nil {
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}

	form := url.Values{}
	if post {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormLength))
		if err != nil {
			p.message(w, http.StatusBadRequest, "The code could not be read.")
			return
		}
		if form, err = singleValues(string(body), "totp"); err != nil {
			p.message(w, http.StatusBadRequest, "The code could not be read.")
			return
		}
	}
	// Serialize attempts so concurrent requests see earlier failures.
	defer p.Handler.Store.lock(key)()
	if wait := p.Handler.limiter.wait(key); wait > 0 {
		p.message(w, http.StatusTooManyRequests, "Too many wrong codes for this account. Sign in again in "+inWords(wait)+".")
		return
	}
	// Another submission may have confirmed or ended this sign-in
	// while we waited for the lock.
	request, found, err = p.Handler.SignIn.Dex.FindRequest(ctx, query.Get("req"))
	if err != nil {
		log.Printf("twofa: looking up a sign-in: %v", err)
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}
	if !found || !request.LoggedIn || !request.Local || request.Account != account {
		p.message(w, http.StatusBadRequest, "This sign-in has expired. Start again from the login page.")
		return
	}
	// Refresh the factor here so device changes take effect immediately.
	enrolled, err := p.Handler.SignIn.prepareLocked(ctx, account, key)
	if err != nil {
		log.Printf("twofa: preparing a sign-in: %v", err)
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}
	if !enrolled {
		http.Redirect(w, r, p.SetupURL, http.StatusSeeOther)
		return
	}

	status := 0
	if post {
		// Dex can check the code after the browser disconnects, so keep
		// waiting for the result.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(context.WithoutCancel(ctx), codePageTimeout)
		defer cancel()
		// Dex skips the code check for confirmed requests, so retries must
		// leave the failure count intact. Defer counting new attempts in
		// case the proxy panics after the client disconnects.
		if !request.Confirmed {
			defer func() { p.count(ctx, key, account.Email, status) }()
		}
	}
	p.forward(ctx, w, r, query, form, &status, func() error {
		err := p.Handler.SignIn.rememberCode(ctx, account, key, request.Confirmed)
		if err != nil {
			// Dex would let this confirmed request continue without another
			// code. Give cleanup its own deadline in case recording timed out.
			ending, cancel := context.WithTimeout(context.WithoutCancel(ctx), codePageTimeout)
			defer cancel()
			err = stderrors.Join(errSignInRefused, err, p.Handler.SignIn.Dex.EndRequest(ending, query.Get("req")))
		}
		return err
	})
}

// servePassword allows password retries only for the account already
// authenticated on this request.
func (p *CodePage) servePassword(w http.ResponseWriter, r *http.Request) {
	// Keep the lock across disconnects because Dex may still be processing
	// the password.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), codePageTimeout)
	defer cancel()
	if r.URL.RawPath != "" || (r.Method != http.MethodGet && r.Method != http.MethodPost) {
		http.NotFound(w, r)
		return
	}
	query, err := singleValues(r.URL.RawQuery, "state", "back")
	if err != nil {
		p.message(w, http.StatusBadRequest, "This sign-in link is not valid. Start again from the login page.")
		return
	}
	form := url.Values{}
	if r.Method == http.MethodPost {
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxFormLength))
		if err == nil {
			form, err = singleValues(string(body), "login", "password", "remember_me")
		}
		if err != nil {
			p.message(w, http.StatusBadRequest, "The password could not be read.")
			return
		}
	}

	id := query.Get("state")
	hash := fnv.New32a()
	_, _ = hash.Write([]byte(id))
	// Sign-ins in the same hash bucket share a lock. This assumes one
	// replica. The proxy timeout can release the lock while Dex is still
	// processing the password.
	lock := &p.passwords[hash.Sum32()%uint32(len(p.passwords))]
	lock.Lock()
	defer lock.Unlock()
	request, found, err := p.Handler.SignIn.Dex.FindRequest(ctx, id)
	if err != nil {
		log.Printf("twofa: looking up a sign-in: %v", err)
		p.message(w, http.StatusServiceUnavailable, "We couldn't verify your sign-in. Try again in a moment.")
		return
	}
	if !found {
		p.message(w, http.StatusBadRequest, "This sign-in has expired. Start again from the login page.")
		return
	}
	// Match Dex's lowercase lookup because EqualFold treats some Unicode
	// characters differently.
	//nolint:staticcheck // see above
	if r.Method == http.MethodPost && request.LoggedIn && strings.ToLower(form.Get("login")) != strings.ToLower(request.Account.Email) {
		p.message(w, http.StatusConflict, "This sign-in link belongs to another account. Start again from the login page.")
		return
	}
	p.forward(ctx, w, r, query, form, new(int), func() error { return nil })
}

// count treats HTTP 303 as success and ignores server errors. Other outcomes
// count as failures, including a missing response unless the connection failed
// before reaching Dex.
func (p *CodePage) count(ctx context.Context, key, email string, status int) {
	if status == http.StatusSeeOther {
		p.Handler.limiter.reset(key)
		return
	}
	if status >= http.StatusInternalServerError {
		return
	}
	if p.Handler.limiter.recordFailure(key) {
		p.Handler.emit(ctx, security.Event{
			Kind:    "signin_code_lockout",
			User:    email,
			Summary: "Someone who knows the password for " + email + " repeatedly failed the sign-in code check.",
			Fields: []security.Field{
				{Key: "action_if_unexpected", Value: "Reset this account's password now."},
			},
		})
	}
}

// forward records the Dex status before sending the response to the browser.
// For a POST returning HTTP 303, accepted must succeed before the browser
// receives the redirect.
func (p *CodePage) forward(ctx context.Context, w http.ResponseWriter, r *http.Request, query, form url.Values, status *int, accepted func() error) {
	proxy := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(p.Dex)
			pr.Out.URL.Path, pr.Out.URL.RawPath = r.URL.Path, ""
			pr.Out.URL.RawQuery = query.Encode()
			pr.Out.Host = r.Host
			if pr.Out.Method == http.MethodPost {
				encoded := form.Encode()
				pr.Out.Body = io.NopCloser(strings.NewReader(encoded))
				pr.Out.ContentLength = int64(len(encoded))
				pr.Out.TransferEncoding = nil
				pr.Out.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			}
		},
		ModifyResponse: func(resp *http.Response) error {
			*status = resp.StatusCode
			if r.Method == http.MethodPost && resp.StatusCode == http.StatusSeeOther {
				return accepted()
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			log.Printf("twofa: passing a sign-in to Dex: %v", err)
			if stderrors.Is(err, errSignInRefused) {
				p.message(w, http.StatusBadGateway, "We couldn't finish this sign-in. Start again from the login page and use a new code.")
				return
			}
			var network *net.OpError
			if stderrors.As(err, &network) && network.Op == "dial" {
				// A failed connection gives Dex no chance to check the
				// code.
				*status = http.StatusBadGateway
			}
			p.message(w, http.StatusBadGateway, "The sign-in service is unavailable. Try again in a moment.")
		},
	}
	proxy.ServeHTTP(w, r.WithContext(ctx))
}

func tooManyAttempts(wait time.Duration) string {
	return "too many failed attempts. Try again in " + inWords(wait)
}

func inWords(d time.Duration) string {
	if d > 2*time.Hour {
		return fmt.Sprintf("%d hours", int(math.Ceil(d.Hours())))
	}
	return fmt.Sprintf("%d minutes", max(2, int(math.Ceil(d.Minutes()))))
}

var messagePage = template.Must(template.New("message").Parse(`<!DOCTYPE html>
<html lang="en">
<head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Sign in</title>
<style>
body { font-family: system-ui, sans-serif; background: #f4f5f7; color: #1f2937; display: grid; place-items: center; min-height: 100vh; margin: 0; }
main { background: #fff; border-radius: 8px; padding: 2rem; max-width: 24rem; box-shadow: 0 1px 3px rgba(0, 0, 0, .15); }
</style>
</head>
<body><main><p>{{.}}</p></main></body>
</html>
`))

func (p *CodePage) message(w http.ResponseWriter, status int, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = messagePage.Execute(w, text)
}

// singleValues extracts the requested fields and rejects duplicates among
// them.
func singleValues(encoded string, names ...string) (url.Values, error) {
	parsed, err := url.ParseQuery(encoded)
	if err != nil {
		return nil, err
	}
	kept := url.Values{}
	for _, name := range names {
		switch values := parsed[name]; len(values) {
		case 0:
		case 1:
			kept.Set(name, values[0])
		default:
			return nil, errRepeatedField
		}
	}
	return kept, nil
}
