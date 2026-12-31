package handlers

import (
	"context"
	"encoding/json"
	"log"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
)

// deliveryFailureKey holds the last delivery failure in the alerts ConfigMap.
// kip status reads the same key.
const deliveryFailureKey = "delivery_failure"

// deliveryRecordTimeout bounds the write that records an outcome.
const deliveryRecordTimeout = 10 * time.Second

// DeliveryFailure records a failed alert delivery. Emailed means the mail
// server accepted the Slack fallback for at least one admin.
type DeliveryFailure struct {
	Time    string        `json:"time"`
	Channel DeliveryRoute `json:"channel"`
	Reason  string        `json:"reason"`
	Emailed bool          `json:"emailed"`
}

// recordDelivery keeps one failure across all channels. A new failure replaces
// it, and success clears it only for the matching channel. Write errors are
// logged.
func recordDelivery(ctx context.Context, client kubernetes.Interface, channel DeliveryRoute, failure *DeliveryFailure) {
	if channel == DeliveryNowhere {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, deliveryRecordTimeout)
	defer cancel()
	cms := client.CoreV1().ConfigMaps(alertsNamespace)
	err := retry.OnError(retry.DefaultRetry, isWriteConflict, func() error {
		cm, getErr := cms.Get(ctx, alertsConfigMapName, metav1.GetOptions{})
		missing := errors.IsNotFound(getErr)
		if getErr != nil && !missing {
			return getErr
		}
		if missing {
			cm = &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: alertsConfigMapName, Namespace: alertsNamespace,
				Labels: map[string]string{"app.kubernetes.io/managed-by": "kipper"}}}
		}
		if failure == nil {
			last := failureIn(cm)
			if last == nil || last.Channel != channel {
				return nil
			}
			delete(cm.Data, deliveryFailureKey)
		} else {
			data, marshalErr := json.Marshal(failure)
			if marshalErr != nil {
				return marshalErr
			}
			if cm.Data == nil {
				cm.Data = make(map[string]string)
			}
			cm.Data[deliveryFailureKey] = string(data)
		}
		if missing {
			_, err := cms.Create(ctx, cm, metav1.CreateOptions{})
			return err
		}
		_, err := cms.Update(ctx, cm, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		log.Printf("alerts: failed to record the delivery outcome: %v", err)
	}
}

// lastDeliveryFailure returns the recorded failure, or nil when there is none or
// it cannot be read.
func lastDeliveryFailure(ctx context.Context, client kubernetes.Interface) *DeliveryFailure {
	cm, err := client.CoreV1().ConfigMaps(alertsNamespace).Get(ctx, alertsConfigMapName, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	return failureIn(cm)
}

func failureIn(cm *corev1.ConfigMap) *DeliveryFailure {
	var failure DeliveryFailure
	if err := json.Unmarshal([]byte(cm.Data[deliveryFailureKey]), &failure); err != nil {
		return nil
	}
	return &failure
}
