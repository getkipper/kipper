// Package basicauth reads and edits the user list in an app's basic-auth
// Secret: htpasswd lines of "username:bcrypt-hash" under UsersKey, which
// Traefik's basicAuth middleware checks visitors against.
package basicauth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
)

// ErrUnmanagedShape marks a Secret that Htpasswd refuses to read.
var ErrUnmanagedShape = errors.New("a Secret format Kipper cannot edit")

// UsersKey is the Secret key that holds the htpasswd lines.
const UsersKey = "users"

// SecretName returns the name of the Secret that holds an app's users.
func SecretName(app string) string { return app + "-basic-auth" }

// AppName extracts the app name from a Secret name ending in "-basic-auth".
// It returns "" and false if the suffix is missing or the app name is empty.
func AppName(secret string) (string, bool) {
	app, ok := strings.CutSuffix(secret, SecretName(""))
	if !ok || app == "" {
		return "", false
	}
	return app, true
}

// ValidateUsername refuses names that would break the htpasswd format or not
// show as typed: an empty name, invalid UTF-8, a colon, whitespace, or a
// control, zero-width or other non-printing character.
func ValidateUsername(name string) error {
	if name == "" {
		return fmt.Errorf("the username is empty")
	}
	if !utf8.ValidString(name) {
		return fmt.Errorf("the username %q is not valid UTF-8", name)
	}
	for _, r := range name {
		if r == ':' || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return fmt.Errorf("the username %q contains %q. Use letters, digits and punctuation other than a colon", name, r)
		}
	}
	return nil
}

// Printable returns name for terminal output: unchanged when it shows exactly
// as stored, otherwise Go-quoted so an escape sequence, invisible character,
// edge space or empty name shows as text.
func Printable(name string) string {
	if name == "" || !utf8.ValidString(name) || strings.TrimSpace(name) != name {
		return strconv.Quote(name)
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return strconv.Quote(name)
		}
	}
	return name
}

// MaxPasswordBytes is the longest password bcrypt accepts.
const MaxPasswordBytes = 72

// ValidatePassword returns an error for an empty password or one longer than
// MaxPasswordBytes bytes.
func ValidatePassword(password string) error {
	switch {
	case password == "":
		return fmt.Errorf("the password is empty")
	case len(password) > MaxPasswordBytes:
		return fmt.Errorf("the password is %d bytes, and bcrypt accepts at most %d", len(password), MaxPasswordBytes)
	}
	return nil
}

// Usernames returns usernames in file order, preserving duplicates. It trims
// surrounding whitespace and skips blank lines and lines without a colon.
// It returns nil if no usernames are found and does not validate hashes.
func Usernames(htpasswd string) []string {
	var names []string
	for _, line := range entries(htpasswd) {
		if name, _, ok := strings.Cut(line, ":"); ok {
			names = append(names, name)
		}
	}
	return names
}

// Put sets username's entry to hash. The first existing entry is replaced in
// place and any later duplicates are dropped, so no old hash survives. A new
// user is appended. replaced reports whether the user already existed.
// Blank lines and surrounding whitespace are removed, and the result ends in
// a newline. Callers must validate username and supply a valid password hash.
func Put(htpasswd, username, hash string) (updated string, replaced bool) {
	var lines []string
	for _, line := range entries(htpasswd) {
		if name, _, _ := strings.Cut(line, ":"); name == username {
			if !replaced {
				lines = append(lines, username+":"+hash)
				replaced = true
			}
			continue
		}
		lines = append(lines, line)
	}
	if !replaced {
		lines = append(lines, username+":"+hash)
	}
	return join(lines), replaced
}

// Remove drops all entries for username. found reports whether any matched.
// It removes blank lines and surrounding whitespace and preserves other lines
// in order, including malformed entries. A nonempty result ends in a newline.
// An empty result means no entries remain.
func Remove(htpasswd, username string) (updated string, found bool) {
	var kept []string
	for _, line := range entries(htpasswd) {
		if name, _, _ := strings.Cut(line, ":"); name == username {
			found = true
			continue
		}
		kept = append(kept, line)
	}
	return join(kept), found
}

// Htpasswd returns the raw user list from a non-nil Secret with an empty or
// Opaque type and no data keys other than UsersKey. A missing UsersKey returns
// an empty string. The contents are returned without validation.
// Other types or keys, such as kubernetes.io/basic-auth or keys besides UsersKey,
// return an error wrapping ErrUnmanagedShape to avoid editing credentials in a
// format Kipper cannot safely manage.
func Htpasswd(s *corev1.Secret) (string, error) {
	if s.Type != "" && s.Type != corev1.SecretTypeOpaque {
		return "", fmt.Errorf("%w: secret %s has type %q. Remove it with Remove all in the console or kip app route basic-auth remove <app> --all, then add the users again", ErrUnmanagedShape, s.Name, s.Type)
	}
	var other []string
	for k := range s.Data {
		if k != UsersKey {
			other = append(other, k)
		}
	}
	if len(other) > 0 {
		sort.Strings(other)
		return "", fmt.Errorf("%w: secret %s holds keys other than %q (%s). Remove it with Remove all in the console or kip app route basic-auth remove <app> --all, then add the users again", ErrUnmanagedShape, s.Name, UsersKey, strings.Join(other, ", "))
	}
	return string(s.Data[UsersKey]), nil
}

func entries(htpasswd string) []string {
	var lines []string
	for _, line := range strings.Split(htpasswd, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}

func join(lines []string) string {
	if len(lines) == 0 {
		return ""
	}
	return strings.Join(lines, "\n") + "\n"
}

// DeleteIfUnchanged deletes the Secret using the UID and resource version in
// read as preconditions when present. read must be non-nil and should contain
// both fields to protect against concurrent updates and replacement.
// Metadata-only conflicts, such as adoption by the reconciler, are retried up
// to four times. A change to the UID, type, or data returns the deletion conflict.
// Other API errors, including NotFound, are returned unchanged.
func DeleteIfUnchanged(ctx context.Context, secrets corev1client.SecretInterface, read *corev1.Secret) error {
	for attempt := 0; ; attempt++ {
		opts := metav1.DeleteOptions{}
		if read.ResourceVersion != "" || read.UID != "" {
			opts.Preconditions = &metav1.Preconditions{}
			if read.ResourceVersion != "" {
				opts.Preconditions.ResourceVersion = &read.ResourceVersion
			}
			if read.UID != "" {
				opts.Preconditions.UID = &read.UID
			}
		}
		err := secrets.Delete(ctx, read.Name, opts)
		if !apierrors.IsConflict(err) || attempt == 4 {
			return err
		}
		current, getErr := secrets.Get(ctx, read.Name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		if current.UID != read.UID || current.Type != read.Type || !reflect.DeepEqual(current.Data, read.Data) {
			return err
		}
		read = current
	}
}
