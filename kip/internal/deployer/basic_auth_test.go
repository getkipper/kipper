package deployer

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/crypto/bcrypt"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/basicauth"
)

func routedSpec() map[string]interface{} {
	return map[string]interface{}{"image": "web:1", "port": int64(8080), "route": map[string]interface{}{"host": "docs.example.com"}}
}

func basicAuthFlag(t *testing.T, d *Deployer) bool {
	t.Helper()
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	on, _, _ := unstructured.NestedBool(app.Object, "spec", "route", "basicAuth")
	return on
}

func mustPut(t *testing.T, d *Deployer, ctx context.Context, username, password string) {
	t.Helper()
	_, err := d.PutBasicAuthUser(ctx, "default", "api", username, password, "")
	require.NoError(t, err)
}

func TestPutBasicAuthUserStoresAHashAndTurnsTheGateOn(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())

	replaced, err := d.PutBasicAuthUser(context.Background(), "default", "api", "ana", "pass-one", "")

	require.NoError(t, err)
	assert.False(t, replaced)
	secret, err := d.Client.CoreV1().Secrets("default").Get(context.Background(), "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "kipper", secret.Labels["app.kubernetes.io/managed-by"])
	name, hash, _ := strings.Cut(strings.TrimSpace(string(secret.Data["users"])), ":")
	assert.Equal(t, "ana", name)
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(hash), []byte("pass-one")))
	on := basicAuthFlag(t, d)
	assert.True(t, on)
}

func TestPutBasicAuthUserChangesAnExistingPassword(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	_, err := d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-one", "")
	require.NoError(t, err)
	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ben", "pass-two", "")
	require.NoError(t, err)

	replaced, err := d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-three", "")

	require.NoError(t, err)
	assert.True(t, replaced)
	_, users, err := d.BasicAuthUsers(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, []string{"ana", "ben"}, users)
	secret, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	_, hash, _ := strings.Cut(strings.Split(string(secret.Data["users"]), "\n")[0], ":")
	assert.NoError(t, bcrypt.CompareHashAndPassword([]byte(hash), []byte("pass-three")))
}

func TestPutBasicAuthUserNeedsARoute(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, map[string]interface{}{"image": "web:1", "port": int64(8080)})

	_, err := d.PutBasicAuthUser(context.Background(), "default", "api", "ana", "pass-one", "")

	require.ErrorContains(t, err, "kip app route set")
	_, err = d.Client.CoreV1().Secrets("default").Get(context.Background(), "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestPutBasicAuthUserRefusesABadUsernameOrEmptyPassword(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()

	_, err := d.PutBasicAuthUser(ctx, "default", "api", "ana:x", "pass-one", "")
	assert.Error(t, err)
	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ana", "", "")
	assert.Error(t, err)
	on := basicAuthFlag(t, d)
	assert.False(t, on)
}

func TestRemoveBasicAuthUserKeepsTheOthers(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")
	mustPut(t, d, ctx, "ben", "pass-two")

	remaining, err := d.RemoveBasicAuthUser(ctx, "default", "api", "ana")

	require.NoError(t, err)
	assert.Equal(t, []string{"ben"}, remaining)
	enabled, users, err := d.BasicAuthUsers(ctx, "default", "api")
	require.NoError(t, err)
	assert.True(t, enabled)
	assert.Equal(t, []string{"ben"}, users)
}

func TestRemovingTheLastBasicAuthUserKeepsTheGateOn(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")

	remaining, err := d.RemoveBasicAuthUser(ctx, "default", "api", "ana")

	require.NoError(t, err)
	assert.Empty(t, remaining)
	on := basicAuthFlag(t, d)
	assert.True(t, on, "the route must stay locked rather than turn public")
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestRemoveBasicAuthUserReportsAnUnknownUser(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")

	_, err := d.RemoveBasicAuthUser(ctx, "default", "api", "ben")
	require.ErrorContains(t, err, "ben")

	_, err = d.RemoveBasicAuthUser(ctx, "default", "other", "ana")
	assert.Error(t, err)
}

func TestDisableBasicAuthTurnsTheGateOffAndDeletesTheUsers(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")

	require.NoError(t, disableConfirmed(ctx, d))

	on := basicAuthFlag(t, d)
	assert.False(t, on)
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err)
	_, stored, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "route", "basicAuth")
	assert.False(t, stored, "a stored false would block kip apply, which never writes basicAuth: false")
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	enabled, users, err := d.BasicAuthUsers(ctx, "default", "api")
	require.NoError(t, err)
	assert.False(t, enabled)
	assert.Empty(t, users)
}

func TestBasicAuthRefusesASecretKipperDidNotWrite(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	typed := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"username": []byte("ana"), "password": []byte("pass-one")},
	}
	_, err := d.Client.CoreV1().Secrets("default").Create(ctx, typed, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ben", "pass-two", "")
	require.ErrorContains(t, err, "kubernetes.io/basic-auth")
	_, err = d.RemoveBasicAuthUser(ctx, "default", "api", "ana")
	require.ErrorContains(t, err, "kubernetes.io/basic-auth")
	_, _, err = d.BasicAuthUsers(ctx, "default", "api")
	require.ErrorContains(t, err, "kubernetes.io/basic-auth")

	stored, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, typed.Data, stored.Data)
	assert.False(t, basicAuthFlag(t, d))

	require.NoError(t, disableConfirmed(ctx, d))
	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ben", "pass-two", "")
	assert.NoError(t, err, "turning basic auth off clears the way for Kipper's own Secret")
}

func TestPutBasicAuthUserRetriesASecretConflict(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	_, err := d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-one", "")
	require.NoError(t, err)
	conflicts := 1
	d.Client.(*fake.Clientset).PrependReactor("update", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if conflicts > 0 {
			conflicts--
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "api-basic-auth", assert.AnError)
		}
		return false, nil, nil
	})

	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ben", "pass-two", "")

	require.NoError(t, err)
	_, users, err := d.BasicAuthUsers(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, []string{"ana", "ben"}, users)
}

func TestRemovingTheLastUserDeletesOnlyTheVersionItRead(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	readVersion := "7"
	require.NoError(t, d.Client.(*fake.Clientset).Tracker().Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", ResourceVersion: readVersion},
		Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
	}))
	var preconditions *metav1.Preconditions
	d.Client.(*fake.Clientset).PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		preconditions = a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		return false, nil, nil
	})

	_, err := d.RemoveBasicAuthUser(ctx, "default", "api", "ana")

	require.NoError(t, err)
	require.NotNil(t, preconditions)
	require.NotNil(t, preconditions.ResourceVersion)
	assert.Equal(t, readVersion, *preconditions.ResourceVersion)
}

func TestPutBasicAuthUserRefusesAPasswordBcryptCannotHash(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	_, err := d.PutBasicAuthUser(context.Background(), "default", "api", "ana", strings.Repeat("a", 73), "")
	assert.ErrorContains(t, err, "72")
}

func TestPutBasicAuthUserRetriesWhenAnotherWriterCreatesTheSecretFirst(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	raced := false
	cs := d.Client.(*fake.Clientset)
	cs.PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		other := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default"},
			Data: map[string][]byte{"users": []byte("ben:hash-b\n")}}
		require.NoError(t, cs.Tracker().Add(other))
		return true, nil, apierrors.NewAlreadyExists(corev1.Resource("secrets"), "api-basic-auth")
	})

	mustPut(t, d, ctx, "ana", "pass-one")

	_, users, err := d.BasicAuthUsers(ctx, "default", "api")
	require.NoError(t, err)
	assert.Equal(t, []string{"ben", "ana"}, users)
}

func TestDisableBasicAuthSaysWhatHappenedWhenTheUsersCannotBeDeleted(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")
	d.Client.(*fake.Clientset).PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(corev1.Resource("secrets"), "api-basic-auth", assert.AnError)
	})

	_, err := d.DisableBasicAuth(ctx, "default", "api", true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "basic auth is off")
	assert.Contains(t, err.Error(), "could not be deleted")
	assert.False(t, basicAuthFlag(t, d))
}

func TestBasicAuthUsersReportsTheFlagForAnUnmanagedSecret(t *testing.T) {
	d, dyn := testDeployer()
	spec := routedSpec()
	spec["route"].(map[string]interface{})["basicAuth"] = true
	seedApp(t, dyn, spec)
	_, err := d.Client.CoreV1().Secrets("default").Create(context.Background(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default"},
		Type:       corev1.SecretTypeBasicAuth,
		Data:       map[string][]byte{"username": []byte("ana"), "password": []byte("p")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	enabled, _, err := d.BasicAuthUsers(context.Background(), "default", "api")

	assert.ErrorIs(t, err, basicauth.ErrUnmanagedShape)
	assert.True(t, enabled)
}

func TestDisableBasicAuthOnAnAppWithoutARouteDeletesLeftoverUsers(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, map[string]interface{}{"image": "web:1", "port": int64(8080)})
	ctx := context.Background()
	_, err := d.Client.CoreV1().Secrets("default").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default"},
		Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	require.NoError(t, disableConfirmed(ctx, d))

	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err)
	_, hasRoute, _ := unstructured.NestedMap(app.Object, "spec", "route")
	assert.False(t, hasRoute, "turning basic auth off must not create a route")
}

func disableConfirmed(ctx context.Context, d *Deployer) error {
	_, err := d.DisableBasicAuth(ctx, "default", "api", true, "")
	return err
}

func TestDisableBasicAuthKeepsAUserAddedWhileTheGateTurnsOff(t *testing.T) {
	d, dyn := testDeployer()
	spec := routedSpec()
	spec["route"].(map[string]interface{})["basicAuth"] = true
	seedApp(t, dyn, spec)
	ctx := context.Background()
	cs := d.Client.(*fake.Clientset)
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	require.NoError(t, cs.Tracker().Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", ResourceVersion: "7"},
		Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
	}))
	// Another writer adds ben as soon as the flag goes off.
	dyn.PrependReactor("update", "apps", func(k8stesting.Action) (bool, runtime.Object, error) {
		require.NoError(t, cs.Tracker().Update(secrets, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", ResourceVersion: "8"},
			Data:       map[string][]byte{"users": []byte("ana:hash-a\nben:hash-b\n")},
		}, "default"))
		return false, nil, nil
	})
	cs.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		current, err := cs.Tracker().Get(secrets, "default", "api-basic-auth")
		require.NoError(t, err)
		want := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		if want != nil && want.ResourceVersion != nil && *want.ResourceVersion != current.(*corev1.Secret).ResourceVersion {
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "api-basic-auth", assert.AnError)
		}
		return false, nil, nil
	})

	_, err := d.DisableBasicAuth(ctx, "default", "api", true, "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "changed")
	stored, err := cs.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err, "a user added meanwhile must not be deleted")
	assert.Contains(t, string(stored.Data["users"]), "ben:")
}

func TestDisableBasicAuthWithoutStoredUsersDeletesNothing(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	deletes := 0
	d.Client.(*fake.Clientset).PrependReactor("delete", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		deletes++
		return false, nil, nil
	})

	wasOn, err := d.DisableBasicAuth(context.Background(), "default", "api", false, "")

	require.NoError(t, err)
	assert.False(t, wasOn)
	assert.Zero(t, deletes, "a Secret created after the read belongs to a concurrent add")
}

func TestDisableBasicAuthUnconfirmedRefusesWhenTheGateIsOn(t *testing.T) {
	d, dyn := testDeployer()
	spec := routedSpec()
	spec["route"].(map[string]interface{})["basicAuth"] = true
	seedApp(t, dyn, spec)
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")

	_, err := d.DisableBasicAuth(ctx, "default", "api", false, "")

	require.ErrorIs(t, err, ErrBasicAuthTurnedOn)
	assert.True(t, basicAuthFlag(t, d), "nothing changes without a confirmation")
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.NoError(t, err)
}

func TestDisableBasicAuthReportsWhetherTheGateWasOn(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	mustPut(t, d, ctx, "ana", "pass-one")

	wasOn, err := d.DisableBasicAuth(ctx, "default", "api", true, "")

	require.NoError(t, err)
	assert.True(t, wasOn)
}

func setAppUID(t *testing.T, d *Deployer, uid string) {
	t.Helper()
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	app.SetUID(types.UID(uid))
	_, err = d.Dynamic.Resource(AppGVR).Namespace("default").Update(context.Background(), app, metav1.UpdateOptions{})
	require.NoError(t, err)
}

func TestPutBasicAuthUserMakesTheAppOwnItsUsers(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	setAppUID(t, d, "uid-1")
	ctx := context.Background()

	mustPut(t, d, ctx, "ana", "pass-one")

	secret, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, secret.OwnerReferences, 1, "deleting the app must delete its users, so a re-created app starts locked")
	assert.Equal(t, types.UID("uid-1"), secret.OwnerReferences[0].UID)
	assert.Equal(t, "App", secret.OwnerReferences[0].Kind)
}

func TestPutBasicAuthUserAdoptsAnUnownedSecret(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	setAppUID(t, d, "uid-1")
	ctx := context.Background()
	_, err := d.Client.CoreV1().Secrets("default").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default",
			Labels: map[string]string{"app": "api", "app.kubernetes.io/managed-by": "kipper"}},
		Data: map[string][]byte{"users": []byte("ana:hash-a\n")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	mustPut(t, d, ctx, "ben", "pass-two")

	secret, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	require.Len(t, secret.OwnerReferences, 1)
	assert.Equal(t, types.UID("uid-1"), secret.OwnerReferences[0].UID)
}

func TestPutBasicAuthUserLeavesOtherSecretsOwnersAlone(t *testing.T) {
	sealed := []metav1.OwnerReference{{APIVersion: "bitnami.com/v1alpha1", Kind: "SealedSecret", Name: "api-basic-auth", UID: "uid-sealed"}}
	for name, owners := range map[string][]metav1.OwnerReference{
		"a hand-written Secret stays unowned":       nil,
		"a Secret another controller manages stays": sealed,
	} {
		t.Run(name, func(t *testing.T) {
			d, dyn := testDeployer()
			seedApp(t, dyn, routedSpec())
			setAppUID(t, d, "uid-1")
			ctx := context.Background()
			_, err := d.Client.CoreV1().Secrets("default").Create(ctx, &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", OwnerReferences: owners},
				Data:       map[string][]byte{"users": []byte("ana:hash-a\n")},
			}, metav1.CreateOptions{})
			require.NoError(t, err)

			mustPut(t, d, ctx, "ben", "pass-two")

			secret, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
			require.NoError(t, err)
			assert.Equal(t, owners, secret.OwnerReferences)
			assert.Contains(t, string(secret.Data["users"]), "ben:")
		})
	}
}

func TestPutBasicAuthUserRefusesUsersOwnedByAnEarlierApp(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	setAppUID(t, d, "uid-2")
	ctx := context.Background()
	_, err := d.Client.CoreV1().Secrets("default").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{{APIVersion: "kipper.run/v1alpha1", Kind: "App", Name: "api", UID: "uid-1"}}},
		Data: map[string][]byte{"users": []byte("ana:hash-a\n")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ben", "pass-two", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "owned by")
	secret, err := d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "ana:hash-a\n", string(secret.Data["users"]))
}

func TestPutBasicAuthUserDoesNotLockAnAppCreatedAgainMeanwhile(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	setAppUID(t, d, "uid-1")
	ctx := context.Background()
	d.Client.(*fake.Clientset).PrependReactor("create", "secrets", func(k8stesting.Action) (bool, runtime.Object, error) {
		setAppUID(t, d, "uid-2")
		return false, nil, nil
	})

	_, err := d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-one", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "created again")
	assert.False(t, basicAuthFlag(t, d), "the new app must not be locked by a user saved for the old one")
}

func TestPutBasicAuthUserRefusesAnAppBeingDeleted(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	ctx := context.Background()
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err)
	now := metav1.Now()
	app.SetDeletionTimestamp(&now)
	_, err = d.Dynamic.Resource(AppGVR).Namespace("default").Update(ctx, app, metav1.UpdateOptions{})
	require.NoError(t, err)

	_, err = d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-one", "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "being deleted")
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestDisableBasicAuthIsNotStoppedByAMetadataChange(t *testing.T) {
	d, dyn := testDeployer()
	spec := routedSpec()
	spec["route"].(map[string]interface{})["basicAuth"] = true
	seedApp(t, dyn, spec)
	ctx := context.Background()
	cs := d.Client.(*fake.Clientset)
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	users := map[string][]byte{"users": []byte("ana:hash-a\n")}
	require.NoError(t, cs.Tracker().Add(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", ResourceVersion: "7"},
		Data:       users,
	}))
	// The reconciler adopts the Secret while the flag goes off: new version, same users.
	dyn.PrependReactor("update", "apps", func(k8stesting.Action) (bool, runtime.Object, error) {
		require.NoError(t, cs.Tracker().Update(secrets, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default", ResourceVersion: "8",
				OwnerReferences: []metav1.OwnerReference{{APIVersion: "kipper.run/v1alpha1", Kind: "App", Name: "api", UID: "uid-1"}}},
			Data: users,
		}, "default"))
		return false, nil, nil
	})
	cs.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		current, err := cs.Tracker().Get(secrets, "default", "api-basic-auth")
		require.NoError(t, err)
		want := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		if want != nil && want.ResourceVersion != nil && *want.ResourceVersion != current.(*corev1.Secret).ResourceVersion {
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "api-basic-auth", assert.AnError)
		}
		return false, nil, nil
	})

	_, err := d.DisableBasicAuth(ctx, "default", "api", true, "")

	require.NoError(t, err)
	_, err = cs.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err))
}

func TestPutBasicAuthUserRefusesAnAppCreatedAgainSinceTheCallerReadIt(t *testing.T) {
	d, dyn := testDeployer()
	seedApp(t, dyn, routedSpec())
	setAppUID(t, d, "uid-2")
	ctx := context.Background()

	_, err := d.PutBasicAuthUser(ctx, "default", "api", "ana", "pass-one", "uid-1")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "created again")
	assert.False(t, basicAuthFlag(t, d))
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "nothing is written for an app the operator did not start with")
}

func TestDisableBasicAuthRefusesAnAppCreatedAgainSinceTheCallerReadIt(t *testing.T) {
	d, dyn := testDeployer()
	spec := routedSpec()
	spec["route"].(map[string]interface{})["basicAuth"] = true
	seedApp(t, dyn, spec)
	setAppUID(t, d, "uid-2")
	ctx := context.Background()
	_, err := d.Client.CoreV1().Secrets("default").Create(ctx, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "api-basic-auth", Namespace: "default"},
		Data:       map[string][]byte{"users": []byte("ben:hash-b\n")},
	}, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = d.DisableBasicAuth(ctx, "default", "api", true, "uid-1")

	require.ErrorContains(t, err, "created again")
	assert.True(t, basicAuthFlag(t, d), "the app created again stays locked")
	_, err = d.Client.CoreV1().Secrets("default").Get(ctx, "api-basic-auth", metav1.GetOptions{})
	assert.NoError(t, err, "its users are kept")
}
