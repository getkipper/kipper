// Package nsowner resolves namespace ownership from the project label and
// project status. UID claims distinguish a namespace from a replacement with
// the same name. System namespaces always require a matching UID claim.
//
// For other namespaces, fallbackToLabel accepts an existing project named by
// the label even if its UID claims and legacy name records disagree. Older
// reconcilers can erase claims during status updates, so requiring claims
// immediately would interrupt access. This fallback also accepts forged labels.
//
// Retiring the fallback requires an explicit migration decision. Resolution
// checks only the labeled project, while cleanup checks competing claims with
// [ClaimedElsewhere]. Reconcile those checks or retire legacy name records
// before enforcing ownership records. The reconciler handles initial adoption.
package nsowner

import (
	"context"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/labels"
	"github.com/getkipper/kipper/controller/pkg/platform"
)

// Reader retrieves namespaces and the projects named by their labels.
type Reader interface {
	Get(ctx context.Context, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error
}

// Of returns the owning project under the package's compatibility policy.
// A nil reader, missing namespace, missing label or project, or insufficient
// ownership evidence returns ok=false. Other read failures return an error.
func Of(ctx context.Context, reader Reader, namespace string) (project string, ok bool, err error) {
	if reader == nil {
		return "", false, nil
	}

	var ns corev1.Namespace
	if err := reader.Get(ctx, types.NamespacedName{Name: namespace}, &ns); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading namespace %s: %w", namespace, err)
	}
	return OfNamespace(ctx, reader, &ns)
}

// OfNamespace applies [Of] to a namespace the caller already read, saving
// a lookup. A nil namespace returns ok=false without an error.
func OfNamespace(ctx context.Context, reader Reader, ns *corev1.Namespace) (project string, ok bool, err error) {
	if reader == nil || ns == nil {
		return "", false, nil
	}

	candidate := ns.Labels[labels.Project]
	if candidate == "" {
		return "", false, nil
	}

	var p kipperv1.Project
	if err := reader.Get(ctx, types.NamespacedName{Name: candidate}, &p); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("reading project %s: %w", candidate, err)
	}

	if HoldsObject(p.Status, ns.Name, ns.UID) {
		return candidate, true, nil
	}
	if fallbackToLabel && !platform.IsSystemNamespace(ns.Name) {
		return candidate, true, nil
	}
	return "", false, nil
}

// HoldsObject reports whether the project recorded a claim for this name
// and UID. For non-system namespaces, a legacy name record also counts if
// no UID claim exists for that name. This distinguishes recreated namespaces.
func HoldsObject(status kipperv1.ProjectStatus, namespace string, uid types.UID) bool {
	if Claimed(status.NamespaceClaims, namespace, uid) {
		return true
	}
	if platform.IsSystemNamespace(namespace) {
		return false
	}
	for _, claim := range status.NamespaceClaims {
		if claim.Name == namespace {
			return false
		}
	}
	return slices.Contains(status.Namespaces, namespace)
}

// ClaimedElsewhere checks other projects' claims for the exact namespace UID.
// Cleanup uses it to protect a current holder from another project's legacy
// name record. Resolution does not perform this cross-project check: before
// removing the label fallback, either add the check there or retire legacy
// name records once UID claims are complete.
func ClaimedElsewhere(projects []kipperv1.Project, self, namespace string, uid types.UID) bool {
	for i := range projects {
		if projects[i].Name == self {
			continue
		}
		if Claimed(projects[i].Status.NamespaceClaims, namespace, uid) {
			return true
		}
	}
	return false
}

// EverHeld accepts an exact UID claim. For non-system namespaces it also
// accepts a legacy name record, even after the namespace was recreated.
// Cleanup must check the project label and [ClaimedElsewhere] as well to
// protect the current owner.
func EverHeld(status kipperv1.ProjectStatus, namespace string, uid types.UID) bool {
	if Claimed(status.NamespaceClaims, namespace, uid) {
		return true
	}
	return !platform.IsSystemNamespace(namespace) && slices.Contains(status.Namespaces, namespace)
}

// Claimed reports whether a single claim matches both the name and UID.
// Resolution and cleanup share this independently testable rule so they
// can rely on UID claims alone once the compatibility fallback is retired.
func Claimed(claims []kipperv1.NamespaceClaim, namespace string, uid types.UID) bool {
	for _, claim := range claims {
		if claim.Name == namespace && claim.UID == uid {
			return true
		}
	}
	return false
}

// fallbackToLabel preserves access while ownership records are populated.
// Removing it would deny access where both records are missing. Migration
// must also address the cross-project check described by ClaimedElsewhere.
const fallbackToLabel = true

// OwnsNamespace checks ownership using [OfNamespace] and propagates read errors.
func OwnsNamespace(ctx context.Context, reader Reader, project string, ns *corev1.Namespace) (bool, error) {
	owner, ok, err := OfNamespace(ctx, reader, ns)
	if err != nil || !ok {
		return false, err
	}
	return owner == project, nil
}

// Owns checks whether [Of] identifies the given project as the owner.
// It returns false for unresolved ownership and propagates read errors.
func Owns(ctx context.Context, reader Reader, project, namespace string) (bool, error) {
	owner, ok, err := Of(ctx, reader, namespace)
	if err != nil || !ok {
		return false, err
	}
	return owner == project, nil
}
