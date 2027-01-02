package deliver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

var productionTransport http.RoundTripper

// TestMain allows loopback webhook servers for behavioral tests and saves
// the production transport for separate address checks.
func TestMain(m *testing.M) {
	productionTransport = Transport
	Transport = http.DefaultTransport
	os.Exit(m.Run())
}

func TestGuardedTransportRefusesANonPublicTarget(t *testing.T) {
	// httptest binds loopback, which stands in for a cluster service such as Dex.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := guardedTransport().RoundTrip(req); err == nil {
		t.Fatal("a post to a loopback address must be refused")
	}
}

func TestPostRefusesANonPublicWebhook(t *testing.T) {
	received := false
	internal := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { received = true }))
	defer internal.Close()
	substitute := Transport
	Transport = productionTransport
	defer func() { Transport = substitute }()

	if productionTransport.(*http.Transport).Proxy != nil {
		t.Error("a proxy would connect on Kipper's behalf and skip the address check")
	}
	if err := Post(t.Context(), internal.URL, []byte(`{}`)); err == nil || received {
		t.Errorf("Post reached a loopback address: error %v, received %v", err, received)
	}
}
