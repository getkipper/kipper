package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/getkipper/kipper/console-api/internal/deliver"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/console-api/middleware"
	"github.com/getkipper/kipper/console-api/security"
)

const (
	slackSecretName      = "kipper-slack"
	slackSecretNamespace = "kipper-system"
	slackSecretKey       = "webhook_url" //nolint:gosec // This is a Secret key name, not a credential.
)

// Slack provides handlers for Slack webhook configuration.
type Slack struct {
	Client   kubernetes.Interface
	Security *security.Notifier
}

// notifyConfigChange emits a security event and warns the previous webhook if
// the URL changed. Redirecting alerts can hide a migration from the original
// channel.
func (s *Slack) notifyConfigChange(ctx context.Context, r *http.Request, previousURL, newURL string) {
	if s.Security == nil {
		return
	}
	user := ""
	if claims := middleware.UserFromContext(r.Context()); claims != nil {
		user = claims.Email
	}
	s.Security.Emit(ctx, security.Event{
		Kind:    "slack_settings_changed",
		User:    user,
		Summary: fmt.Sprintf("Slack alert webhook changed by %s", user),
	})

	if previousURL == "" || previousURL == newURL {
		return
	}
	go func() {
		alert := Alert{
			Time:     time.Now().UTC().Format(time.RFC3339),
			Action:   "security",
			Severity: "critical",
			Reason:   fmt.Sprintf("The Slack alert webhook of this cluster was changed by %s. Alerts stop arriving here. If this change is unexpected, treat the cluster as compromised.", user),
		}
		deliver.Bounded(ctx, 0, "previous-webhook notice", func(ctx context.Context) {
			if err := SendSlackAlert(ctx, previousURL, alert); err != nil {
				log.Printf("security: previous-webhook notice failed: %v", err)
			}
		})
	}()
}

type slackGetResponse struct {
	WebhookURL string `json:"webhook_url"`
}

type slackUpdateRequest struct {
	WebhookURL string `json:"webhook_url"`
}

// Get returns the current Slack webhook URL (masked).
// GET /api/v1/settings/slack
func (s *Slack) Get(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	url := getSlackWebhookURL(ctx, s.Client)
	respondJSON(w, http.StatusOK, slackGetResponse{WebhookURL: maskWebhookURL(url)})
}

// Update saves the webhook URL or clears it if empty. It accepts the current
// masked value unchanged and rejects other values ending in an asterisk.
// Changing an existing URL clears the recorded Slack failure.
// PUT /api/v1/settings/slack
func (s *Slack) Update(w http.ResponseWriter, r *http.Request) {
	var req slackUpdateRequest
	if err := decodeJSON(r, &req); err != nil {
		respondError(w, http.StatusBadRequest, "invalid request body")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	secret, err := s.Client.CoreV1().Secrets(slackSecretNamespace).Get(ctx, slackSecretName, metav1.GetOptions{})
	if err != nil && !errors.IsNotFound(err) {
		respondError(w, http.StatusInternalServerError, "failed to read the Slack secret")
		return
	}
	previousURL := ""
	if err == nil {
		previousURL = string(secret.Data[slackSecretKey])
	}
	// The console sends the masked URL back on save. A different mask can
	// indicate a stale page.
	if previousURL != "" && req.WebhookURL == maskWebhookURL(previousURL) {
		req.WebhookURL = previousURL
	} else if strings.HasSuffix(req.WebhookURL, "*") {
		respondError(w, http.StatusBadRequest, "The webhook has changed since this page was loaded. Reload the page or enter the full URL.")
		return
	}

	if errors.IsNotFound(err) {
		secret = &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      slackSecretName,
				Namespace: slackSecretNamespace,
				Labels: map[string]string{
					"app.kubernetes.io/managed-by": "kipper",
				},
			},
			Data: map[string][]byte{
				slackSecretKey: []byte(req.WebhookURL),
			},
		}
		if _, err := s.Client.CoreV1().Secrets(slackSecretNamespace).Create(ctx, secret, metav1.CreateOptions{}); err != nil {
			respondError(w, http.StatusInternalServerError, "failed to create the Slack secret")
			return
		}
		s.notifyConfigChange(ctx, r, "", req.WebhookURL)
		respondJSON(w, http.StatusOK, slackGetResponse{WebhookURL: maskWebhookURL(req.WebhookURL)})
		return
	}

	if secret.Data == nil {
		secret.Data = make(map[string][]byte)
	}
	secret.Data[slackSecretKey] = []byte(req.WebhookURL)

	if _, err := s.Client.CoreV1().Secrets(slackSecretNamespace).Update(ctx, secret, metav1.UpdateOptions{}); err != nil {
		respondError(w, http.StatusInternalServerError, "failed to update the Slack secret")
		return
	}

	if req.WebhookURL != previousURL {
		recordDelivery(ctx, s.Client, DeliverySlack, nil)
	}
	s.notifyConfigChange(ctx, r, previousURL, req.WebhookURL)
	respondJSON(w, http.StatusOK, slackGetResponse{WebhookURL: maskWebhookURL(req.WebhookURL)})
}

// slackTestTimeout limits how long the user waits for the test post.
const slackTestTimeout = 10 * time.Second

// Test posts once to the saved webhook. Success clears the recorded Slack
// failure.
// POST /api/v1/settings/slack/test
func (s *Slack) Test(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	webhook, err := readSlackWebhookURL(ctx, s.Client)
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to read the Slack secret")
		return
	}
	if webhook == "" {
		respondError(w, http.StatusBadRequest, "no Slack webhook is configured")
		return
	}

	alert := Alert{
		Namespace: "kipper-system",
		App:       "console",
		Time:      time.Now().UTC().Format(time.RFC3339),
		Action:    "test message",
		Severity:  "info",
		Reason:    "Kipper can post alerts to this channel.",
	}
	err = deliver.Retry(r.Context(), slackTestTimeout, "slack test", nil, func(ctx context.Context) error {
		return SendSlackAlert(ctx, webhook, alert)
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, err.Error())
		return
	}
	recordDelivery(r.Context(), s.Client, DeliverySlack, nil)
	respondJSON(w, http.StatusOK, map[string]string{"status": "sent"})
}

// SlackConfigured reports whether a nonempty webhook URL could be read.
func SlackConfigured(ctx context.Context, client kubernetes.Interface) bool {
	return getSlackWebhookURL(ctx, client) != ""
}

// getSlackWebhookURL returns the configured webhook URL, or an empty string when
// there is none or it cannot be read.
func getSlackWebhookURL(ctx context.Context, client kubernetes.Interface) string {
	url, _ := readSlackWebhookURL(ctx, client)
	return url
}

// readSlackWebhookURL reads the webhook URL from the Kubernetes secret. An empty
// string without an error means that none is configured.
func readSlackWebhookURL(ctx context.Context, client kubernetes.Interface) (string, error) {
	secret, err := client.CoreV1().Secrets(slackSecretNamespace).Get(ctx, slackSecretName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the Slack settings: %w", err)
	}
	return string(secret.Data[slackSecretKey]), nil
}

func maskWebhookURL(url string) string {
	shown := 20
	if len(url) <= shown {
		shown = min(4, len(url)/2)
	}
	return url[:shown] + strings.Repeat("*", len(url)-shown)
}

// slackAlertText escapes &, < and > in cluster data so a workload cannot inject
// a Slack link such as <url|text> into a trusted alert. For example, a read-only
// volume alert can quote a container's last log line. Kipper's asterisks and
// underscores still format the message.
func slackAlertText(alert Alert) string {
	return fmt.Sprintf("%s *%s* | %s/%s\n%s\n_%s_",
		severityEmoji(alert.Severity),
		strings.ToUpper(alert.Severity),
		escapeSlack(alert.Namespace),
		escapeSlack(alert.App),
		escapeSlack(alert.Action),
		escapeSlack(alert.Reason))
}

// escapeSlack escapes the three characters Slack reserves in message text.
var escapeSlack = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace

// SendSlackAlert posts once to a Slack webhook. Encoding failures are final.
// Delivery errors use [deliver.Post] retry classifications and omit the webhook
// URL.
func SendSlackAlert(ctx context.Context, webhookURL string, alert Alert) error {
	body, err := json.Marshal(map[string]string{"text": slackAlertText(alert)})
	if err != nil {
		return deliver.Final(fmt.Errorf("encoding the Slack message: %w", err))
	}
	return deliver.Post(ctx, webhookURL, body)
}

func severityEmoji(severity string) string {
	switch severity {
	case "warning":
		return "\U0001f7e1" // yellow circle
	case "critical":
		return "\U0001f534" // red circle
	default:
		return "\U0001f7e2" // green circle
	}
}
