package deployer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"

	"github.com/getkipper/kipper/controller/pkg/internalpath"
)

// AddNoAuthPaths merges route-relative paths into the app's authentication
// exceptions and returns the stored App. It validates the input and the
// deduplicated list before writing. An empty list after saving signals that
// the cluster may have discarded the field. Publication happens asynchronously.
func (d *Deployer) AddNoAuthPaths(ctx context.Context, namespace, name string, paths []string) (*unstructured.Unstructured, error) {
	if err := internalpath.Validate(paths); err != nil {
		return nil, err
	}
	app, err := d.changeNoAuthPaths(ctx, namespace, name, func(current []string) ([]string, error) {
		wanted := internalpath.Clean(append(current, paths...))
		return wanted, internalpath.Validate(wanted)
	})
	if err != nil {
		return nil, err
	}
	// Older CRDs can silently discard unknown fields.
	if kept, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "route", "noAuthPaths"); len(kept) == 0 {
		return nil, fmt.Errorf("this cluster does not support paths without authentication yet, so nothing was opened. Run kip upgrade and try again")
	}
	return app, nil
}

// RemoveNoAuthPaths removes route-relative authentication exceptions and
// returns the stored App. An empty paths slice clears all exceptions.
// Matching ignores one trailing slash. If any path is missing, the entire
// change fails before writing. The Ingress may still serve removed paths.
func (d *Deployer) RemoveNoAuthPaths(ctx context.Context, namespace, name string, paths []string) (*unstructured.Unstructured, error) {
	return d.changeNoAuthPaths(ctx, namespace, name, func(current []string) ([]string, error) {
		if len(paths) == 0 {
			return nil, nil
		}
		trim := func(p string) string { return strings.TrimSuffix(p, "/") }
		for _, p := range paths {
			if !slices.ContainsFunc(current, func(c string) bool { return trim(c) == trim(p) }) {
				return nil, fmt.Errorf("%s is not one of the paths without authentication on %s. Nothing was changed", p, name)
			}
		}
		return slices.DeleteFunc(current, func(c string) bool {
			return slices.ContainsFunc(paths, func(p string) bool { return trim(c) == trim(p) })
		}), nil
	})
}

func (d *Deployer) changeNoAuthPaths(ctx context.Context, namespace, name string, change func(current []string) ([]string, error)) (*unstructured.Unstructured, error) {
	var uid types.UID
	return d.updateApp(ctx, namespace, name, func(app *unstructured.Unstructured) error {
		if uid == "" {
			uid = app.GetUID()
		}
		if app.GetUID() != uid {
			return fmt.Errorf("app %q was deleted and created again while its paths were being changed, so nothing was saved", name)
		}
		if _, found, _ := unstructured.NestedMap(app.Object, "spec", "route"); !found {
			return fmt.Errorf("app %q has no route. Add one with kip app route set", name)
		}
		current, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "route", "noAuthPaths")
		wanted, err := change(current)
		if err != nil {
			return err
		}
		if len(wanted) == 0 {
			unstructured.RemoveNestedField(app.Object, "spec", "route", "noAuthPaths")
			return nil
		}
		return unstructured.SetNestedStringSlice(app.Object, wanted, "spec", "route", "noAuthPaths")
	})
}

// NoAuthPathStates returns full paths in configuration order, followed by
// closing paths in lexical order. It uses DerivedHost when the route omits
// the host. If the expected host is known, paths still served on other hosts
// include the host prefix and count as closing. Otherwise it compares paths alone.
// Only an Ingress controlled by the app counts as present. Read errors
// other than NotFound propagate to the caller.
func (d *Deployer) NoAuthPathStates(ctx context.Context, app *unstructured.Unstructured) ([]internalpath.NoAuthPath, error) {
	ing, err := d.Client.NetworkingV1().Ingresses(app.GetNamespace()).Get(ctx, app.GetName()+"-no-auth-paths", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("reading authentication exceptions for %s: %w", app.GetName(), err)
	}
	host, _, _ := unstructured.NestedString(app.Object, "spec", "route", "host")
	if host == "" {
		host = d.DerivedHost
	}
	var open []string
	if err == nil && metav1.IsControlledBy(ing, app) {
		for _, rule := range ing.Spec.Rules {
			if rule.HTTP == nil {
				continue
			}
			for _, p := range rule.HTTP.Paths {
				if host != "" && rule.Host != host {
					p.Path = rule.Host + p.Path
				}
				open = append(open, p.Path)
			}
		}
	}
	routePath, _, _ := unstructured.NestedString(app.Object, "spec", "route", "path")
	paths, _, _ := unstructured.NestedStringSlice(app.Object, "spec", "route", "noAuthPaths")
	return internalpath.NoAuthStates(routePath, paths, open), nil
}
