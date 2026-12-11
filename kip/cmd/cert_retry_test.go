package cmd

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

var retryNow = time.Date(2026, 12, 11, 15, 0, 0, 0, time.UTC)

func certificateWithConditions(namespace, name string, hosts []string, conditions ...map[string]interface{}) *unstructured.Unstructured {
	cert := certificateObject(namespace, name, hosts, conditions[0])
	values := make([]interface{}, len(conditions))
	for i, c := range conditions {
		values[i] = c
	}
	_ = unstructured.SetNestedSlice(cert.Object, values, "status", "conditions")
	return cert
}

func certCondition(kind, status, reason string) map[string]interface{} {
	return map[string]interface{}{"type": kind, "status": status, "reason": reason}
}

// certificateRequestObject builds a request in shop-prod, where every retry test keeps its requests.
func certificateRequestObject(name, certificate, readyStatus, readyReason string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]interface{}{
		"apiVersion": "cert-manager.io/v1",
		"kind":       "CertificateRequest",
		"metadata": map[string]interface{}{
			"namespace": "shop-prod",
			"name":      name,
			"uid":       "uid-" + name,
			"ownerReferences": []interface{}{map[string]interface{}{
				"apiVersion": "cert-manager.io/v1",
				"kind":       "Certificate",
				"name":       certificate,
				"uid":        "uid-" + certificate,
				"controller": true,
			}},
		},
		"status": map[string]interface{}{
			"conditions": []interface{}{certCondition("Ready", readyStatus, readyReason)},
		},
	}}
}

func retryClient(objects ...runtime.Object) dynamic.Interface {
	return fake.NewSimpleDynamicClientWithCustomListKinds(
		runtime.NewScheme(),
		map[schema.GroupVersionResource]string{
			certificateGVR:        "CertificateList",
			certificateRequestGVR: "CertificateRequestList",
		},
		objects...,
	)
}

func requestExists(t *testing.T, dyn dynamic.Interface, name string) bool {
	t.Helper()
	_, err := dyn.Resource(certificateRequestGVR).Namespace("shop-prod").Get(context.Background(), name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func issuingCondition(t *testing.T, dyn dynamic.Interface, namespace, name string) map[string]interface{} {
	t.Helper()
	cert, err := dyn.Resource(certificateGVR).Namespace(namespace).Get(context.Background(), name, metav1.GetOptions{})
	require.NoError(t, err)
	conditions, _, _ := unstructured.NestedSlice(cert.Object, "status", "conditions")
	for _, value := range conditions {
		if c, ok := value.(map[string]interface{}); ok && c["type"] == "Issuing" {
			return c
		}
	}
	return nil
}

func TestRetryCertificateRestartsAStuckIssuance(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("shop-prod", "www-tls", []string{"shop.example.com"},
			certCondition("Ready", "False", "DoesNotExist"), certCondition("Issuing", "True", "DoesNotExist")),
		certificateRequestObject("www-tls-1", "www-tls", "False", "Pending"),
		certificateRequestObject("www-tls-0", "www-tls", "True", "Issued"),
		certificateRequestObject("api-tls-1", "api-tls", "False", "Pending"),
	)

	var out bytes.Buffer
	require.NoError(t, retryCertificateIssuance(context.Background(), &out, dyn, "shop-prod/www-tls", retryNow))

	assert.False(t, requestExists(t, dyn, "www-tls-1"), "the stuck request is removed so cert-manager starts a new order")
	assert.True(t, requestExists(t, dyn, "www-tls-0"), "a request that was issued stays")
	assert.True(t, requestExists(t, dyn, "api-tls-1"), "another certificate's request stays")
	assert.Equal(t, "DoesNotExist", issuingCondition(t, dyn, "shop-prod", "www-tls")["reason"],
		"an issuance already in progress needs no new trigger")
	assert.Contains(t, out.String(), "www-tls-1")
}

func TestRetryCertificateSkipsTheFailureBackoff(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("shop-prod", "www-tls", []string{"shop.example.com"},
			certCondition("Ready", "False", "DoesNotExist"), certCondition("Issuing", "False", "Failed")),
		certificateRequestObject("www-tls-1", "www-tls", "False", "Failed"),
	)

	var out bytes.Buffer
	require.NoError(t, retryCertificateIssuance(context.Background(), &out, dyn, "shop-prod/www-tls", retryNow))

	assert.False(t, requestExists(t, dyn, "www-tls-1"))
	issuing := issuingCondition(t, dyn, "shop-prod", "www-tls")
	require.NotNil(t, issuing)
	assert.Equal(t, "True", issuing["status"])
	assert.Equal(t, "ManuallyTriggered", issuing["reason"])
	assert.Equal(t, retryNow.Format(time.RFC3339), issuing["lastTransitionTime"])
}

func TestRetryCertificateFindsTheCertificateByHost(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("shop-prod", "www-tls", []string{"shop.example.com"}, certCondition("Ready", "False", "DoesNotExist")),
		certificateWithConditions("shop-prod", "www-redirect-1a2b3c4d-tls", []string{"www.shop.example.com"}, certCondition("Ready", "False", "DoesNotExist")),
	)

	var out bytes.Buffer
	require.NoError(t, retryCertificateIssuance(context.Background(), &out, dyn, "Shop.Example.com", retryNow))

	assert.Equal(t, "ManuallyTriggered", issuingCondition(t, dyn, "shop-prod", "www-tls")["reason"])
	assert.Nil(t, issuingCondition(t, dyn, "shop-prod", "www-redirect-1a2b3c4d-tls"))
}

func TestRetryCertificateRefuses(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("kipper-system", "platform-tls", []string{"console.example.com"}, certCondition("Ready", "True", "Ready")),
		certificateWithConditions("shop-prod", "a-tls", []string{"shared.example.com"}, certCondition("Ready", "False", "DoesNotExist")),
		certificateWithConditions("shop-test", "a-tls", []string{"shared.example.com"}, certCondition("Ready", "False", "DoesNotExist")),
	)

	tests := []struct {
		target string
		want   string
	}{
		{"kipper-system/platform-tls", "already valid"},
		{"console.example.com", "already valid"},
		{"shop-prod/missing-tls", `no certificate "missing-tls" in shop-prod`},
		{"nowhere.example.com", `no certificate covers "nowhere.example.com"`},
		{"shared.example.com", "shop-prod/a-tls, shop-test/a-tls"},
		{"shop-prod/", "namespace/name"},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			var out bytes.Buffer
			err := retryCertificateIssuance(context.Background(), &out, dyn, tt.target, retryNow)
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.want)
		})
	}
	assert.Nil(t, issuingCondition(t, dyn, "kipper-system", "platform-tls"), "a valid certificate is left alone")
}

func TestRetryCertificateKeepsARequestThatChangedMeanwhile(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("shop-prod", "www-tls", []string{"shop.example.com"},
			certCondition("Ready", "False", "DoesNotExist"), certCondition("Issuing", "True", "DoesNotExist")),
		certificateRequestObject("www-tls-1", "www-tls", "False", "Pending"),
	)
	var preconditions *metav1.Preconditions
	dyn.(*fake.FakeDynamicClient).PrependReactor("delete", "certificaterequests",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			preconditions = action.(k8stesting.DeleteActionImpl).DeleteOptions.Preconditions
			// The issuer finished the request after kip listed it.
			return true, nil, apierrors.NewConflict(certificateRequestGVR.GroupResource(), "www-tls-1", nil)
		})

	var out bytes.Buffer
	err := retryCertificateIssuance(context.Background(), &out, dyn, "shop-prod/www-tls", retryNow)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed while kip was retrying")

	require.NotNil(t, preconditions, "the delete must only remove the request kip inspected")
	require.NotNil(t, preconditions.UID)
	assert.Equal(t, "uid-www-tls-1", string(*preconditions.UID))
	require.NotNil(t, preconditions.ResourceVersion)
	assert.True(t, requestExists(t, dyn, "www-tls-1"))
}

func TestRetryCertificateTriggersWhenIssuanceStoppedDuringCleanup(t *testing.T) {
	dyn := retryClient(
		certificateWithConditions("shop-prod", "www-tls", []string{"shop.example.com"},
			certCondition("Ready", "False", "DoesNotExist"), certCondition("Issuing", "True", "DoesNotExist")),
		certificateRequestObject("www-tls-1", "www-tls", "False", "Failed"),
	)
	tracker := dyn.(*fake.FakeDynamicClient).Tracker()
	dyn.(*fake.FakeDynamicClient).PrependReactor("delete", "certificaterequests",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			// cert-manager records the failure and ends the issuance while
			// kip is removing the failed request.
			obj, err := tracker.Get(certificateGVR, "shop-prod", "www-tls")
			require.NoError(t, err)
			cert := obj.(*unstructured.Unstructured).DeepCopy()
			require.NoError(t, unstructured.SetNestedSlice(cert.Object, []interface{}{
				certCondition("Ready", "False", "DoesNotExist"), certCondition("Issuing", "False", "Failed"),
			}, "status", "conditions"))
			require.NoError(t, tracker.Update(certificateGVR, cert, "shop-prod"))
			return false, nil, nil
		})

	var out bytes.Buffer
	require.NoError(t, retryCertificateIssuance(context.Background(), &out, dyn, "shop-prod/www-tls", retryNow))

	assert.False(t, requestExists(t, dyn, "www-tls-1"))
	assert.Equal(t, "ManuallyTriggered", issuingCondition(t, dyn, "shop-prod", "www-tls")["reason"],
		"the decision to trigger is made on the certificate as it is after the cleanup")
}
