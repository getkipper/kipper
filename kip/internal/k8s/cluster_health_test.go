package k8s

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

func status(w http.ResponseWriter, code int, reason, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = fmt.Fprintf(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":%q,"message":%q,"code":%d}`, reason, message, code)
}

// apiServer returns a client connected to a test server that lists no nodes,
// returns HTTP 503 for Dex, and reports other resources as missing.
func apiServer(t *testing.T) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/nodes":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"kind":"NodeList","apiVersion":"v1","items":[]}`))
		case "/apis/apps/v1/namespaces/dex/deployments/dex":
			status(w, http.StatusServiceUnavailable, "ServiceUnavailable", "etcdserver: leader changed")
		default:
			status(w, http.StatusNotFound, "NotFound", "not found")
		}
	}))
	t.Cleanup(srv.Close)
	cfg := &rest.Config{Host: srv.URL}
	clientset, err := kubernetes.NewForConfig(cfg)
	require.NoError(t, err)
	dyn, err := dynamic.NewForConfig(cfg)
	require.NoError(t, err)
	return &Client{clientset: clientset, dynamicClient: dyn, restConfig: cfg}
}

// TestClusterHealthTellsAReadFailureFromAMissingComponent covers a memory-stall
// regression where every check failed and kip status reported each component
// as "not found".
func TestClusterHealthTellsAReadFailureFromAMissingComponent(t *testing.T) {
	health, err := apiServer(t).ClusterHealth(context.Background())
	require.NoError(t, err)

	byName := map[string]ComponentStatus{}
	for _, c := range health {
		byName[c.Name] = c
	}
	assert.Equal(t, "could not be read: etcdserver: leader changed", byName["Dex"].Message)
	assert.False(t, byName["Dex"].Healthy)
	assert.Equal(t, "not found", byName["Traefik"].Message)
	assert.Equal(t, "not found", byName["Loki"].Message)
	assert.Equal(t, "not found", byName["Promtail"].Message)
}
