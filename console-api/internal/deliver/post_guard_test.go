package deliver

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
)

// TestMain allows loopback webhook servers for behavioral tests. The
// production guard is tested separately.
func TestMain(m *testing.M) {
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
