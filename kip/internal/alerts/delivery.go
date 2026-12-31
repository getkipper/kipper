// Package alerts reads the cluster's alert route and last recorded delivery
// failure. Reading the same Kubernetes Secrets and ConfigMaps as console-api
// lets kip status report problems even when the API is unavailable or the
// operator has no console session.
package alerts

import (
	"context"
	"encoding/json"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Route identifies the primary alert channel. Unknown means a lookup failed,
// while Nowhere means alerts stay in the console.
type Route string

const (
	Slack   Route = "slack"
	Email   Route = "email"
	Nowhere Route = "nowhere"
	Unknown Route = "unknown"
)

// Keep these names in sync with console-api because the two modules read the
// same Kubernetes resources.
//
//nolint:gosec // G101: these name a Secret and the keys inside it. None is a credential.
const (
	secretNamespace = "kipper-system"
	slackSecretName = "kipper-slack"
	slackWebhookKey = "webhook_url"
	smtpSecretName  = "kipper-smtp"
	smtpConfigKey   = "config"

	rolesConfigMapName = "kipper-users"
	rolesConfigMapKey  = "users"
	adminRole          = "admin"

	alertsConfigMapName = "kipper-alerts"
	deliveryFailureKey  = "delivery_failure"
)

// Reason distinguishes a missing delivery channel from an SMTP server with no
// admin recipients so the CLI can recommend the right fix.
type Reason string

const (
	NoChannel    Reason = "no_channel"
	NoRecipients Reason = "no_recipients"
)

// RouteFor prefers Slack, then email, and returns Nowhere if neither is
// configured. A read error returns Unknown. Use [Lookup] for the underlying
// error.
func RouteFor(ctx context.Context, client kubernetes.Interface) Route {
	route, err := Lookup(ctx, client)
	if err != nil {
		return Unknown
	}
	return route
}

// Lookup returns the primary route or Unknown and a read error. Missing Secrets
// count as unconfigured. Email requires both an SMTP host and an admin address.
func Lookup(ctx context.Context, client kubernetes.Interface) (Route, error) {
	slack, err := slackConfigured(ctx, client)
	if err != nil {
		return Unknown, err
	}
	if slack {
		return Slack, nil
	}

	smtp, err := smtpConfigured(ctx, client)
	if err != nil {
		return Unknown, err
	}
	admins, err := adminAddresses(ctx, client)
	if err != nil {
		return Unknown, err
	}
	// Match the console's recipient check so the CLI only reports email
	// when someone can receive it.
	if smtp && len(admins) > 0 {
		return Email, nil
	}
	return Nowhere, nil
}

// NowhereReason explains a Nowhere route. It returns NoRecipients for a
// configured SMTP host and NoChannel for missing or unreadable settings.
func NowhereReason(ctx context.Context, client kubernetes.Interface) Reason {
	if smtp, err := smtpConfigured(ctx, client); err == nil && smtp {
		return NoRecipients
	}
	return NoChannel
}

// Failure records a failed alert delivery. Emailed means the mail server
// accepted the Slack fallback for at least one admin.
type Failure struct {
	Time    string `json:"time"`
	Channel Route  `json:"channel"`
	Reason  string `json:"reason"`
	Emailed bool   `json:"emailed"`
}

// LastFailure returns the single failure recorded by console-api if it matches
// route. It returns nil for a different route, an absent or unreadable record,
// or a failure cleared after success or a settings change.
func LastFailure(ctx context.Context, client kubernetes.Interface, route Route) *Failure {
	cm, err := client.CoreV1().ConfigMaps(secretNamespace).Get(ctx, alertsConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	var failure Failure
	if err := json.Unmarshal([]byte(cm.Data[deliveryFailureKey]), &failure); err != nil || failure.Channel != route {
		return nil
	}
	return &failure
}

// adminAddresses reads the console role store. Missing or malformed data yields
// no recipients. Other read errors propagate to [Lookup].
func adminAddresses(ctx context.Context, client kubernetes.Interface) ([]string, error) {
	cm, err := client.CoreV1().ConfigMaps(secretNamespace).Get(ctx, rolesConfigMapName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading the cluster admins: %w", err)
	}

	var roles map[string]string
	if err := json.Unmarshal([]byte(cm.Data[rolesConfigMapKey]), &roles); err != nil {
		// Malformed role data leaves no reliable recipient list.
		return nil, nil //nolint:nilerr // an unreadable store is "no admins", not "cannot tell"
	}

	var admins []string
	for email, role := range roles {
		if role == adminRole {
			admins = append(admins, email)
		}
	}
	return admins, nil
}

func slackConfigured(ctx context.Context, client kubernetes.Interface) (bool, error) {
	secret, err := client.CoreV1().Secrets(secretNamespace).Get(ctx, slackSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the Slack settings: %w", err)
	}
	return len(secret.Data[slackWebhookKey]) > 0, nil
}

func smtpConfigured(ctx context.Context, client kubernetes.Interface) (bool, error) {
	secret, err := client.CoreV1().Secrets(secretNamespace).Get(ctx, smtpSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading the email settings: %w", err)
	}
	var cfg struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(secret.Data[smtpConfigKey], &cfg); err != nil {
		// Malformed SMTP settings cannot provide a usable host.
		return false, nil //nolint:nilerr // an unreadable config is "not configured", not "cannot tell"
	}
	// Partially saved settings can lack a host.
	return cfg.Host != "", nil
}
