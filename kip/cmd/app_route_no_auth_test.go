package cmd

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/getkipper/kipper/controller/pkg/internalpath"

	"github.com/getkipper/kipper/kip/internal/deployer"
)

func openPathIngress(paths ...string) *networkingv1.Ingress {
	controller := true
	rule := networkingv1.IngressRule{Host: "docs.example.com"}
	rule.HTTP = &networkingv1.HTTPIngressRuleValue{}
	for _, p := range paths {
		rule.HTTP.Paths = append(rule.HTTP.Paths, networkingv1.HTTPIngressPath{Path: p}, networkingv1.HTTPIngressPath{Path: p + "/"})
	}
	return &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{Name: "docs-no-auth-paths", Namespace: "shop",
			OwnerReferences: []metav1.OwnerReference{{Kind: "App", Name: "docs", UID: "uid-1", Controller: &controller}}},
		Spec: networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{rule}},
	}
}

// followNoAuthPaths simulates successful reconciliation by updating the
// observed generation and replacing the Ingress on each App update.
func followNoAuthPaths(t *testing.T, d *deployer.Deployer) {
	t.Helper()
	dyn := d.Dynamic.(*dynamicfake.FakeDynamicClient)
	dyn.PrependReactor("update", "apps", func(action k8stesting.Action) (bool, runtime.Object, error) {
		app := action.(k8stesting.UpdateAction).GetObject().(*unstructured.Unstructured)
		app.SetGeneration(app.GetGeneration() + 1)
		_ = unstructured.SetNestedSlice(app.Object, []interface{}{map[string]interface{}{
			"type": "ChildrenAdopted", "status": "True", "observedGeneration": app.GetGeneration(),
		}}, "status", "conditions")
		paths, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "route", "noAuthPaths")
		ingresses := d.Client.NetworkingV1().Ingresses("shop")
		_ = ingresses.Delete(context.Background(), "docs-no-auth-paths", metav1.DeleteOptions{})
		if len(paths) > 0 {
			if _, err := ingresses.Create(context.Background(), openPathIngress(paths...), metav1.CreateOptions{}); err != nil {
				return true, nil, err
			}
		}
		return false, nil, nil
	})
}

func runNoAuth(t *testing.T, run func(*cobra.Command, []string) error, all bool, args ...string) (string, error) {
	t.Helper()
	cmd := &cobra.Command{}
	cmd.Flags().Bool("all", all, "")
	var out bytes.Buffer
	cmd.SetOut(&out)
	err := run(cmd, args)
	return out.String(), err
}

func TestNoAuthCommandsFromAddToRemove(t *testing.T) {
	d := useRouteDeployer(t, true)
	followNoAuthPaths(t, d)

	out, err := runNoAuth(t, runAppRouteNoAuthList, false, "docs")
	require.NoError(t, err)
	assert.Contains(t, out, "No path on docs skips authentication")

	out, err = runNoAuth(t, runAppRouteNoAuthAdd, false, "docs", "/billing/webhook/", "/github")
	require.NoError(t, err)
	assert.Contains(t, out, "✔  /billing/webhook is open without authentication\n")
	assert.Contains(t, out, "✔  /github is open without authentication\n")
	assert.Contains(t, out, "Every path on docs that is not on the no-auth list stays behind basic auth.")
	assert.Contains(t, out, "must check who sent a request")

	out, err = runNoAuth(t, runAppRouteNoAuthRemove, false, "docs", "/github")
	require.NoError(t, err)
	assert.Contains(t, out, "✔  /github: behind basic auth again\n")

	out, err = runNoAuth(t, runAppRouteNoAuthList, false, "docs")
	require.NoError(t, err)
	assert.Contains(t, out, "    /billing/webhook\n")
	assert.NotContains(t, out, "/github")

	out, err = runNoAuth(t, runAppRouteNoAuthRemove, true, "docs")
	require.NoError(t, err)
	assert.Contains(t, out, "✔  Every path: behind basic auth again\n")
}

func TestNoAuthCommandsRefuseAnUnclearRequest(t *testing.T) {
	useRouteDeployer(t, true)

	_, err := runNoAuth(t, runAppRouteNoAuthAdd, false, "docs")
	assert.ErrorContains(t, err, "at least one path")
	_, err = runNoAuth(t, runAppRouteNoAuthRemove, false, "docs")
	assert.ErrorContains(t, err, "--all")
	_, err = runNoAuth(t, runAppRouteNoAuthRemove, true, "docs", "/hook")
	assert.ErrorContains(t, err, "not both")
}

func TestNoAuthClosed(t *testing.T) {
	open := func(path string) internalpath.NoAuthPath {
		return internalpath.NoAuthPath{Path: path, State: internalpath.NoAuthOpen}
	}
	closing := internalpath.NoAuthPath{Path: "/hook", State: internalpath.NoAuthClosing}
	for name, tc := range map[string]struct {
		observed  int64
		status    string
		basicAuth bool
		states    []internalpath.NoAuthPath
		removed   []string
		want      bool
	}{
		"gone":                            {3, "True", true, nil, []string{"/hook"}, true},
		"gone, but an older pass may run": {2, "True", true, nil, []string{"/hook"}, false},
		"still served":                    {3, "True", true, []internalpath.NoAuthPath{closing}, []string{"/hook"}, false},
		"added again meanwhile":           {3, "True", true, []internalpath.NoAuthPath{open("/hook")}, []string{"/hook"}, false},
		"another path stays":              {3, "True", true, []internalpath.NoAuthPath{open("/other")}, []string{"/hook"}, true},
		"all, but one was added":          {3, "True", true, []internalpath.NoAuthPath{open("/other")}, nil, false},
		"failed pass behind basic auth":   {3, "False", true, nil, []string{"/hook"}, false},
		"failed pass without a gate":      {3, "False", false, nil, []string{"/hook"}, false},
	} {
		t.Run(name, func(t *testing.T) {
			app := basicAuthApp("uid-1", tc.basicAuth)
			app.SetGeneration(3)
			app.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
				"type": "ChildrenAdopted", "status": tc.status, "observedGeneration": tc.observed,
			}}}
			assert.Equal(t, tc.want, noAuthClosed(app, tc.states, tc.removed, fullNoAuthPaths(app, tc.removed)))
		})
	}
	assert.False(t, noAuthClosed(basicAuthApp("uid-1", true), nil, nil, nil), "the controller has reported nothing")

	moved := basicAuthApp("uid-1", true)
	require.NoError(t, unstructured.SetNestedField(moved.Object, "/v2", "spec", "route", "path"))
	moved.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
		"type": "ChildrenAdopted", "status": "True", "observedGeneration": moved.GetGeneration(),
	}}}
	for _, path := range []string{"/v1/hook", "/v2/hook"} {
		assert.False(t, noAuthClosed(moved, []internalpath.NoAuthPath{open(path)}, []string{"/hook"}, []string{"/v1/hook"}), path)
	}
	assert.True(t, noAuthClosed(moved, nil, []string{"/hook"}, []string{"/v1/hook"}))
}

func TestNoAuthPathsOnAnEarlierHostAreClosing(t *testing.T) {
	// An open path on the old host can still be pending on the new host.
	d := useRouteDeployer(t, true)
	_, err := d.AddNoAuthPaths(context.Background(), "shop", "docs", []string{"/hook"})
	require.NoError(t, err)
	old := openPathIngress("/hook")
	old.Spec.Rules[0].Host = "old.example.com"
	_, err = d.Client.NetworkingV1().Ingresses("shop").Create(context.Background(), old, metav1.CreateOptions{})
	require.NoError(t, err)
	states := func(app *unstructured.Unstructured) []internalpath.NoAuthPath {
		got, err := d.NoAuthPathStates(context.Background(), app)
		require.NoError(t, err)
		return got
	}
	moved := []internalpath.NoAuthPath{{Path: "/hook", State: internalpath.NoAuthPending}, {Path: "old.example.com/hook", State: internalpath.NoAuthClosing}}

	app, err := d.Dynamic.Resource(deployer.AppGVR).Namespace("shop").Get(context.Background(), "docs", metav1.GetOptions{})
	require.NoError(t, err)
	require.NoError(t, unstructured.SetNestedField(app.Object, "docs.example.com", "spec", "route", "host"))
	assert.Equal(t, moved, states(app))

	unstructured.RemoveNestedField(app.Object, "spec", "route", "host")
	d.DerivedHost = "docs.demo.example.com"
	assert.Equal(t, moved, states(app), "a derived host is compared as well")

	app.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
		"type": "ChildrenAdopted", "status": "True", "observedGeneration": app.GetGeneration(),
	}}}
	assert.False(t, noAuthClosed(app, moved[1:], []string{"/hook"}, nil), "it still answers on the old host")
}

func TestAppUpdateNamesTheEarlierHostOfAnOpenPath(t *testing.T) {
	d := useRouteDeployer(t, true)
	d.DerivedHost = "docs.demo.example.com"
	app, err := d.Dynamic.Resource(deployer.AppGVR).Namespace("shop").Get(context.Background(), "docs", metav1.GetOptions{})
	require.NoError(t, err)
	unstructured.RemoveNestedField(app.Object, "spec", "route", "host")
	_, err = d.Dynamic.Resource(deployer.AppGVR).Namespace("shop").Update(context.Background(), app, metav1.UpdateOptions{})
	require.NoError(t, err)
	_, err = d.Client.NetworkingV1().Ingresses("shop").Create(context.Background(), openPathIngress("/hook"), metav1.CreateOptions{})
	require.NoError(t, err)

	cmd := &cobra.Command{}
	cmd.Flags().AddFlagSet(appUpdateCmd.Flags())
	require.NoError(t, cmd.Flags().Set("closed", "true"))
	t.Cleanup(func() { _ = cmd.Flags().Set("closed", "false"); cmd.Flags().Lookup("closed").Changed = false })
	var out bytes.Buffer
	cmd.SetOut(&out)
	require.NoError(t, runAppUpdate(cmd, []string{"docs"}))
	assert.Contains(t, out.String(), "docs.example.com/hook (still open, removal pending)")
}

func TestWaitForNoAuthPathsReportsWhenNothingSettles(t *testing.T) {
	d := useRouteDeployer(t, true)
	_, err := d.Client.NetworkingV1().Ingresses("shop").Create(context.Background(), openPathIngress("/hook"), metav1.CreateOptions{})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, states, settled, err := waitForNoAuthPaths(ctx, d, basicAuthApp("uid-1", true),
		func(*unstructured.Unstructured, []internalpath.NoAuthPath) bool { return false }, time.Millisecond)

	require.NoError(t, err, "a timeout is no failed read")
	assert.False(t, settled)
	assert.Equal(t, []internalpath.NoAuthPath{{Path: "/hook", State: internalpath.NoAuthClosing}}, states)
}

func TestWriteNoAuthRemovedDoesNotClaimAnUnconfirmedRemoval(t *testing.T) {
	var out bytes.Buffer
	writeNoAuthRemoved(&out, basicAuthApp("uid-1", true), []string{"/hook"}, false)
	assert.Contains(t, out.String(), "may still answer without authentication")
	assert.NotContains(t, out.String(), "✔")
}

func TestWriteNoAuthAddedGivesTheReasonAPathIsNotOpen(t *testing.T) {
	app := basicAuthApp("uid-1", true)
	app.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
		"type": "RouteReady", "status": "False", "reason": "NoAuthPathNotOpen", "message": `/api/x belongs to the app "api" on this host`,
	}}}
	var out bytes.Buffer
	writeNoAuthAdded(&out, app, []string{"/hook", "/api/x"}, []string{"/api/x"})
	assert.Contains(t, out.String(), "✔  /hook is open")
	assert.Contains(t, out.String(), "!  /api/x is saved but not open yet\n     /api/x belongs to the app \"api\" on this host\n")
}

func TestWriteNoAuthListBelowARoutePath(t *testing.T) {
	app := basicAuthApp("uid-1", false)
	require.NoError(t, unstructured.SetNestedField(app.Object, "/api/", "spec", "route", "path"))
	var out bytes.Buffer
	writeNoAuthList(&out, app, []internalpath.NoAuthPath{
		{Path: "/api/hook", State: internalpath.NoAuthPending}, {Path: "/api/old", State: internalpath.NoAuthClosing},
	})
	assert.Contains(t, out.String(), "Paths without authentication on docs, under /api:\n    /hook (not open yet)\n    /old (still open, removal pending)\n")
	assert.Contains(t, out.String(), "neither basic auth nor an API key gate")
}

func TestWriteNoAuthListShowsFullPathsAfterTheBasePathChanged(t *testing.T) {
	for base, old := range map[string]string{"/hook": "/hook", "/api": "/api2/hook"} {
		app := basicAuthApp("uid-1", true)
		require.NoError(t, unstructured.SetNestedField(app.Object, base, "spec", "route", "path"))
		var out bytes.Buffer
		writeNoAuthList(&out, app, []internalpath.NoAuthPath{
			{Path: base + "/hook", State: internalpath.NoAuthPending}, {Path: old, State: internalpath.NoAuthClosing},
		})
		assert.Contains(t, out.String(), "on docs:\n    "+base+"/hook (not open yet)\n    "+old+" (still open, removal pending)\n")
	}
}

func TestWriteNoAuthListShowsAFailedRouteEvenWhenEveryPathIsOpen(t *testing.T) {
	app := basicAuthApp("uid-1", true)
	app.Object["status"] = map[string]interface{}{"conditions": []interface{}{map[string]interface{}{
		"type": "RouteReady", "status": "False", "reason": "PathStillWithoutAuth", "message": "a path may still answer on the old host",
	}}}
	var out bytes.Buffer
	writeNoAuthList(&out, app, []internalpath.NoAuthPath{{Path: "/hook", State: internalpath.NoAuthOpen}})
	assert.Contains(t, out.String(), "!  a path may still answer on the old host\n")
}

func TestNoAuthAddDoesNotGuessWhenTheClusterCannotBeRead(t *testing.T) {
	d := useRouteDeployer(t, true)
	d.Client.(*fake.Clientset).PrependReactor("get", "ingresses", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("ingresses is forbidden")
	})
	wait := routeOutcomeWait
	routeOutcomeWait = 20 * time.Millisecond
	t.Cleanup(func() { routeOutcomeWait = wait })

	out, err := runNoAuth(t, runAppRouteNoAuthAdd, false, "docs", "/hook")

	assert.ErrorContains(t, err, "the change is saved, but whether the paths are open could not be read")
	assert.ErrorContains(t, err, "ingresses is forbidden")
	assert.NotContains(t, out, "not open yet")
}

func TestShowNoAuthPaths(t *testing.T) {
	d := useRouteDeployer(t, true)
	show := func() string {
		var out bytes.Buffer
		showNoAuthPaths(context.Background(), &out, d, "shop", "docs")
		return out.String()
	}
	hint := "     See kip app route no-auth list docs\n"
	assert.Empty(t, show())

	_, err := d.Client.NetworkingV1().Ingresses("shop").Create(context.Background(), openPathIngress("/hook"), metav1.CreateOptions{})
	require.NoError(t, err)
	assert.Equal(t, "  Paths without authentication: /hook (still open, removal pending)\n"+hint, show())

	_, err = d.AddNoAuthPaths(context.Background(), "shop", "docs", []string{"/hook"})
	require.NoError(t, err)
	assert.Equal(t, "  Paths without authentication: /hook\n"+hint, show())

	d.Client.(*fake.Clientset).PrependReactor("get", "ingresses", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("timed out")
	})
	assert.Equal(t, "  !  Could not check whether a path is open without authentication: reading authentication exceptions for docs: timed out\n"+hint, show())
}
