// Package uisessions lets console-api and kip revoke service UI sessions by
// deleting their Kubernetes Secrets.
package uisessions

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// Namespace holds one Secret per service UI session.
	Namespace = "kipper-system"
	// SubjectLabel stores the hash of the account's Dex subject.
	SubjectLabel = "kipper.run/ui-session-sub"
	// EmailLabel stores the hash of the account's email address.
	EmailLabel = "kipper.run/ui-session-email"
)

// Hash returns the first 32 hexadecimal digits of the SHA-256 digest for use
// as a label value. Use the exact email capitalization Dex reports.
func Hash(v string) string {
	sum := sha256.Sum256([]byte(v))
	return hex.EncodeToString(sum[:])[:32]
}

// DeleteFor revokes service UI sessions matching any nonempty subject or
// email. Cached sessions can remain valid in console-api for up to 30 seconds.
func DeleteFor(ctx context.Context, cs kubernetes.Interface, namespace string, subjectsOrEmails ...string) error {
	for _, account := range subjectsOrEmails {
		if account == "" {
			continue
		}
		for _, label := range []string{SubjectLabel, EmailLabel} {
			if err := DeleteMatching(ctx, cs, namespace, label+"="+Hash(account)); err != nil {
				return err
			}
		}
	}
	return nil
}

// DeleteMatching deletes every Secret matching the selector in namespace. It
// lists Secrets first because console-api lacks collection deletion
// permissions. An empty selector matches all Secrets.
func DeleteMatching(ctx context.Context, cs kubernetes.Interface, namespace, selector string) error {
	secrets := cs.CoreV1().Secrets(namespace)
	list, err := secrets.List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return fmt.Errorf("listing the service sessions: %w", err)
	}
	for i := range list.Items {
		if err := secrets.Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("ending the service session %s: %w", list.Items[i].Name, err)
		}
	}
	return nil
}
