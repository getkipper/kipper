package middleware

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/backupscope"
	"github.com/getkipper/kipper/controller/pkg/capability"
)

func TestAdminSeesSystemNamespacesButCannotActInThem(t *testing.T) {
	system := []string{
		"kipper-system", "dex", "kube-system", "kube-public", "kube-node-lease", "traefik", "longhorn-system",
		"cert-manager", "monitoring", "velero", "keda", "kipper-builds", "kipper-ai",
		backupscope.DrillNamespace,
	}
	client := fake.NewClientset(kipperNamespace(), projectNamespace("blog", "blog"),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}})
	for _, ns := range system {
		if ns != "kipper-system" {
			_ = client.Tracker().Add(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		}
	}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"root@test.com":"admin"}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{}, ownersFor(t, projectNamespace("blog", "blog")))
	ctx := context.Background()

	for _, ns := range system {
		access, ok := r.Resolve(ctx, "root@test.com", ns)
		if !ok {
			t.Errorf("%s: an admin must keep seeing alerts and usage there", ns)
		}
		for _, name := range capability.BuiltIn(capability.RoleOwner) {
			if want := name == "workloads.read"; access.Allows(name) != want {
				t.Errorf("%s: an admin holds %s there = %v, want %v", ns, name, !want, want)
			}
		}
	}
	for _, ns := range []string{"blog", "default"} {
		if access, ok := r.Resolve(ctx, "root@test.com", ns); !ok || !access.Allows("terminal.open") {
			t.Errorf("%s: an admin must be able to open a terminal", ns)
		}
	}
	// A project can share the name without owning the namespace.
	if access, ok := r.ResolveProject(ctx, "root@test.com", "monitoring"); !ok || !access.Allows("project.settings") {
		t.Error("an admin must be able to manage a project called monitoring")
	}
}

func TestAProjectKeepsASystemNamespaceItOwns(t *testing.T) {
	// A project may already own the namespace of an optional component.
	owned := projectNamespace("monitoring", "monitoring")
	client := fake.NewClientset(kipperNamespace(), owned)
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"root@test.com":"admin"}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{}, ownersFor(t, owned))
	if access, ok := r.Resolve(context.Background(), "root@test.com", "monitoring"); !ok || !access.Allows("terminal.open") {
		t.Error("a project must keep control of a namespace it owns")
	}
	if access, _ := r.Resolve(context.Background(), "root@test.com", "velero"); access.Allows("terminal.open") {
		t.Error("a system namespace that does not exist yet must stay closed")
	}
}

func TestALeftoverLabelDoesNotOpenASystemNamespace(t *testing.T) {
	labeled := projectNamespace("monitoring", "shop")
	labeled.UID = "current"
	for name, claims := range map[string][]kipperv1.NamespaceClaim{
		"no claim": nil, "a claim on a deleted namespace": {{Name: "monitoring", UID: "former"}},
	} {
		scheme := runtime.NewScheme()
		for _, add := range []func(*runtime.Scheme) error{kipperv1.AddToScheme, corev1.AddToScheme} {
			if err := add(scheme); err != nil {
				t.Fatal(err)
			}
		}
		owners := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(labeled.DeepCopy(), &kipperv1.Project{
			ObjectMeta: metav1.ObjectMeta{Name: "shop"},
			Status:     kipperv1.ProjectStatus{NamespaceClaims: claims, Namespaces: []string{"monitoring"}},
		}).Build()
		roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"root@test.com":"admin"}`)))
		r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace(), labeled), roles, stubMembers{}, owners)
		if access, _ := r.Resolve(context.Background(), "root@test.com", "monitoring"); access.Allows("terminal.open") {
			t.Errorf("%s: the label alone opened the namespace", name)
		}
	}
}
