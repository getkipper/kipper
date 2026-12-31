package deployer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/kip/internal/workload"
)

func i32(v int32) *int32   { return &v }
func str(v string) *string { return &v }

func liveHealth(t *testing.T, d *Deployer) map[string]interface{} {
	t.Helper()
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	health, _, _ := unstructured.NestedMap(app.Object, "spec", "health")
	return health
}

func TestUpdateHealth(t *testing.T) {
	tests := []struct {
		name    string
		live    map[string]interface{}
		edit    HealthEdit
		want    map[string]interface{}
		wantErr string
	}{
		{
			name: "declare an http check",
			edit: HealthEdit{Type: "http", Path: str("/actuator/health/readiness"), StartupTimeoutSeconds: i32(600)},
			want: map[string]interface{}{"type": "http", "path": "/actuator/health/readiness", "startupTimeoutSeconds": int64(600)},
		},
		{
			name: "a path alone means http",
			edit: HealthEdit{Path: str("/ready")},
			want: map[string]interface{}{"type": "http", "path": "/ready"},
		},
		{
			name: "a path alone switches a tcp check to http",
			live: map[string]interface{}{"type": "tcp", "port": int64(8081)},
			edit: HealthEdit{Path: str("/ready")},
			want: map[string]interface{}{"type": "http", "path": "/ready", "port": int64(8081)},
		},
		{
			name: "a change merges into the live check",
			live: map[string]interface{}{"type": "http", "path": "/ready", "startupTimeoutSeconds": int64(600)},
			edit: HealthEdit{Port: i32(8081)},
			want: map[string]interface{}{"type": "http", "path": "/ready", "port": int64(8081), "startupTimeoutSeconds": int64(600)},
		},
		{
			name: "a switch to tcp drops the path",
			live: map[string]interface{}{"type": "http", "path": "/ready", "port": int64(8081)},
			edit: HealthEdit{Type: "tcp"},
			want: map[string]interface{}{"type": "tcp", "port": int64(8081)},
		},
		{
			name: "none keeps only the startup timeout",
			live: map[string]interface{}{"type": "http", "path": "/ready", "port": int64(8081), "timeoutSeconds": int64(3), "startupTimeoutSeconds": int64(600)},
			edit: HealthEdit{Type: "none"},
			want: map[string]interface{}{"type": "none", "startupTimeoutSeconds": int64(600)},
		},
		{
			name: "auto clears it",
			live: map[string]interface{}{"type": "tcp"},
			edit: HealthEdit{Type: "auto"},
		},
		{name: "a port with nothing to check", edit: HealthEdit{Port: i32(8081)}, wantErr: "--health tcp or --health http"},
		{name: "http without a path", edit: HealthEdit{Type: "http"}, wantErr: "needs a path"},
		{name: "the instance proxy's port", edit: HealthEdit{Type: "tcp", Port: i32(13000)}, wantErr: "instance proxy"},
		{name: "a startup timeout out of range", edit: HealthEdit{Type: "tcp", StartupTimeoutSeconds: i32(5)}, wantErr: "between 10 and 3600"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, dynClient := testDeployer()
			spec := map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)}
			if tt.live != nil {
				spec["health"] = tt.live
			}
			seedApp(t, dynClient, spec)

			err := d.UpdateHealth(context.Background(), "default", "api", tt.edit)

			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Equal(t, tt.live, liveHealth(t, d), "a refused change writes nothing")
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, liveHealth(t, d))
		})
	}
}

func TestDeployWritesTheHealthCheck(t *testing.T) {
	d, _ := testDeployer()
	ctx := context.Background()
	opts := Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v1", Port: 3000,
		Health: HealthEdit{Type: "tcp", StartupTimeoutSeconds: i32(900)}}
	require.NoError(t, d.Deploy(ctx, opts))
	assert.Equal(t, map[string]interface{}{"type": "tcp", "startupTimeoutSeconds": int64(900)}, liveHealth(t, d))

	opts = Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v2", Changed: map[string]bool{"image": true}}
	require.NoError(t, d.Deploy(ctx, opts))
	assert.Equal(t, map[string]interface{}{"type": "tcp", "startupTimeoutSeconds": int64(900)}, liveHealth(t, d), "a redeploy without health flags keeps the check")

	opts = Options{Name: "api", Namespace: "default", Health: HealthEdit{Type: "auto"}}
	require.NoError(t, d.Deploy(ctx, opts))
	assert.Nil(t, liveHealth(t, d), "and --health auto on a redeploy clears it")
}

func TestDeployWithoutHealthFlagsDeclaresNothing(t *testing.T) {
	d, _ := testDeployer()
	require.NoError(t, d.Deploy(context.Background(), Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v1", Port: 3000}))
	assert.Nil(t, liveHealth(t, d), "an app with no check declared is automatic")
}

// Detect older CRD schemas that silently discard health settings.
func TestHealthWritesNoticeAnOlderSchema(t *testing.T) {
	prune := func(d *dynamicfake.FakeDynamicClient) {
		d.PrependReactor("*", "apps", func(action k8stesting.Action) (bool, runtime.Object, error) {
			// Create and update actions both carry the object being written.
			write, ok := action.(interface{ GetObject() runtime.Object })
			if !ok {
				return false, nil, nil
			}
			if u, ok := write.GetObject().(*unstructured.Unstructured); ok {
				unstructured.RemoveNestedField(u.Object, "spec", "health")
			}
			return false, nil, nil
		})
	}

	t.Run("update", func(t *testing.T) {
		d, dynClient := testDeployer()
		seedApp(t, dynClient, map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)})
		prune(dynClient)
		err := d.UpdateHealth(context.Background(), "default", "api", HealthEdit{Type: "tcp"})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kip upgrade")
	})
	t.Run("deploy", func(t *testing.T) {
		d, dynClient := testDeployer()
		prune(dynClient)
		err := d.Deploy(context.Background(), Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v1", Port: 3000, Health: HealthEdit{Type: "tcp"}})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "kip upgrade")
	})
	t.Run("auto needs no field", func(t *testing.T) {
		d, dynClient := testDeployer()
		seedApp(t, dynClient, map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)})
		prune(dynClient)
		require.NoError(t, d.UpdateHealth(context.Background(), "default", "api", HealthEdit{Type: "auto"}))
	})
}

func liveLiveness(t *testing.T, d *Deployer) map[string]interface{} {
	t.Helper()
	app, err := d.Dynamic.Resource(AppGVR).Namespace("default").Get(context.Background(), "api", metav1.GetOptions{})
	require.NoError(t, err)
	liveness, _, _ := unstructured.NestedMap(app.Object, "spec", "liveness")
	return liveness
}

func TestUpdateHealth_Liveness(t *testing.T) {
	tcp := map[string]interface{}{"type": "tcp"}
	livez := map[string]interface{}{"path": "/livez"}
	tests := []struct {
		name         string
		health, live map[string]interface{}
		edit         HealthEdit
		wantHealth   map[string]interface{}
		want         map[string]interface{}
		wantErr      string
	}{
		{name: "set on an automatic app", edit: HealthEdit{LivenessPath: str("/livez")}, want: livez},
		{name: "set next to a declared check", health: tcp, edit: HealthEdit{LivenessPath: str("/livez")}, wantHealth: tcp, want: livez},
		{name: "set together with a check", edit: HealthEdit{Type: "tcp", LivenessPath: str("/livez")}, wantHealth: tcp, want: livez},
		{name: "a check edit keeps it", live: livez, edit: HealthEdit{Type: "tcp"}, wantHealth: tcp, want: livez},
		{name: "auto readiness keeps it", health: tcp, live: livez, edit: HealthEdit{Type: "auto"}, want: livez},
		{name: "an empty path removes it", health: tcp, live: livez, edit: HealthEdit{LivenessPath: str("")}, wantHealth: tcp},
		{name: "a bad path", live: livez, edit: HealthEdit{LivenessPath: str("livez")}, want: livez, wantErr: "liveness path must start with /"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d, dynClient := testDeployer()
			spec := map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)}
			if tt.health != nil {
				spec["health"] = tt.health
			}
			if tt.live != nil {
				spec["liveness"] = tt.live
			}
			seedApp(t, dynClient, spec)

			err := d.UpdateHealth(context.Background(), "default", "api", tt.edit)

			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tt.wantHealth, liveHealth(t, d))
			assert.Equal(t, tt.want, liveLiveness(t, d))
		})
	}
}

func TestDeployWritesTheLivenessCheck(t *testing.T) {
	d, _ := testDeployer()
	ctx := context.Background()
	require.NoError(t, d.Deploy(ctx, Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v1", Port: 3000,
		Health: HealthEdit{LivenessPath: str("/livez")}}))
	assert.Equal(t, map[string]interface{}{"path": "/livez"}, liveLiveness(t, d))
	assert.Nil(t, liveHealth(t, d), "readiness stays automatic")

	require.NoError(t, d.Deploy(ctx, Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v2", Changed: map[string]bool{"image": true}}))
	assert.Equal(t, map[string]interface{}{"path": "/livez"}, liveLiveness(t, d), "a redeploy without the flag keeps it")

	require.NoError(t, d.Deploy(ctx, Options{Name: "api", Namespace: "default", Health: HealthEdit{LivenessPath: str("")}}))
	assert.Nil(t, liveLiveness(t, d))
}

func TestLivenessWritesNoticeAnOlderSchema(t *testing.T) {
	d, dynClient := testDeployer()
	seedApp(t, dynClient, map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)})
	dynClient.PrependReactor("update", "apps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if u, ok := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured); ok {
			unstructured.RemoveNestedField(u.Object, "spec", "liveness")
		}
		return false, nil, nil
	})
	err := d.UpdateHealth(context.Background(), "default", "api", HealthEdit{LivenessPath: str("/livez")})
	require.ErrorContains(t, err, "liveness")
	require.ErrorContains(t, err, "kip upgrade")

	require.NoError(t, d.UpdateHealth(context.Background(), "default", "api", HealthEdit{LivenessPath: str("")}), "removing it needs no field")
}

func TestDroppedStartupTimeout(t *testing.T) {
	slow := map[string]interface{}{"type": "tcp", "startupTimeoutSeconds": int64(600)}
	livez := map[string]interface{}{"path": "/livez"}
	for _, tt := range []struct {
		name         string
		health, live map[string]interface{}
		edit         HealthEdit
		want         int32
	}{
		{name: "a longer timeout with liveness", health: slow, live: livez, edit: HealthEdit{Type: "auto"}, want: 600},
		{name: "liveness set in the same edit", health: slow, edit: HealthEdit{Type: "auto", LivenessPath: str("/livez")}, want: 600},
		{name: "liveness removed in the same edit", health: slow, live: livez, edit: HealthEdit{Type: "auto", LivenessPath: str("")}},
		{name: "no liveness", health: slow, edit: HealthEdit{Type: "auto"}},
		{name: "a timeout within the default", health: map[string]interface{}{"type": "tcp", "startupTimeoutSeconds": int64(300)}, live: livez, edit: HealthEdit{Type: "auto"}},
		{name: "a type that keeps the timeout", health: slow, live: livez, edit: HealthEdit{Type: "none"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d, dynClient := testDeployer()
			spec := map[string]interface{}{"image": "ghcr.io/acme/shop:v1", "port": int64(3000)}
			if tt.health != nil {
				spec["health"] = tt.health
			}
			if tt.live != nil {
				spec["liveness"] = tt.live
			}
			seedApp(t, dynClient, spec)
			assert.Equal(t, tt.want, d.DroppedStartupTimeout(context.Background(), "default", "api", tt.edit))
		})
	}
	t.Run("a new app", func(t *testing.T) {
		d, _ := testDeployer()
		assert.Zero(t, d.DroppedStartupTimeout(context.Background(), "default", "api", HealthEdit{Type: "auto", LivenessPath: str("/livez")}))
	})
}

func TestDeploy_AnAppCreatedOnAnOlderSchemaKeepsItsName(t *testing.T) {
	d, dynClient := testDeployer()
	dynClient.PrependReactor("create", "apps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		if u, ok := action.(k8stesting.CreateAction).GetObject().(*unstructured.Unstructured); ok {
			unstructured.RemoveNestedField(u.Object, "spec", "liveness")
		}
		return false, nil, nil
	})
	ctx := context.Background()

	err := d.Deploy(ctx, Options{Name: "api", Namespace: "default", Image: "ghcr.io/acme/shop:v1", Port: 3000, Health: HealthEdit{LivenessPath: str("/livez")}})

	require.ErrorContains(t, err, "kip upgrade")
	_, err = d.Dynamic.Resource(AppGVR).Namespace("default").Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err)
	// The cluster created the app even though it dropped the check, so the name stays reserved.
	_, err = d.Dynamic.Resource(workload.ClaimGVR).Namespace("default").Get(ctx, "api", metav1.GetOptions{})
	require.NoError(t, err, "the reservation")
}
