package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/console-api/internal/deliver"
)

const webhookPath = "/services/T00/B00/webhooksecret"

func slackServer(t *testing.T, answer http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(answer)
	t.Cleanup(server.Close)
	return server.URL + webhookPath
}

func TestSlackFailuresThatAreWorthAnotherAttempt(t *testing.T) {
	for status, final := range map[int]bool{
		http.StatusBadRequest: true, http.StatusForbidden: true, http.StatusNotFound: true, http.StatusGone: true,
		http.StatusRequestTimeout: false, http.StatusTooManyRequests: false,
		http.StatusInternalServerError: false, http.StatusServiceUnavailable: false,
	} {
		url := slackServer(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) })
		err := SendSlackAlert(context.Background(), url, Alert{})
		require.Error(t, err)
		assert.Equal(t, final, deliver.IsFinal(err), "status %d", status)
		_, throttled := deliver.ThrottledFor(err)
		assert.Equal(t, status == http.StatusTooManyRequests, throttled, "status %d", status)
	}
}

// TestAnUnansweredSlackPostIsNotRepeated guards against duplicates when Slack
// accepts a post but the response times out.
func TestAnUnansweredSlackPostIsNotRepeated(t *testing.T) {
	release := make(chan struct{})
	url := slackServer(t, func(_ http.ResponseWriter, _ *http.Request) { <-release })
	t.Cleanup(func() { close(release) })
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	err := SendSlackAlert(ctx, url, Alert{})
	require.Error(t, err)
	assert.True(t, deliver.IsFinal(err))
	assert.NotContains(t, err.Error(), "webhooksecret")
}

func TestSlackErrorsNeverCarryTheWebhook(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	server.Close()
	for name, url := range map[string]string{
		"nobody listening": server.URL + webhookPath,
		"not a URL":        "https://hooks.example.com:port" + webhookPath,
		"broken port":      "https://hooks.example.com:webhooksecret/services",
		"control byte":     "https://hooks.example.com/\x7f" + webhookPath,
		"no scheme":        "hooks.example.com" + webhookPath,
	} {
		err := SendSlackAlert(context.Background(), url, Alert{})
		require.Error(t, err, name)
		assert.NotContains(t, err.Error(), "webhooksecret", name)
	}
	err := SendSlackAlert(context.Background(), server.URL+webhookPath, Alert{})
	assert.False(t, deliver.IsFinal(err), "nothing was sent, so another attempt cannot post twice")
}

// TestSavingTheMaskedWebhookKeepsTheStoredOne covers the console sending the
// displayed mask back unchanged.
func TestSavingTheMaskedWebhookKeepsTheStoredOne(t *testing.T) {
	const url = "https://hooks.example.com" + webhookPath
	client := fake.NewClientset(slackSecret(url))
	body, err := json.Marshal(slackUpdateRequest{WebhookURL: maskWebhookURL(url)})
	require.NoError(t, err)
	w := httptest.NewRecorder()
	(&Slack{Client: client}).Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/slack", bytes.NewReader(body)))
	assert.Equal(t, http.StatusOK, w.Code)
	assert.Equal(t, url, getSlackWebhookURL(context.Background(), client))
}

func TestAShortWebhookCanBeMaskedAndReplaced(t *testing.T) {
	assert.Empty(t, maskWebhookURL(""))
	for _, short := range []string{"h", "abc", "hooks"} {
		assert.Contains(t, maskWebhookURL(short), "*")
		assert.Len(t, maskWebhookURL(short), len(short))
	}
}

func TestAnOutdatedMaskIsNotSavedAsTheWebhook(t *testing.T) {
	const current = "https://hooks.example.com" + webhookPath
	for _, former := range []string{"https://hooks.example.com/services/former", "http://alerts/hooks/a"} {
		body, err := json.Marshal(slackUpdateRequest{WebhookURL: maskWebhookURL(former)})
		require.NoError(t, err)
		for _, client := range []*fake.Clientset{fake.NewClientset(slackSecret(current)), fake.NewClientset()} {
			before := getSlackWebhookURL(context.Background(), client)
			w := httptest.NewRecorder()
			(&Slack{Client: client}).Update(w, httptest.NewRequest(http.MethodPut, "/api/v1/settings/slack", bytes.NewReader(body)))
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Equal(t, before, getSlackWebhookURL(context.Background(), client))
		}
	}
}

func TestSlackTestReportsWhatHappened(t *testing.T) {
	status := http.StatusOK
	posts := 0
	url := slackServer(t, func(w http.ResponseWriter, _ *http.Request) {
		posts++
		w.WriteHeader(status)
	})
	client := fake.NewClientset(slackSecret(url))
	send := func(client *fake.Clientset) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		(&Slack{Client: client}).Test(w, httptest.NewRequest(http.MethodPost, "/api/v1/settings/slack/test", nil))
		return w
	}

	recordDelivery(context.Background(), client, DeliverySlack, &DeliveryFailure{Channel: DeliverySlack, Reason: "the webhook returned status 404"})
	assert.Equal(t, http.StatusOK, send(client).Code)
	assert.Equal(t, 1, posts)
	assert.Nil(t, lastDeliveryFailure(context.Background(), client), "the channel works again")

	status = http.StatusServiceUnavailable
	w := send(client)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "the webhook returned status 503")
	assert.NotContains(t, w.Body.String(), "webhooksecret")
	assert.Equal(t, 2, posts, "somebody is waiting for the answer, so there is one attempt")

	assert.Equal(t, http.StatusBadRequest, send(fake.NewClientset()).Code)
}
