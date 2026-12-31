package handlers

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"

	"github.com/getkipper/kipper/console-api/middleware"
)

const (
	alertsConfigMapName = "kipper-alerts"
	alertsNamespace     = "kipper-system"
	maxAlerts           = 50
	// MaxAlertsPerWrite bounds how many alerts a single write may add, so one
	// mass-crash tick cannot fill the whole cap and evict every earlier alert.
	// Exported so the resource controller can cap a tick's alert/mark pairs to
	// the same bound and keep committed cooldown marks aligned with what the
	// store actually persists.
	MaxAlertsPerWrite = maxAlerts / 2
)

// dismissKey returns a ConfigMap-safe key for tracking a user's dismiss timestamp.
// Email addresses contain @ which is invalid in ConfigMap data keys.
func dismissKey(email string) string {
	safe := strings.NewReplacer("@", "_at_", ".", "_").Replace(email)
	return "dismiss_" + safe
}

// Alert represents a resource controller notification or a security event.
type Alert struct {
	ID        string `json:"id"`
	Time      string `json:"time"`
	App       string `json:"app"`
	Namespace string `json:"namespace"`
	Action    string `json:"action"`
	Severity  string `json:"severity"`
	Reason    string `json:"reason"`
}

// Alerts provides handlers for the alerting system.
type Alerts struct {
	Client kubernetes.Interface
}

// NodeAlertNamespace scopes node alerts to kube-system so a project named
// system cannot grant access to cluster-wide details.
const NodeAlertNamespace = "kube-system"

// scopeOf applies the current namespace access checks to legacy node entries stored
// under system, which can also be a project name.
func scopeOf(namespace, app, action string) string {
	if namespace == "system" && app == "cluster" && strings.HasPrefix(action, "node ") {
		return NodeAlertNamespace
	}
	return namespace
}

type alertsListResponse struct {
	Alerts []Alert `json:"alerts"`
}

type unreadCountResponse struct {
	Count int `json:"count"`
}

// accessibleAlerts keeps only alerts in projects the caller belongs to.
// Cluster-level alerts (no namespace) resolve to admins only.
func (a *Alerts) accessibleAlerts(r *http.Request, alerts []Alert) []Alert {
	kept := make([]Alert, 0, len(alerts))
	for _, alert := range alerts {
		if canAccessNamespace(r, scopeOf(alert.Namespace, alert.App, alert.Action)) {
			kept = append(kept, alert)
		}
	}
	return kept
}

// List returns the caller's visible alerts from the last 50 stored entries,
// newest first.
// GET /api/v1/alerts
func (a *Alerts) List(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	alerts := a.accessibleAlerts(r, a.readAlerts(ctx))

	sort.Slice(alerts, func(i, j int) bool {
		return alerts[i].Time > alerts[j].Time
	})

	respondJSON(w, http.StatusOK, alertsListResponse{Alerts: alerts})
}

// UnreadCount returns the number of alerts since the user last dismissed.
// GET /api/v1/alerts/unread-count
func (a *Alerts) UnreadCount(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	claims := middleware.UserFromContext(r.Context())
	email := ""
	if claims != nil {
		email = claims.Email
	}

	cm, err := a.Client.CoreV1().ConfigMaps(alertsNamespace).Get(ctx, alertsConfigMapName, metav1.GetOptions{})
	if err != nil {
		respondJSON(w, http.StatusOK, unreadCountResponse{Count: 0})
		return
	}

	dismissTime := cm.Data[dismissKey(email)]

	alerts := a.accessibleAlerts(r, a.readAlerts(ctx))
	count := 0
	for _, alert := range alerts {
		if dismissTime == "" || alert.Time > dismissTime {
			count++
		}
	}

	respondJSON(w, http.StatusOK, unreadCountResponse{Count: count})
}

// Dismiss marks all current alerts as read for the authenticated user.
// POST /api/v1/alerts/dismiss
func (a *Alerts) Dismiss(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()

	claims := middleware.UserFromContext(r.Context())
	email := ""
	if claims != nil {
		email = claims.Email
	}

	cms := a.Client.CoreV1().ConfigMaps(alertsNamespace)
	err := retry.OnError(retry.DefaultRetry, isWriteConflict, func() error {
		cm, getErr := cms.Get(ctx, alertsConfigMapName, metav1.GetOptions{})
		if errors.IsNotFound(getErr) {
			_, createErr := cms.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      alertsConfigMapName,
					Namespace: alertsNamespace,
					Labels:    map[string]string{"app.kubernetes.io/managed-by": "kipper"},
				},
				Data: map[string]string{dismissKey(email): time.Now().UTC().Format(time.RFC3339)},
			}, metav1.CreateOptions{})
			return createErr
		}
		if getErr != nil {
			return getErr
		}
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		cm.Data[dismissKey(email)] = time.Now().UTC().Format(time.RFC3339)
		_, updateErr := cms.Update(ctx, cm, metav1.UpdateOptions{})
		return updateErr
	})
	if err != nil {
		respondError(w, http.StatusInternalServerError, "failed to update dismiss timestamp")
		return
	}

	respondJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (a *Alerts) readAlerts(ctx context.Context) []Alert {
	alerts, err := StoredAlerts(ctx, a.Client)
	if err != nil || alerts == nil {
		return []Alert{}
	}
	return alerts
}

// StoredAlerts returns alerts oldest first. Missing or malformed data counts as
// empty and is replaced on the next alert write. Other read failures return an
// error.
func StoredAlerts(ctx context.Context, client kubernetes.Interface) ([]Alert, error) {
	cm, err := client.CoreV1().ConfigMaps(alertsNamespace).Get(ctx, alertsConfigMapName, metav1.GetOptions{})
	if errors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	alertsData, ok := cm.Data["alerts"]
	if !ok {
		return nil, nil
	}
	var alerts []Alert
	if json.Unmarshal([]byte(alertsData), &alerts) != nil {
		return nil, nil //nolint:nilerr // reading it again would not help
	}
	return alerts, nil
}

// StoreFull reports whether the alert store has reached its retention limit and
// may have discarded older alerts.
func StoreFull(stored []Alert) bool {
	return len(stored) >= maxAlerts
}

// StoreSecurityAlert queues a notification for the configured Slack webhook and
// attempts to record the event in the bell. The security notifier sends a
// fuller email separately, using a pre-change recipient list when available. It
// also supports an environment-configured channel. Email fallback here could
// send admins a duplicate.
func StoreSecurityAlert(ctx context.Context, client kubernetes.Interface, alert Alert) {
	// Queue Slack first so a stalled ConfigMap write cannot delay the
	// notification or prevent it from starting before a restart.
	base := context.WithoutCancel(ctx)
	securityDeliveries.add(1, func() {
		d := routedDelivery(base, client)
		if d.route != DeliverySlack {
			return
		}
		d.emailFallback = nil
		d.health = &securityDeliveries.health
		recordDelivery(base, client, d.route, d.deliver(base, []Alert{alert}))
	})

	_ = storeAlerts(ctx, client, []Alert{alert})
}

// deliveryBuilder lets tests substitute transports for routine and security
// alerts. The lock protects replacements while queued deliveries are still
// running.
var (
	deliveryBuilderMu sync.RWMutex
	deliveryBuilder   = deliveryFor
)

// setDeliveryBuilder replaces the transport builder for tests.
func setDeliveryBuilder(f func(context.Context, kubernetes.Interface) batchDelivery) {
	deliveryBuilderMu.Lock()
	defer deliveryBuilderMu.Unlock()
	deliveryBuilder = f
}

func buildDelivery(ctx context.Context, client kubernetes.Interface) batchDelivery {
	deliveryBuilderMu.RLock()
	f := deliveryBuilder
	deliveryBuilderMu.RUnlock()
	return f(ctx, client)
}

// AddAlerts stores the newest alerts in one update, up to [MaxAlertsPerWrite],
// and retries conflicts with Dismiss. A storage error prevents delivery so
// callers can defer cooldown changes and retry on the next tick. On success it
// queues the entire batch for asynchronous delivery unless the queue is full.
// Callers must leave the slice unchanged after handing it off. An empty batch
// is a no-op.
func AddAlerts(ctx context.Context, client kubernetes.Interface, alerts []Alert) error {
	if err := storeAlerts(ctx, client, alerts); err != nil {
		return err
	}
	if len(alerts) == 0 {
		return nil
	}

	// Detach delivery so cancellation of the controller tick cannot
	// interrupt a send.
	base := context.WithoutCancel(ctx)
	alertDeliveries.add(len(alerts), func() {
		d := routedDelivery(base, client)
		d.health = &alertDeliveries.health
		recordDelivery(base, client, d.route, d.deliver(base, alerts))
	})
	return nil
}

// storeAlerts appends alerts to the ConfigMap and sends nothing.
func storeAlerts(ctx context.Context, client kubernetes.Interface, alerts []Alert) error {
	if len(alerts) == 0 {
		return nil
	}

	// Reserve at least half the history for earlier alerts even if many
	// workloads crash during one tick.
	if len(alerts) > MaxAlertsPerWrite {
		log.Printf("alerts: the batch of %d alerts exceeds the write limit of %d, so only the newest alerts will be stored", len(alerts), MaxAlertsPerWrite)
		alerts = alerts[len(alerts)-MaxAlertsPerWrite:]
	}

	cms := client.CoreV1().ConfigMaps(alertsNamespace)
	err := retry.OnError(retry.DefaultRetry, isWriteConflict, func() error {
		cm, getErr := cms.Get(ctx, alertsConfigMapName, metav1.GetOptions{})
		if errors.IsNotFound(getErr) {
			data, _ := json.Marshal(capAlerts(alerts))
			_, createErr := cms.Create(ctx, &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      alertsConfigMapName,
					Namespace: alertsNamespace,
					Labels:    map[string]string{"app.kubernetes.io/managed-by": "kipper"},
				},
				Data: map[string]string{"alerts": string(data)},
			}, metav1.CreateOptions{})
			return createErr
		}
		if getErr != nil {
			return getErr
		}

		var existing []Alert
		if raw, ok := cm.Data["alerts"]; ok {
			if json.Unmarshal([]byte(raw), &existing) != nil {
				existing = nil
			}
		}
		data, _ := json.Marshal(capAlerts(append(existing, alerts...)))
		if cm.Data == nil {
			cm.Data = make(map[string]string)
		}
		cm.Data["alerts"] = string(data)
		_, updateErr := cms.Update(ctx, cm, metav1.UpdateOptions{})
		return updateErr
	})
	if err != nil {
		log.Printf("alerts: failed to store a batch of %d alerts: %v", len(alerts), err)
		return err
	}

	return nil
}

// isWriteConflict reports whether a ConfigMap write should be retried: an
// optimistic-lock conflict, or an AlreadyExists from a create that raced
// another writer (the retry then reads and updates instead).
func isWriteConflict(err error) bool {
	return errors.IsConflict(err) || errors.IsAlreadyExists(err)
}

func capAlerts(alerts []Alert) []Alert {
	if len(alerts) > maxAlerts {
		return alerts[len(alerts)-maxAlerts:]
	}
	return alerts
}

// routeLookupTimeout limits settings lookups. Each delivery attempt gets a
// separate budget so one stalled send cannot exhaust the batch's time.
const routeLookupTimeout = 20 * time.Second

// routedDelivery builds the delivery for the route configured now.
func routedDelivery(base context.Context, client kubernetes.Interface) batchDelivery {
	lookup, cancel := context.WithTimeout(base, routeLookupTimeout)
	defer cancel()
	return buildDelivery(lookup, client)
}
