package cmd

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/spf13/cobra"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
)

var certificateRequestGVR = schema.GroupVersionResource{
	Group:    "cert-manager.io",
	Version:  "v1",
	Resource: "certificaterequests",
}

var certRetryCmd = &cobra.Command{
	Use:   "retry <namespace/name | hostname>",
	Short: "Retry issuing a certificate that is not ready",
	Long: `Starts a fresh Let's Encrypt order for a certificate that is not ready.

Specify the certificate as namespace/name, as shown by kip cert list, or use a
hostname it covers. kip removes its pending and failed requests, along with
their orders and challenges, so cert-manager can start a new order immediately
without waiting for its retry delay.

Fix the cause of the first failure before retrying, usually a DNS record that
points elsewhere. kip refuses to retry a certificate that is already valid
because renewing it early counts toward Let's Encrypt's weekly limit for the
same hostnames.`,
	Args: cobra.ExactArgs(1),
	RunE: runCertRetry,
}

func init() {
	certCmd.AddCommand(certRetryCmd)
}

func runCertRetry(cmd *cobra.Command, args []string) error {
	_, k8sClient, err := loadCurrentCluster()
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	return retryCertificateIssuance(ctx, os.Stdout, k8sClient.Dynamic(), args[0], time.Now())
}

// retryCertificateIssuance retries a certificate selected by namespace/name or
// a hostname listed on exactly one certificate, refusing certificates already ready.
// It deletes unfinished CertificateRequests, then rereads the certificate and
// sets Issuing to True using cert-manager's manual renewal reason when issuance
// is inactive, bypassing the failure backoff.
// A conflicting delete or status update returns an error asking for another run.
// Earlier deletions remain in effect.
func retryCertificateIssuance(ctx context.Context, out io.Writer, dyn dynamic.Interface, target string, now time.Time) error {
	cert, err := findCertificate(ctx, dyn, target)
	if err != nil {
		return err
	}
	namespace, name := cert.GetNamespace(), cert.GetName()
	if isCertReady(*cert) {
		return fmt.Errorf("certificate %s/%s is already valid, so there is nothing to retry", namespace, name)
	}

	removed, err := removeUnfinishedRequests(ctx, out, dyn, namespace, name)
	if err != nil {
		return err
	}

	// cert-manager keeps working while the requests are removed, so the
	// trigger decision must use the certificate's current status.
	cert, err = dyn.Resource(certificateGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("reading certificate %s/%s: %w", namespace, name, err)
	}
	if isCertReady(*cert) {
		say(out, "  ✔  %s/%s became valid while kip was retrying it.\n\n", namespace, name)
		return nil
	}
	if conditionStatus(*cert, "Issuing") != "True" {
		if err := triggerIssuance(ctx, dyn, cert, now); err != nil {
			return err
		}
		say(out, "  ✔  Asked cert-manager to issue %s/%s now.\n", namespace, name)
	} else if removed == 0 {
		say(out, "  Issuance of %s/%s is already underway with no unfinished request.\n", namespace, name)
		say(out, "  Run kip cert list in a minute or two to check its status.\n")
		return nil
	}

	say(out, "\n  cert-manager now starts a new order for %s/%s. It usually completes within a minute or two.\n", namespace, name)
	say(out, "  Run kip cert list to follow its progress.\n\n")
	return nil
}

// removeUnfinishedRequests deletes unfinished CertificateRequests controlled by
// the named certificate and returns the number deleted, including on error.
// Each deletion requires the listed UID and resource version, so a request
// that completes in the meantime is preserved and a conflict stops cleanup.
func removeUnfinishedRequests(ctx context.Context, out io.Writer, dyn dynamic.Interface, namespace, name string) (int, error) {
	requests, err := dyn.Resource(certificateRequestGVR).Namespace(namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return 0, fmt.Errorf("listing certificate requests in %s: %w", namespace, err)
	}
	removed := 0
	for _, request := range requests.Items {
		if !requestedBy(request, name) || conditionStatus(request, "Ready") == "True" {
			continue
		}
		uid, version := request.GetUID(), request.GetResourceVersion()
		err := dyn.Resource(certificateRequestGVR).Namespace(namespace).Delete(ctx, request.GetName(), metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &version},
		})
		switch {
		case apierrors.IsNotFound(err):
			continue
		case apierrors.IsConflict(err):
			return removed, changedWhileRetrying("certificate request", namespace, request.GetName())
		case err != nil:
			return removed, fmt.Errorf("removing certificate request %s/%s: %w", namespace, request.GetName(), err)
		}
		removed++
		say(out, "  ✔  Removed request %s, which was %s.\n", request.GetName(), requestState(request))
	}
	return removed, nil
}

func changedWhileRetrying(kind, namespace, name string) error {
	return fmt.Errorf("%s %s/%s changed while kip was retrying, so this operation left it unchanged. Run kip cert retry again", kind, namespace, name)
}

// findCertificate resolves target to one Certificate by namespace/name or by a
// case-insensitive match in spec.dnsNames across all namespaces. Hostname targets
// may have a trailing dot. Missing or ambiguous matches return an error.
func findCertificate(ctx context.Context, dyn dynamic.Interface, target string) (*unstructured.Unstructured, error) {
	if namespace, name, ok := strings.Cut(target, "/"); ok {
		if namespace == "" || name == "" {
			return nil, fmt.Errorf("%q must use namespace/name. Run kip cert list to find both", target)
		}
		cert, err := dyn.Resource(certificateGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("no certificate %q in %s. Run kip cert list to see the certificates on this cluster", name, namespace)
		}
		if err != nil {
			return nil, fmt.Errorf("reading certificate %s: %w", target, err)
		}
		return cert, nil
	}

	host := strings.ToLower(strings.TrimSuffix(target, "."))
	certs, err := dyn.Resource(certificateGVR).Namespace("").List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("listing certificates: %w", err)
	}
	var matches []unstructured.Unstructured
	for _, cert := range certs.Items {
		hosts, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
		for _, h := range hosts {
			if strings.EqualFold(h, host) {
				matches = append(matches, cert)
				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("no certificate covers %q. Run kip cert list to see the certificates on this cluster", host)
	case 1:
		return &matches[0], nil
	}
	names := make([]string, len(matches))
	for i, cert := range matches {
		names[i] = cert.GetNamespace() + "/" + cert.GetName()
	}
	sort.Strings(names)
	return nil, fmt.Errorf("%q is covered by more than one certificate (%s). Specify one as namespace/name",
		host, strings.Join(names, ", "))
}

// requestedBy matches the controller reference's kind and name to a Certificate.
func requestedBy(request unstructured.Unstructured, name string) bool {
	ref := metav1.GetControllerOf(&request)
	return ref != nil && ref.Kind == "Certificate" && ref.Name == name
}

func conditionStatus(obj unstructured.Unstructured, kind string) string {
	if c := findCondition(obj, kind); c != nil {
		status, _ := c["status"].(string)
		return status
	}
	return ""
}

func findCondition(obj unstructured.Unstructured, kind string) map[string]interface{} {
	conditions, _, _ := unstructured.NestedSlice(obj.Object, "status", "conditions")
	for _, value := range conditions {
		if c, ok := value.(map[string]interface{}); ok && c["type"] == kind {
			return c
		}
	}
	return nil
}

func requestState(request unstructured.Unstructured) string {
	if reason, _ := findCondition(request, "Ready")["reason"].(string); reason != "" {
		return strings.ToLower(reason)
	}
	return "not ready"
}

// triggerIssuance sets the certificate's Issuing condition to True with the
// reason cert-manager's manual renewal uses, which makes cert-manager start
// an issuance without waiting for its retry delay.
func triggerIssuance(ctx context.Context, dyn dynamic.Interface, cert *unstructured.Unstructured, now time.Time) error {
	issuing := map[string]interface{}{
		"type":               "Issuing",
		"status":             "True",
		"reason":             "ManuallyTriggered",
		"message":            "Certificate re-issuance manually triggered",
		"lastTransitionTime": now.UTC().Format(time.RFC3339),
		"observedGeneration": cert.GetGeneration(),
	}
	conditions, _, _ := unstructured.NestedSlice(cert.Object, "status", "conditions")
	kept := make([]interface{}, 0, len(conditions)+1)
	for _, value := range conditions {
		if c, ok := value.(map[string]interface{}); ok && c["type"] == "Issuing" {
			continue
		}
		kept = append(kept, value)
	}
	kept = append(kept, issuing)
	updated := cert.DeepCopy()
	if err := unstructured.SetNestedSlice(updated.Object, kept, "status", "conditions"); err != nil {
		return fmt.Errorf("building the Issuing condition: %w", err)
	}
	_, err := dyn.Resource(certificateGVR).Namespace(cert.GetNamespace()).UpdateStatus(ctx, updated, metav1.UpdateOptions{})
	if apierrors.IsConflict(err) {
		return changedWhileRetrying("certificate", cert.GetNamespace(), cert.GetName())
	}
	if err != nil {
		return fmt.Errorf("asking cert-manager to issue %s/%s: %w", cert.GetNamespace(), cert.GetName(), err)
	}
	return nil
}
