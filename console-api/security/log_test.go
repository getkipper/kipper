package security

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeliveryLogsNameNoWebhookOrRecipient(t *testing.T) {
	var out bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&out)
	t.Cleanup(func() { log.SetOutput(prev) })
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()

	n := &Notifier{}
	for _, url := range []string{server.URL + "/webhooksecret", "https://hooks.example.com:webhooksecret/"} {
		t.Setenv(envWebhook, url)
		n.deliverEnvWebhook(context.Background(), "id", Event{})
	}
	n.Console.Email = func(context.Context, string, string, string) error { return errors.New("connection refused") }
	n.deliverConsoleEmail(context.Background(), "id", Event{Recipients: []string{"ops@example.com"}})

	assert.Contains(t, out.String(), "webhook failed")
	assert.Contains(t, out.String(), "console email failed")
	assert.NotContains(t, out.String(), "webhooksecret")
	assert.NotContains(t, out.String(), "ops@example.com")
}
