package platform

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"testing"

	"github.com/stretchr/testify/assert"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

func TestComponentReadFailure(t *testing.T) {
	deployments := schema.GroupResource{Group: "apps", Resource: "deployments"}
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"missing": {apierrors.NewNotFound(deployments, "dex"), "not found"},
		"client deadline": {fmt.Errorf("get dex: %w", context.DeadlineExceeded),
			"could not be read: the API server did not answer in time"},
		"server timeout": {apierrors.NewServerTimeout(deployments, "get", 1),
			"could not be read: the API server did not answer in time"},
		"request timeout": {apierrors.NewTimeoutError("request did not complete", 1),
			"could not be read: the API server did not answer in time"},
		"network timeout": {&url.Error{Op: "Get", URL: "https://10.43.0.1:443/apis", Err: timeoutError{}},
			"could not be read: the API server did not answer in time"},
		"unavailable": {apierrors.NewServiceUnavailable("etcdserver: leader changed"),
			"could not be read: etcdserver: leader changed"},
		"forbidden": {apierrors.NewForbidden(deployments, "dex", errors.New("no RBAC")),
			`could not be read: deployments.apps "dex" is forbidden: no RBAC`},
	} {
		assert.Equal(t, tc.want, ComponentReadFailure(tc.err), name)
	}
}

// timeoutError is a net.Error that timed out, such as an i/o or TLS handshake
// timeout.
type timeoutError struct{}

func (timeoutError) Error() string   { return "i/o timeout" }
func (timeoutError) Timeout() bool   { return true }
func (timeoutError) Temporary() bool { return true }
