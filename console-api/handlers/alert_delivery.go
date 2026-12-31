package handlers

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/getkipper/kipper/console-api/internal/deliver"
	"github.com/getkipper/kipper/console-api/mail"

	"k8s.io/client-go/kubernetes"
)

// DeliveryRoute identifies the primary alert channel. DeliveryNowhere means
// alerts appear only in the console bell.
type DeliveryRoute string

const (
	DeliverySlack   DeliveryRoute = "slack"
	DeliveryEmail   DeliveryRoute = "email"
	DeliveryNowhere DeliveryRoute = "nowhere"
)

// RouteFor prefers a readable Slack webhook, then SMTP with at least one admin
// address. It treats unreadable settings as missing and returns DeliveryNowhere
// if neither channel qualifies. Email can also serve as a fallback when a Slack
// post fails.
func RouteFor(ctx context.Context, client kubernetes.Interface) DeliveryRoute {
	return routeGiven(ctx, client, getSlackWebhookURL(ctx, client))
}

// routeGiven uses the same webhook value for route selection and the initial
// delivery configuration.
func routeGiven(ctx context.Context, client kubernetes.Interface, webhook string) DeliveryRoute {
	if webhook != "" {
		return DeliverySlack
	}
	if emailReady(ctx, client) {
		return DeliveryEmail
	}
	return DeliveryNowhere
}

// emailReady requires both an SMTP host and a recipient so the console can
// accurately report whether email is configured.
func emailReady(ctx context.Context, client kubernetes.Interface) bool {
	cfg := loadSMTPConfig(ctx, client)
	return cfg != nil && cfg.Host != "" && len(admins()) > 0
}

// emailPossible allows a transient settings read failure because each attempt
// reads the settings again.
func emailPossible(ctx context.Context, client kubernetes.Interface) bool {
	cfg, err := readSMTPConfig(ctx, client)
	return (err != nil || cfg != nil && cfg.Host != "") && len(admins()) > 0
}

// AlertsGoNowhere reports whether [RouteFor] found no usable channel. A failure
// such as a service crash-looping for three and a half days on a read-only
// volume can go unnoticed if nobody checks the bell.
func AlertsGoNowhere(ctx context.Context, client kubernetes.Interface) bool {
	return RouteFor(ctx, client) == DeliveryNowhere
}

// errSendFailed lets tests simulate a delivery failure and verify that other
// recipients still get an attempt.
var errSendFailed = errors.New("alert delivery failed")

// batchDelivery groups the route, recipients and transports so tests can
// exercise delivery without a live webhook or SMTP server.
type batchDelivery struct {
	route DeliveryRoute
	// webhook records the initial URL used to select the route.
	webhook string
	// perSend defaults to deliver.DefaultBudget per attempt so one stalled
	// address cannot exhaust another's budget.
	perSend time.Duration
	// An empty pause list allows one attempt.
	pauses []time.Duration
	// A nil emailFallback disables fallback delivery.
	emailFallback func(ctx context.Context) bool
	// Only confirmed email settings allow a batch to skip Slack retries
	// from the start. A nil callback keeps retries enabled.
	emailConfirmed func(ctx context.Context) bool
	admins         func() []string
	sendEmail      func(ctx context.Context, to, subject, body string) error
	sendSlack      func(ctx context.Context, alert Alert) error
	// Without shared health, each batch starts with no prior failures.
	health *channelHealth
}

// deliver waits for all attempts and returns the last alert's primary channel
// failure, if any. A successful email fallback still counts as a Slack failure.
// Delivery runs outside the controller loop so a stalled SMTP server cannot
// delay the next tick. Failures are logged and the remaining admins still get
// an attempt.
func (d batchDelivery) deliver(ctx context.Context, alerts []Alert) *DeliveryFailure {
	if d.health == nil {
		d.health = &channelHealth{}
	}
	switch d.route {
	case DeliverySlack:
		return d.postToSlack(ctx, alerts)
	case DeliveryEmail:
		return d.emailAdmins(ctx, alerts)
	case DeliveryNowhere:
		log.Printf("alerts: no delivery channel is configured, so the console bell is the only destination for this batch (size %d)", len(alerts))
	}
	return nil
}

// postToSlack falls back to email when available. After a retryable failure,
// subsequent alerts get one Slack attempt each until a post succeeds. This
// avoids delaying email during an outage. The limit carries into the next batch
// only with confirmed email settings.
//
// After throttling exhausts an alert's attempts, wait once before the next
// alert. Skip Slack for the rest of the batch if throttling recurs before a
// success or the delay exceeds deliver.MaxRetryAfter.
func (d batchDelivery) postToSlack(ctx context.Context, alerts []Alert) *DeliveryFailure {
	if d.sendSlack == nil {
		return nil
	}
	pauses := d.pauses
	if d.health.slackDown && d.emailConfirmed != nil && d.emailConfirmed(ctx) {
		pauses = nil
	}
	var abandoned error
	var pause time.Duration
	waited := false
	var failure *DeliveryFailure
	for _, alert := range alerts {
		err := abandoned
		if err == nil {
			time.Sleep(pause)
			pause = 0
			err = d.attempt(ctx, "slack post for "+alert.Namespace+"/"+alert.App, pauses, func(ctx context.Context) error {
				return d.sendSlack(ctx, alert)
			})
		}
		if err == nil {
			pauses, failure, waited, d.health.slackDown = d.pauses, nil, false, false
			continue
		}
		if !deliver.IsFinal(err) {
			pauses, d.health.slackDown = nil, true
		}
		if wait, throttled := deliver.ThrottledFor(err); throttled {
			if waited || wait > deliver.MaxRetryAfter {
				abandoned = err
			}
			pause, waited = wait, true
		}
		log.Printf("alerts: Slack delivery failed for %s/%s: %v", alert.Namespace, alert.App, err)
		failure = &DeliveryFailure{Time: time.Now().UTC().Format(time.RFC3339), Channel: DeliverySlack, Reason: err.Error()}
		if d.emailFallback != nil && d.emailFallback(ctx) {
			reached, mailErr := d.emailAlert(ctx, alert, slackFailedNote)
			failure.Emailed = reached > 0
			if mailErr != nil {
				failure.Reason += ", and " + mailErr.Error()
			}
		}
	}
	return failure
}

func (d batchDelivery) emailAdmins(ctx context.Context, alerts []Alert) *DeliveryFailure {
	if d.sendEmail == nil {
		return nil
	}
	var failure *DeliveryFailure
	for _, alert := range alerts {
		failure = nil
		if _, err := d.emailAlert(ctx, alert, noWebhookNote); err != nil {
			failure = &DeliveryFailure{Time: time.Now().UTC().Format(time.RFC3339), Channel: DeliveryEmail, Reason: err.Error()}
		}
	}
	return failure
}

// emailAlert tries every admin and returns the number of accepted sends. After
// a retryable failure, that address gets one attempt per alert until a send
// succeeds. Errors include the failure count and omit recipient addresses from
// SMTP replies.
func (d batchDelivery) emailAlert(ctx context.Context, alert Alert, note string) (reached int, err error) {
	recipients := d.admins()
	if len(recipients) == 0 {
		log.Printf("alerts: SMTP is configured, but the alert for %s/%s could not be sent because no admin has an email address", alert.Namespace, alert.App)
		return 0, errors.New("no admin has an email address")
	}
	subject, body := alertEmail(alert, note)
	var last error
	failed := 0
	for _, to := range recipients {
		pauses := d.pauses
		if d.health.mailDown[to] {
			pauses = nil
		}
		removed := false
		sendErr := d.attempt(ctx, "alert email", pauses, func(ctx context.Context) error {
			// The retries can outlast an admin's role.
			if removed = !slices.Contains(d.admins(), to); removed {
				return nil
			}
			return mailFailure(d.sendEmail(ctx, to, subject, body))
		})
		if removed {
			continue
		}
		if !deliver.IsFinal(sendErr) {
			d.health.markMail(to, sendErr != nil)
		}
		if sendErr != nil {
			last = sendErr
			failed++
			continue
		}
		reached++
	}
	if last == nil && reached == 0 {
		last, failed = errors.New("the recipients are no longer admins"), len(recipients)
	}
	if last == nil {
		return reached, nil
	}
	err = fmt.Errorf("email to %d of %d admins failed: %w", failed, len(recipients), last)
	log.Printf("alerts: %v for %s/%s", err, alert.Namespace, alert.App)
	return reached, err
}

// mailFailure masks SMTP reply text for logs and the console and marks unsafe
// or permanent failures as final.
func mailFailure(err error) error {
	if err == nil {
		return nil
	}
	shown := errors.New(mail.LogText(err))
	if mail.CanRetry(err) {
		return shown
	}
	return deliver.Final(shown)
}

// attempt applies the shared deadline, cancellation, retry and panic handling
// rules to each send.
func (d batchDelivery) attempt(parent context.Context, label string, pauses []time.Duration, send func(context.Context) error) error {
	return deliver.Retry(parent, d.perSend, label, pauses, send)
}

const (
	noWebhookNote   = "Kipper emailed this alert because no Slack webhook is configured. To send alerts to Slack, add a webhook under Settings in the console."
	slackFailedNote = "Kipper sent this alert by email because posting it to Slack failed. Check the webhook in the console under Settings."
)

// alertEmail explains why the alert arrived by email and identifies the
// affected app in the subject so it appears in phone notifications.
func alertEmail(alert Alert, note string) (subject, body string) {
	subject = fmt.Sprintf("[Kipper %s] %s/%s: %s",
		strings.ToUpper(alert.Severity), alert.Namespace, alert.App, alert.Action)

	// Escape every field because alerts can include untrusted markup from
	// workload logs, such as a container's last log line before a read-only
	// volume failure.
	body = fmt.Sprintf(
		"<p><strong>%s</strong> in <code>%s/%s</code></p><p>%s</p><p>%s</p><hr><p>%s</p>",
		html.EscapeString(alert.Action),
		html.EscapeString(alert.Namespace),
		html.EscapeString(alert.App),
		html.EscapeString(alert.Reason),
		html.EscapeString(alert.Time),
		html.EscapeString(note))
	return subject, body
}

// deliveryFor selects the cluster's alert route and builds the transports. The
// role store supplies admin addresses through [SetAdminRecipients]. Until
// startup registers a resolver, the default empty list disables email so tests
// can run without a role store.
func deliveryFor(ctx context.Context, client kubernetes.Interface) batchDelivery {
	// A single read keeps the route and URL consistent if the Secret
	// changes.
	webhook, err := readSlackWebhookURL(ctx, client)
	route := routeGiven(ctx, client, webhook)
	if err != nil {
		// Each attempt reads the settings again and can fall back to
		// email if the webhook is missing.
		log.Printf("alerts: %v", err)
		route = DeliverySlack
	} else if route == DeliveryNowhere && emailPossible(ctx, client) {
		route = DeliveryEmail
	}
	email := &EmailService{Client: client}
	return batchDelivery{
		route:   route,
		webhook: webhook,
		pauses:  deliver.DefaultPauses,
		admins:  admins,

		emailFallback: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, routeLookupTimeout)
			defer cancel()
			return emailPossible(ctx, client)
		},
		emailConfirmed: func(ctx context.Context) bool {
			ctx, cancel := context.WithTimeout(ctx, routeLookupTimeout)
			defer cancel()
			return emailReady(ctx, client)
		},
		sendEmail: func(ctx context.Context, to, subject, body string) error {
			return email.Send(ctx, to, subject, body)
		},
		sendSlack: func(ctx context.Context, alert Alert) error {
			// Retries can run minutes later, after the webhook has
			// changed. Use the last known URL only if the lookup
			// fails.
			lookup, cancel := context.WithTimeout(ctx, webhookLookupTimeout)
			defer cancel()
			current, err := readSlackWebhookURL(lookup, client)
			if err == nil {
				webhook = current
			} else if webhook == "" {
				return err
			}
			if webhook == "" {
				return deliver.Final(errors.New("no Slack webhook is configured"))
			}
			return SendSlackAlert(ctx, webhook, alert)
		},
	}
}

// webhookLookupTimeout leaves most of an attempt's budget to the post.
const webhookLookupTimeout = 3 * time.Second

// Delivery goroutines can outlive the caller and overlap with a change to the
// admin address resolver.
var (
	adminsMu        sync.RWMutex
	adminRecipients = func() []string { return nil }
)

// admins calls the resolver outside the lock so it can safely access the role
// store.
func admins() []string {
	adminsMu.RLock()
	f := adminRecipients
	adminsMu.RUnlock()
	return f()
}

// SetAdminRecipients installs a non-nil resolver for alert email recipients,
// including Slack fallback recipients. Delivery rechecks membership before each
// attempt.
func SetAdminRecipients(f func() []string) {
	adminsMu.Lock()
	defer adminsMu.Unlock()
	adminRecipients = f
}

// AlertDelivery reports the cluster's alert route and any recorded failure for
// that route.
type AlertDelivery struct {
	Client kubernetes.Interface
}

type alertDeliveryResponse struct {
	Route        string           `json:"route"`
	GoingNowhere bool             `json:"going_nowhere"`
	Reason       string           `json:"reason,omitempty"`
	LastFailure  *DeliveryFailure `json:"last_failure,omitempty"`
}

// Get reports the route without credentials and includes only failures for that
// route. When alerts stay in the console, the reason distinguishes missing
// settings from an SMTP server with no recipients.
func (a *AlertDelivery) Get(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	route := RouteFor(ctx, a.Client)
	failure := lastDeliveryFailure(ctx, a.Client)
	if failure != nil && failure.Channel != route {
		failure = nil
	}
	respondJSON(w, http.StatusOK, alertDeliveryResponse{
		Route:        string(route),
		GoingNowhere: route == DeliveryNowhere,
		Reason:       nowhereReason(ctx, a.Client, route),
		LastFailure:  failure,
	})
}

// nowhereReason says why alerts are not leaving, or "" when they are.
func nowhereReason(ctx context.Context, client kubernetes.Interface, route DeliveryRoute) string {
	if route != DeliveryNowhere {
		return ""
	}
	if cfg := loadSMTPConfig(ctx, client); cfg != nil && cfg.Host != "" {
		return "no_recipients"
	}
	return "no_channel"
}
