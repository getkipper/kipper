package deliver_test

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/console-api/internal/deliver"
)

func TestPostDoesNotFollowRedirects(t *testing.T) {
	var followed atomic.Bool
	signIn := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed.Store(true) }))
	t.Cleanup(signIn.Close)
	for _, location := range []string{signIn.URL, "http://example.com:port/webhooksecret"} {
		gateway := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusFound)
		}))
		t.Cleanup(gateway.Close)
		err := deliver.Post(context.Background(), gateway.URL+"/webhooksecret", []byte("{}"))
		require.Error(t, err, "a sign-in page is not a delivery")
		assert.True(t, deliver.IsFinal(err))
		assert.NotContains(t, err.Error(), "webhooksecret")
	}
	assert.False(t, followed.Load())
}

func TestPostDoesNotQuoteAMalformedAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = http.ReadRequest(bufio.NewReader(conn))
		_, _ = conn.Write([]byte("HTTP/1.1 302 Found\r\nLocation: /sign-in?next=/webhooksecret\x01\r\nContent-Length: 0\r\n\r\n"))
	}()
	err = deliver.Post(context.Background(), "http://"+ln.Addr().String()+"/webhooksecret", nil)
	require.Error(t, err)
	assert.True(t, deliver.IsFinal(err))
	assert.NotContains(t, err.Error(), "webhooksecret")
}

func TestPostHonorsRetryAfterOnAnOutage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "90")
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	t.Cleanup(server.Close)
	wait, _ := deliver.ThrottledFor(deliver.Post(context.Background(), server.URL, nil))
	assert.Equal(t, 90*time.Second, wait)
}

func TestPostSendsTheCredentialsOfTheURL(t *testing.T) {
	var user, password string
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { user, password, _ = r.BasicAuth() }))
	t.Cleanup(server.Close)
	require.NoError(t, deliver.Post(context.Background(), "http://hook:placeholder@"+server.Listener.Addr().String(), nil))
	assert.Equal(t, []string{"hook", "placeholder"}, []string{user, password})
}

func TestRetryAfterReadsSecondsAndDates(t *testing.T) {
	now := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, 30*time.Second, deliver.RetryAfter("30", now))
	assert.Equal(t, time.Minute, deliver.RetryAfter("Wed, 21 Oct 2026 12:01:00 GMT", now))
	for _, none := range []string{"", "soon", "-5", "Wed, 21 Oct 2026 11:00:00 GMT"} {
		assert.Zero(t, deliver.RetryAfter(none, now), none)
	}
	assert.Greater(t, deliver.RetryAfter("99999999999999", now), 24*time.Hour, "a huge wait must not overflow into none")
}
