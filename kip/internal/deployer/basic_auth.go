package deployer

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"

	"github.com/getkipper/kipper/controller/pkg/appowner"
	"github.com/getkipper/kipper/controller/pkg/basicauth"
	"github.com/getkipper/kipper/controller/pkg/labels"
)

// BasicAuthUsers returns the route's basic auth setting and stored usernames in
// file order, even when basic auth is off. A missing Secret returns nil users.
// An unsupported Secret format returns enabled with an error wrapping
// basicauth.ErrUnmanagedShape. Other read failures return an error.
func (d *Deployer) BasicAuthUsers(ctx context.Context, namespace, name string) (enabled bool, users []string, err error) {
	app, err := d.Dynamic.Resource(AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, nil, fmt.Errorf("reading app %q: %w", name, err)
	}
	enabled, _, _ = unstructured.NestedBool(app.Object, "spec", "route", "basicAuth")
	secret, err := d.Client.CoreV1().Secrets(namespace).Get(ctx, basicauth.SecretName(name), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		return enabled, nil, nil
	case err != nil:
		return false, nil, fmt.Errorf("reading the basic-auth users: %w", err)
	}
	htpasswd, err := basicauth.Htpasswd(secret)
	if err != nil {
		return enabled, nil, err
	}
	return enabled, basicauth.Usernames(htpasswd), nil
}

// PutBasicAuthUser stores username with a bcrypt hash of password, then turns
// basic auth on for the app's route. replaced reports whether the user already
// existed. Existing entries for that user are replaced with the new hash.
// The app must have a route, and credentials must pass basicauth validation.
// Unsupported Secret formats return an error wrapping basicauth.ErrUnmanagedShape.
// If enabling basic auth fails after saving, the saved user remains and the
// returned error reports the partial success. A nonempty expectUID requires the
// App to match the caller's earlier read before any writes. An App being deleted
// or a Secret owned by another App is rejected. New Secrets belong to the App.
// Existing Secrets are adopted only when labeled for Kipper and this app and
// unowned or owned exclusively by this App.
func (d *Deployer) PutBasicAuthUser(ctx context.Context, namespace, name, username, password string, expectUID types.UID) (replaced bool, err error) {
	if err := basicauth.ValidateUsername(username); err != nil {
		return false, err
	}
	if err := basicauth.ValidatePassword(password); err != nil {
		return false, err
	}
	app, err := d.Dynamic.Resource(AppGVR).Namespace(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("reading app %q: %w", name, err)
	}
	if _, found, _ := unstructured.NestedMap(app.Object, "spec", "route"); !found {
		return false, fmt.Errorf("app %q has no route to protect. Add one with kip app route set", name)
	}
	if app.GetDeletionTimestamp() != nil {
		return false, fmt.Errorf("app %q is being deleted", name)
	}
	if expectUID != "" && app.GetUID() != expectUID {
		return false, fmt.Errorf("app %q was deleted and created again since it was read, so nothing was changed. Run the command again", name)
	}
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	if err != nil {
		return false, fmt.Errorf("hashing the password: %w", err)
	}

	// App ownership lets garbage collection delete these users with the App,
	// so a replacement App with the same name starts without them.
	var owners []metav1.OwnerReference
	owner := appowner.Reference(app.GetAPIVersion(), name, app.GetUID())
	if app.GetUID() != "" {
		owners = []metav1.OwnerReference{owner}
	}

	secrets := d.Client.CoreV1().Secrets(namespace)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := secrets.Get(ctx, basicauth.SecretName(name), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			replaced = false
			_, err = secrets.Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:            basicauth.SecretName(name),
					Namespace:       namespace,
					Labels:          map[string]string{"app": name, labels.ManagedBy: labels.Kipper},
					OwnerReferences: owners,
				},
				Data: map[string][]byte{basicauth.UsersKey: []byte(username + ":" + string(hash) + "\n")},
			}, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(err) {
				return apierrors.NewConflict(corev1.Resource("secrets"), basicauth.SecretName(name), err)
			}
			return err
		}
		if err != nil {
			return err
		}
		current, err := basicauth.Htpasswd(secret)
		if err != nil {
			return err
		}
		// Require Kipper labels for adoption, as the reconciler does, to preserve
		// ownership of manually created Secrets and those managed by other controllers.
		switch {
		case appowner.OwnedByAnotherApp(secret.OwnerReferences, app.GetUID()):
			return fmt.Errorf("secret %s is owned by another app, usually an earlier app with this name that is being deleted. Try again once it is gone", secret.Name)
		case owners != nil && secret.Labels["app"] == name && secret.Labels[labels.ManagedBy] == labels.Kipper:
			if refs, ok := appowner.Take(secret.OwnerReferences, owner); ok {
				secret.OwnerReferences = refs
			}
		}
		var updated string
		updated, replaced = basicauth.Put(current, username, string(hash))
		if secret.Data == nil {
			secret.Data = map[string][]byte{}
		}
		secret.Data[basicauth.UsersKey] = []byte(updated)
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		return err
	})
	if err != nil {
		return false, fmt.Errorf("saving the basic-auth users: %w", err)
	}
	if err := d.enableBasicAuth(ctx, namespace, name, app.GetUID()); err != nil {
		if errors.Is(err, errAppCreatedAgain) {
			return replaced, fmt.Errorf("app %q was deleted and created again while %s was being saved, so basic auth was not turned on. Add the user again", name, username)
		}
		return replaced, fmt.Errorf("%s is saved, but turning basic auth on failed, so the route is unchanged. Run the command again: %w", username, err)
	}
	return replaced, nil
}

// RemoveBasicAuthUser removes username and returns the users that remain.
// The current basic auth setting is preserved. If it is on, removing the last
// user locks the route until a user is added or DisableBasicAuth turns it off.
// Remaining users are returned in file order, or nil when none remain.
// A missing user or Secret returns an error. Unsupported Secret formats return
// an error wrapping basicauth.ErrUnmanagedShape.
func (d *Deployer) RemoveBasicAuthUser(ctx context.Context, namespace, name, username string) (remaining []string, err error) {
	secrets := d.Client.CoreV1().Secrets(namespace)
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		secret, err := secrets.Get(ctx, basicauth.SecretName(name), metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("app %q has no basic-auth users", name)
		}
		if err != nil {
			return fmt.Errorf("reading the basic-auth users: %w", err)
		}
		current, err := basicauth.Htpasswd(secret)
		if err != nil {
			return err
		}
		updated, found := basicauth.Remove(current, username)
		if !found {
			if users := basicauth.Usernames(current); len(users) > 0 {
				for i, u := range users {
					users[i] = basicauth.Printable(u)
				}
				return fmt.Errorf("app %q has no basic-auth user %q. Its users are %s", name, username, strings.Join(users, ", "))
			}
			return fmt.Errorf("app %q has no basic-auth users", name)
		}
		remaining = basicauth.Usernames(updated)
		if len(remaining) == 0 {
			rv := secret.ResourceVersion
			err := secrets.Delete(ctx, secret.Name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{ResourceVersion: &rv}})
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}
		secret.Data[basicauth.UsersKey] = []byte(updated)
		_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		return err
	})
	return remaining, err
}

// ErrBasicAuthTurnedOn is returned by an unconfirmed DisableBasicAuth that
// found basic auth on. Nothing is changed.
var ErrBasicAuthTurnedOn = errors.New("basic auth is on, so turning it off needs a confirmation")

// DisableBasicAuth turns basic auth off for the app's route, then deletes the
// previously read users Secret, regardless of format. A missing Secret needs
// no deletion. The App must still exist and pass the checks below.
// wasOn reports the basic auth setting from the last App read. If confirmed is
// false and basic auth is on, ErrBasicAuthTurnedOn is returned without changes,
// so skipping confirmation based on an earlier read cannot make the route public.
// A nonempty expectUID requires the App to match the caller's earlier read
// before any writes. If disabling fails, the Secret is preserved.
// A replacement Secret or changes to its type or data prevent deletion.
// Metadata-only changes are retried. If deletion fails, basic auth stays off
// and the error reports that the stored users remain.
func (d *Deployer) DisableBasicAuth(ctx context.Context, namespace, name string, confirmed bool, expectUID types.UID) (wasOn bool, err error) {
	secrets := d.Client.CoreV1().Secrets(namespace)
	stored, err := secrets.Get(ctx, basicauth.SecretName(name), metav1.GetOptions{})
	switch {
	case apierrors.IsNotFound(err):
		stored = nil
	case err != nil:
		return false, fmt.Errorf("reading the basic auth users: %w", err)
	}
	_, err = d.updateApp(ctx, namespace, name, func(app *unstructured.Unstructured) error {
		if expectUID != "" && app.GetUID() != expectUID {
			return fmt.Errorf("app %q was deleted and created again since it was read, so nothing was changed. Run the command again", name)
		}
		wasOn, _, _ = unstructured.NestedBool(app.Object, "spec", "route", "basicAuth")
		if wasOn && !confirmed {
			return ErrBasicAuthTurnedOn
		}
		// Manifest conversion omits basicAuth: false, including after export.
		// Removing the field avoids a later kip apply requiring --force to clear it.
		unstructured.RemoveNestedField(app.Object, "spec", "route", "basicAuth")
		return nil
	})
	if err != nil || stored == nil {
		// A Secret created after the read belongs to a concurrent add.
		return wasOn, err
	}
	err = basicauth.DeleteIfUnchanged(ctx, secrets, stored)
	switch {
	case err == nil, apierrors.IsNotFound(err):
		return wasOn, nil
	case apierrors.IsConflict(err):
		return wasOn, fmt.Errorf("basic auth is off, but its users changed while it was being turned off, so they were kept. Check them with kip app route basic-auth list")
	default:
		return wasOn, fmt.Errorf("basic auth is off, but its stored users could not be deleted. They can sign in again when basic auth is turned on: %w", err)
	}
}

// errAppCreatedAgain reports that the App changed identity during an add, so
// the saved user belongs to an App that no longer exists.
var errAppCreatedAgain = errors.New("app was created again")

func (d *Deployer) enableBasicAuth(ctx context.Context, namespace, name string, uid types.UID) error {
	_, err := d.updateApp(ctx, namespace, name, func(app *unstructured.Unstructured) error {
		if app.GetUID() != uid {
			return errAppCreatedAgain
		}
		if _, found, _ := unstructured.NestedMap(app.Object, "spec", "route"); !found {
			return fmt.Errorf("app %q has no route to protect. Add one with kip app route set", name)
		}
		return unstructured.SetNestedField(app.Object, true, "spec", "route", "basicAuth")
	})
	return err
}
