package twofa

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const factorSelector = "kipper.run/twofa=true"

// Factor contains the enrollment metadata kip reads from records managed by
// console-api.
type Factor struct {
	Email   string `json:"email"`
	Subject string `json:"subject"`
	State   string `json:"state"`
}

// Active reports whether the factor was confirmed with a code from the device.
func (f Factor) Active() bool { return f.State == "active" }

func list(ctx context.Context, clientset kubernetes.Interface) ([]corev1.Secret, error) {
	secrets, err := clientset.CoreV1().Secrets(Namespace).List(ctx, metav1.ListOptions{LabelSelector: factorSelector})
	if err != nil {
		return nil, fmt.Errorf("listing 2FA factors: %w", err)
	}
	return secrets.Items, nil
}

func read(secret *corev1.Secret) (Factor, bool) {
	var f Factor
	return f, json.Unmarshal(secret.Data["factor"], &f) == nil
}

// Factors returns all decodable factor records, including pending enrollments.
func Factors(ctx context.Context, clientset kubernetes.Interface) ([]Factor, error) {
	secrets, err := list(ctx, clientset)
	if err != nil {
		return nil, err
	}
	factors := make([]Factor, 0, len(secrets))
	for i := range secrets {
		if f, ok := read(&secrets[i]); ok {
			factors = append(factors, f)
		}
	}
	return factors, nil
}

// RemoveFactors deletes factors matching the email (ignoring case) or a
// nonempty token subject. Local and single sign-on accounts can share an
// address, and the subject still matches after an address change. The count
// includes matches already deleted and reflects partial progress on error.
func RemoveFactors(ctx context.Context, clientset kubernetes.Interface, email, subject string) (int, error) {
	secrets, err := list(ctx, clientset)
	if err != nil {
		return 0, err
	}
	removed := 0
	for i := range secrets {
		f, ok := read(&secrets[i])
		if !ok || (!strings.EqualFold(f.Email, email) && (subject == "" || f.Subject != subject)) {
			continue
		}
		err := clientset.CoreV1().Secrets(Namespace).Delete(ctx, secrets[i].Name, metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return removed, fmt.Errorf("removing a 2FA factor: %w", err)
		}
		removed++
	}
	return removed, nil
}
