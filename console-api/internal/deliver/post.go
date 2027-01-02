package deliver

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/getkipper/kipper/controller/pkg/netguard"
)

// postTimeout bounds one post for a caller that gave no shorter deadline.
const postTimeout = 10 * time.Second

// Transport sends webhooks without following redirects. Its production dialer
// blocks direct connections to nonpublic addresses such as cluster services.
// Tests can substitute a transport that allows loopback connections.
var Transport = guardedTransport()

func guardedTransport() http.RoundTripper {
	t := http.DefaultTransport.(*http.Transport).Clone()
	// With a proxy, the dialer would check the proxy's IP instead of the webhook's.
	t.Proxy = nil
	t.DialContext = netguard.Dialer(postTimeout).DialContext
	return t
}

// Post sends JSON to a webhook with a timeout of at most 10 seconds. URL
// credentials use HTTP Basic authentication. Only a 2xx response succeeds.
// Redirects, permanent rejections and unconfirmed writes are [Final]. A 429 or
// another retryable response with Retry-After is [Throttled]. Errors omit the
// webhook URL because it can contain credentials.
func Post(ctx context.Context, webhook string, body []byte) error {
	ctx, cancel := context.WithTimeout(ctx, postTimeout)
	defer cancel()
	var written atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(info httptrace.WroteRequestInfo) {
		written.Store(info.Err == nil)
	}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, webhook, bytes.NewReader(body)) //nolint:gosec // G704: an admin or the host operator configures the webhook
	if err != nil {
		// Parse errors can expose parts of the webhook URL.
		return Final(errors.New("the webhook is not a valid URL"))
	}
	req.Header.Set("Content-Type", "application/json")
	if user := req.URL.User; user != nil {
		password, _ := user.Password()
		req.SetBasicAuth(user.Username(), password)
	}

	// RoundTrip avoids following redirects and wrapping errors with the
	// webhook URL or redirect target.
	resp, err := Transport.RoundTrip(req)
	if err != nil {
		if written.Load() {
			return Final(fmt.Errorf("the webhook did not confirm the message: %w", transportFailure(err)))
		}
		return transportFailure(err)
	}
	defer func() { _ = resp.Body.Close() }()

	status, wait := resp.StatusCode, resp.Header.Get("Retry-After")
	if status >= 200 && status < 300 {
		return nil
	}
	err = fmt.Errorf("the webhook returned status %d", status)
	switch {
	case status < 500 && status != http.StatusRequestTimeout && status != http.StatusTooManyRequests:
		return Final(err)
	case status == http.StatusTooManyRequests || wait != "":
		return Throttled(err, RetryAfter(wait, time.Now()))
	}
	return err
}

// transportFailure preserves network and certificate errors. Other errors may
// quote a server response containing the webhook URL.
func transportFailure(err error) error {
	var network *net.OpError
	var certificate *tls.CertificateVerificationError
	var timeout net.Error
	switch {
	case errors.As(err, &network):
		return network
	case errors.As(err, &certificate):
		return certificate
	case errors.As(err, &timeout) && timeout.Timeout():
		return errors.New("the webhook timed out")
	}
	return errors.New("the connection failed or the webhook returned an invalid HTTP response")
}

// RetryAfter returns the delay specified in seconds or as an HTTP date relative
// to now. Missing, invalid and past values yield zero. Only delays specified in
// seconds are capped at 30 days.
func RetryAfter(header string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(header, 10, 64); err == nil {
		return time.Duration(min(max(seconds, 0), 30*24*60*60)) * time.Second
	}
	at, err := http.ParseTime(header)
	if err != nil {
		return 0
	}
	return max(at.Sub(now), 0)
}
