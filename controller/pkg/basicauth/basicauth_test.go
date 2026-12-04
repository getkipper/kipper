package basicauth

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestUsernamesListsEntriesInFileOrder(t *testing.T) {
	assert.Equal(t, []string{"ana", "ben"}, Usernames("ana:$2a$10$x\n\n  ben:$2a$10$y  \nbroken-line\n"))
	assert.Empty(t, Usernames(""))
}

func TestPutAppendsANewUser(t *testing.T) {
	got, replaced := Put("ana:hash-a\n", "ben", "hash-b")
	assert.Equal(t, "ana:hash-a\nben:hash-b\n", got)
	assert.False(t, replaced)
}

func TestPutReplacesAnExistingUserInPlace(t *testing.T) {
	got, replaced := Put("ana:old\nben:hash-b\n", "ana", "new")
	assert.Equal(t, "ana:new\nben:hash-b\n", got)
	assert.True(t, replaced)
}

func TestPutStartsAnEmptyList(t *testing.T) {
	got, replaced := Put("", "ana", "hash-a")
	assert.Equal(t, "ana:hash-a\n", got)
	assert.False(t, replaced)
}

func TestRemoveDropsOnlyTheNamedUser(t *testing.T) {
	got, found := Remove("ana:hash-a\nben:hash-b\n", "ana")
	assert.Equal(t, "ben:hash-b\n", got)
	assert.True(t, found)
}

func TestRemoveOfTheLastUserLeavesAnEmptyList(t *testing.T) {
	got, found := Remove("ana:hash-a\n", "ana")
	assert.Equal(t, "", got)
	assert.True(t, found)
	assert.Empty(t, Usernames(got))
}

func TestRemoveReportsAMissingUser(t *testing.T) {
	got, found := Remove("ana:hash-a\n", "ben")
	assert.Equal(t, "ana:hash-a\n", got)
	assert.False(t, found)
}

func TestValidateUsername(t *testing.T) {
	assert.NoError(t, ValidateUsername("ana"))
	assert.NoError(t, ValidateUsername("ana.lopez@example.com"))
	for _, bad := range []string{"", "ana:lopez", "ana lopez", "ana\nben", "ana\t"} {
		assert.Error(t, ValidateUsername(bad), "%q", bad)
	}
}

func TestSecretName(t *testing.T) {
	assert.Equal(t, "docs-basic-auth", SecretName("docs"))
}

func TestAppNameReadsTheAppFromAUsersSecretName(t *testing.T) {
	for secret, want := range map[string]string{"docs-basic-auth": "docs", "docs-basic-auth-basic-auth": "docs-basic-auth"} {
		got, ok := AppName(secret)
		assert.True(t, ok, secret)
		assert.Equal(t, want, got, secret)
	}
	for _, secret := range []string{"-basic-auth", "docs", "docs-basic-auth-locked"} {
		got, ok := AppName(secret)
		assert.False(t, ok, secret)
		assert.Empty(t, got, secret)
	}
}

func TestPutCollapsesDuplicateEntriesSoNoOldHashSurvives(t *testing.T) {
	got, replaced := Put("ana:old-1\nben:hash-b\nana:old-2\n", "ana", "new")
	assert.Equal(t, "ana:new\nben:hash-b\n", got)
	assert.True(t, replaced)
}

func TestHtpasswdReadsTheShapeKipperWrites(t *testing.T) {
	got, err := Htpasswd(&corev1.Secret{Data: map[string][]byte{UsersKey: []byte("ana:h\n")}})
	assert.NoError(t, err)
	assert.Equal(t, "ana:h\n", got)

	got, err = Htpasswd(&corev1.Secret{Type: corev1.SecretTypeOpaque})
	assert.NoError(t, err)
	assert.Equal(t, "", got)
}

func TestHtpasswdRefusesOtherShapes(t *testing.T) {
	for name, s := range map[string]*corev1.Secret{
		"typed basic-auth": {Type: corev1.SecretTypeBasicAuth, Data: map[string][]byte{"username": []byte("ana"), "password": []byte("p")}},
		"another key":      {Data: map[string][]byte{"auth": []byte("ana:h\n")}},
		"an extra key":     {Data: map[string][]byte{UsersKey: []byte("ana:h\n"), "note": []byte("x")}},
	} {
		_, err := Htpasswd(s)
		assert.ErrorIs(t, err, ErrUnmanagedShape, name)
	}
}

func TestValidatePassword(t *testing.T) {
	assert.NoError(t, ValidatePassword("pass-one"))
	assert.NoError(t, ValidatePassword(strings.Repeat("a", 72)))
	assert.Error(t, ValidatePassword(""))
	assert.ErrorContains(t, ValidatePassword(strings.Repeat("a", 73)), "72")
}

func TestPrintableQuotesNamesThatWouldControlATerminal(t *testing.T) {
	if got := Printable("ana"); got != "ana" {
		t.Errorf("Printable(ana) = %q", got)
	}
	got := Printable("ev\x1b[2Kil")
	if strings.ContainsRune(got, 0x1b) {
		t.Errorf("Printable kept an escape character: %q", got)
	}
	if got != `"ev\x1b[2Kil"` {
		t.Errorf("Printable = %s, want the name quoted with its escape visible", got)
	}
}

func TestValidateUsernameRefusesInvisibleAndInvalidCharacters(t *testing.T) {
	for _, name := range []string{"an\u200ba", "ana\u202e", "an\xffa", "\x9bana"} {
		if err := ValidateUsername(name); err == nil {
			t.Errorf("ValidateUsername(%q) accepted a name that would not show as typed", name)
		}
	}
	if err := ValidateUsername("zo\u00eb"); err != nil {
		t.Errorf("ValidateUsername(zo\u00eb) = %v, want accepted", err)
	}
}

func TestPrintableQuotesWhatWouldNotShowAsStored(t *testing.T) {
	for _, name := range []string{"", "ana ", " ana", "an\xffa", "an\u200ba"} {
		if got := Printable(name); got != strconv.Quote(name) {
			t.Errorf("Printable(%q) = %q, want it quoted", name, got)
		}
	}
	if got := Printable("zo\u00eb"); got != "zo\u00eb" {
		t.Errorf("Printable(zo\u00eb) = %q", got)
	}
}

func TestHtpasswdQuotesAnUnusualSecretType(t *testing.T) {
	_, err := Htpasswd(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth"}, Type: "x\x1b[2Kevil"})
	if err == nil || strings.ContainsRune(err.Error(), 0x1b) {
		t.Fatalf("Htpasswd error = %v, want the type quoted", err)
	}
}

func TestDeleteIfUnchangedKeepsASecretCreatedAgainWithTheSameUsers(t *testing.T) {
	ctx := context.Background()
	cs := fake.NewClientset()
	gvr := corev1.SchemeGroupVersion.WithResource("secrets")
	users := map[string][]byte{"users": []byte("ana:hash-a\n")}
	read := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", UID: "uid-s1", ResourceVersion: "7"}, Data: users}
	if err := cs.Tracker().Add(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "docs-basic-auth", Namespace: "shop", UID: "uid-s2", ResourceVersion: "9"}, Data: users}); err != nil {
		t.Fatal(err)
	}
	cs.PrependReactor("delete", "secrets", func(a k8stesting.Action) (bool, runtime.Object, error) {
		current, err := cs.Tracker().Get(gvr, "shop", "docs-basic-auth")
		if err != nil {
			return true, nil, err
		}
		p := a.(k8stesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		c := current.(*corev1.Secret)
		if p != nil && ((p.ResourceVersion != nil && *p.ResourceVersion != c.ResourceVersion) || (p.UID != nil && *p.UID != c.UID)) {
			return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "docs-basic-auth", errors.New("precondition"))
		}
		return false, nil, nil
	})

	err := DeleteIfUnchanged(ctx, cs.CoreV1().Secrets("shop"), read)

	if !apierrors.IsConflict(err) {
		t.Fatalf("DeleteIfUnchanged = %v, want a conflict for a Secret created again", err)
	}
	if _, err := cs.CoreV1().Secrets("shop").Get(ctx, "docs-basic-auth", metav1.GetOptions{}); err != nil {
		t.Fatalf("the Secret created again was deleted: %v", err)
	}
}
