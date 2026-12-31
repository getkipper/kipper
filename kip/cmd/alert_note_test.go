package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/kip/internal/alerts"
)

func TestAlertDestinationNote(t *testing.T) {
	var out bytes.Buffer
	printAlertDestinationNote(&out, false)
	assert.Empty(t, out.String())
	printAlertDestinationNote(&out, true)
	assert.Contains(t, out.String(), "Alerts have no destination yet")
	assert.Contains(t, out.String(), "under Settings in the console")
}

func TestStatusShowsTheLastDeliveryFailure(t *testing.T) {
	failure, err := json.Marshal(map[string]any{"time": "2026-10-21T12:00:00Z", "channel": "slack", "reason": "slack returned status 404", "emailed": true})
	require.NoError(t, err)
	client := fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kipper-alerts", Namespace: "kipper-system"},
		Data:       map[string]string{"delivery_failure": string(failure)},
	})

	var out bytes.Buffer
	printDeliveryState(context.Background(), &out, client, alerts.Slack)
	assert.Equal(t, "    ⚠  the last delivery to Slack failed at 2026-10-21T12:00:00Z\n"+
		"       slack returned status 404\n"+
		"       The alert was emailed to the cluster admins instead.\n\n", out.String())

	out.Reset()
	printDeliveryState(context.Background(), &out, client, alerts.Email)
	assert.Equal(t, "    ✔  emailed to the cluster admins\n\n", out.String(), "a failure of a channel that is no longer in use")

	out.Reset()
	printDeliveryState(context.Background(), &out, fake.NewClientset(), alerts.Slack)
	assert.Equal(t, "    ✔  delivered to Slack\n\n", out.String())
}
