package middleware

import (
	"context"
	"strconv"
	"testing"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"

	corev1 "k8s.io/api/core/v1"
	k8serrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	"github.com/getkipper/kipper/console-api/internal/nsowner"
	"github.com/getkipper/kipper/controller/pkg/capability"
	kipperlabels "github.com/getkipper/kipper/controller/pkg/labels"
)

// stubMembers is an in-memory ProjectMemberSource for tests.
type stubMembers map[string]map[string]string

func (s stubMembers) ProjectMembers(_ context.Context, project string) (map[string]string, bool, error) {
	m, ok := s[project]
	return m, ok, nil
}

func projectNamespace(name, project string) *corev1.Namespace {
	return &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name:   name,
			Labels: map[string]string{kipperlabels.Project: project},
		},
	}
}

func TestProjectAccess_Allows(t *testing.T) {
	tests := []struct {
		role     string
		required capability.Name
		want     bool
	}{
		{"owner", "kipper.write", true},
		{"deployer", "kipper.write", true},
		{"viewer", "kipper.write", false},
		{"deployer", "kipper.read", true},
		{"owner", "members.manage", true},
		{"deployer", "members.manage", false},
		{"viewer", "project.read", true},
		{"", "project.read", false},
		{"viewer", "", false},
		// A role this build does not know holds nothing. It reaches a Project
		// through kubectl, a restore, or a cluster that had it, and the gate
		// answers the same way the reconciler does: no binding, no capability.
		{"auditor", "project.read", false},
		{"auditor", "kipper.write", false},
	}
	for _, tt := range tests {
		a := ProjectAccess{Role: tt.role}
		if got := a.Allows(tt.required); got != tt.want {
			t.Errorf("Allows(role=%q, capability=%q) = %v, want %v", tt.role, tt.required, got, tt.want)
		}
	}
}

// A cluster admin is not a project member, and the gate has to admit them
// anyway. They resolve as owner, which holds the whole catalogue, so nothing
// else is needed — but a route reachable by no project member at all would be
// a route the admin column could not reach either.
func TestProjectAccess_AdminHoldsEveryCapability(t *testing.T) {
	a := ProjectAccess{Role: ProjectRoleOwner, IsAdmin: true}
	for _, c := range capability.All() {
		if !a.Allows(c.Name) {
			t.Errorf("a cluster admin is refused %s", c.Name)
		}
	}
}

// The resolver used to cache namespace-to-project answers for a minute, and
// that cache had to be bounded because an authenticated caller could grow it by
// probing random names.
//
// There is no cache now, so there is nothing to bound and nothing to go stale:
// a namespace whose ownership has been withdrawn stops authorising on the next
// request rather than at the end of a TTL. This keeps the probing case
// exercised, because the answer for a name nothing owns still has to be right.
func TestProbingNamesNothingOwnsAnswersConsistently(t *testing.T) {
	client := fake.NewClientset(kipperNamespace())
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{}, ownersFor(t))
	ctx := context.Background()

	for i := 0; i < 100; i++ {
		name := "ghost-" + strconv.Itoa(i)
		got, _, err := r.projectForName(ctx, name)
		if err != nil {
			t.Fatalf("projectForName(%s): %v", name, err)
		}
		if got != name {
			t.Fatalf("projectForName(%s) = %q; a name with no namespace is a project name, which is how a project is reached before its namespace exists", name, got)
		}
	}
}
func TestProjectAccessResolver_Resolve(t *testing.T) {
	client := fake.NewClientset(
		kipperNamespace(),
		projectNamespace("blog", "blog"),
		projectNamespace("blog-test", "blog"),
		projectNamespace("shop", "shop"),
		// A multi-environment project: its namespaces are all suffixed, so no
		// namespace matches the bare project name "team".
		projectNamespace("team-prod", "team"),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}},
	)
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(
		`{"root@test.com":"admin","dev@test.com":"member","viewer@test.com":"member","outsider@test.com":"member","lead@test.com":"member"}`,
	)))
	members := stubMembers{
		"blog": {"dev@test.com": "deployer", "viewer@test.com": "viewer"},
		"shop": {"dev@test.com": "owner"},
		"team": {"lead@test.com": "owner"},
	}
	r := NewProjectAccessResolver(client, roles, members, ownersFor(t,
		projectNamespace("blog", "blog"),
		projectNamespace("blog-test", "blog"),
		projectNamespace("shop", "shop"),
		projectNamespace("team-prod", "team"),
	))
	ctx := context.Background()

	tests := []struct {
		name      string
		email     string
		namespace string
		wantOK    bool
		wantRole  string
		wantAdmin bool
	}{
		{"admin on any project", "root@test.com", "blog", true, "owner", true},
		{"admin on system namespace", "root@test.com", "kube-system", true, "owner", true},
		{"deployer in their project", "dev@test.com", "blog", true, "deployer", false},
		{"deployer in project env namespace", "dev@test.com", "blog-test", true, "deployer", false},
		{"owner in another project", "dev@test.com", "shop", true, "owner", false},
		{"multi-env project reached by project name", "lead@test.com", "team", true, "owner", false},
		{"multi-env project reached by env namespace", "lead@test.com", "team-prod", true, "owner", false},
		{"viewer role resolves to viewer", "viewer@test.com", "blog", true, "viewer", false},
		{"member of no projects denied", "outsider@test.com", "blog", false, "", false},
		{"non-member on foreign project denied", "viewer@test.com", "shop", false, "", false},
		{"non-admin on system namespace denied", "dev@test.com", "kube-system", false, "", false},
		{"unknown user denied", "ghost@test.com", "blog", false, "", false},
		{"nonexistent namespace denied for non-admin", "dev@test.com", "ghost-ns", false, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := r.Resolve(ctx, tt.email, tt.namespace)
			if ok != tt.wantOK {
				t.Fatalf("Resolve ok = %v, want %v", ok, tt.wantOK)
			}
			if !ok {
				return
			}
			if got.Role != tt.wantRole {
				t.Errorf("role = %q, want %q", got.Role, tt.wantRole)
			}
			if got.IsAdmin != tt.wantAdmin {
				t.Errorf("isAdmin = %v, want %v", got.IsAdmin, tt.wantAdmin)
			}
		})
	}
}

// Namespace names are not unique across projects: project "shop" with an
// environment "prod" and project "shop-prod" with a default environment both
// resolve to the namespace "shop-prod". The reconciler refuses to adopt a
// namespace another project already owns, which contains that collision in the
// cluster — but the project-level /projects/{name} handlers act on the Project
// of that name, so resolving the segment through the namespace label would admit
// shop's owner to shop-prod's Project and lock shop-prod's own owner out of it.
// The namespace-level handlers on the same subtree need the opposite answer,
// which is why the two scopes exist.
func TestResolveProject_NamesTheProjectRatherThanWhoeverOwnsTheNamespace(t *testing.T) {
	client := fake.NewClientset(
		kipperNamespace(),
		// shop got there first, so the namespace carries its label.
		projectNamespace("shop-prod", "shop"),
	)
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(
		`{"shopowner@test.com":"deployer","sprowner@test.com":"deployer","root@test.com":"admin"}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{
		"shop":      {"shopowner@test.com": ProjectRoleOwner},
		"shop-prod": {"sprowner@test.com": ProjectRoleOwner},
	}, ownersFor(t,
		projectNamespace("shop-prod", "shop"),
	))
	ctx := context.Background()

	access, ok := r.ResolveProject(ctx, "sprowner@test.com", "shop-prod")
	if !ok {
		t.Fatal("shop-prod's own owner must reach shop-prod")
	}
	if access.Project != "shop-prod" || access.Role != ProjectRoleOwner {
		t.Errorf("resolved to %q as %q, want shop-prod as owner", access.Project, access.Role)
	}

	if _, ok := r.ResolveProject(ctx, "shopowner@test.com", "shop-prod"); ok {
		t.Error("owning the namespace shop-prod must not confer authority over the project shop-prod")
	}

	// The namespace path still answers with the project that owns it, which is
	// what routes naming a real namespace depend on.
	nsAccess, ok := r.Resolve(ctx, "shopowner@test.com", "shop-prod")
	if !ok || nsAccess.Project != "shop" {
		t.Errorf("Resolve on the namespace = %q (ok=%v), want shop", nsAccess.Project, ok)
	}
}

// A project whose environments are all suffixed has no namespace matching its
// bare name, and an admin is not a member of anything. Both reached the project
// through the old namespace lookup, so both need to keep working without it.
func TestResolveProject_MultiEnvironmentProjectsAndAdmins(t *testing.T) {
	client := fake.NewClientset(kipperNamespace(), projectNamespace("team-prod", "team"))
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(
		`{"lead@test.com":"deployer","root@test.com":"admin","ghost@test.com":""}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{
		"team": {"lead@test.com": ProjectRoleOwner},
	}, ownersFor(t,
		projectNamespace("team-prod", "team"),
	))
	ctx := context.Background()

	if access, ok := r.ResolveProject(ctx, "lead@test.com", "team"); !ok || access.Role != ProjectRoleOwner {
		t.Errorf("a member must reach a project with no namespace of its bare name: ok=%v role=%q", ok, access.Role)
	}
	access, ok := r.ResolveProject(ctx, "root@test.com", "team")
	if !ok || !access.IsAdmin || access.Role != ProjectRoleOwner {
		t.Errorf("an admin acts as owner on any project: ok=%v admin=%v role=%q", ok, access.IsAdmin, access.Role)
	}
	if _, ok := r.ResolveProject(ctx, "nobody@test.com", "team"); ok {
		t.Error("an unknown user must be denied")
	}
	if _, ok := r.ResolveProject(ctx, "lead@test.com", "ghost"); ok {
		t.Error("a project that does not exist must be denied")
	}
	if _, ok := r.ResolveProject(ctx, "lead@test.com", ""); ok {
		t.Error("an empty project name must be denied")
	}
}

// Resolve keeps answering exactly as it did before ResolveProject was split out
// of it, since every namespace-scoped route still depends on it. The admin cases
// are the ones a refactor can quietly change: an admin is a member of nothing,
// so they pass on the strength of the global role alone.
func TestResolve_AdminSemanticsAreUnchanged(t *testing.T) {
	client := fake.NewClientset(
		kipperNamespace(),
		projectNamespace("blog", "blog"),
		// A namespace no Kipper project owns, like a system one.
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "unowned"}},
	)
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(
		`{"root@test.com":"admin","dev@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(client, roles, stubMembers{
		"blog":       {"dev@test.com": ProjectRoleDeployer},
		"memberless": {},
	}, ownersFor(t,
		projectNamespace("blog", "blog"),
	))
	ctx := context.Background()

	access, ok := r.Resolve(ctx, "root@test.com", "unowned")
	if !ok || !access.IsAdmin || access.Project != "" {
		t.Errorf("admin on an unlabelled namespace = (ok=%v admin=%v project=%q), want allowed with no project",
			ok, access.IsAdmin, access.Project)
	}

	access, ok = r.Resolve(ctx, "root@test.com", "ghost-ns")
	if !ok || !access.IsAdmin || access.Project != "ghost-ns" {
		t.Errorf("admin on a namespace that does not exist = (ok=%v admin=%v project=%q), want allowed with the name itself",
			ok, access.IsAdmin, access.Project)
	}

	if _, ok := r.Resolve(ctx, "dev@test.com", "unowned"); ok {
		t.Error("a non-admin must not reach a namespace no project owns")
	}

	// A project that exists but lists nobody denies every non-admin, and still
	// admits an admin. This is the case that would break if ResolveProject
	// started proving the Project CR exists.
	if _, ok := r.ResolveProject(ctx, "dev@test.com", "memberless"); ok {
		t.Error("a project with no members must admit no non-admin")
	}
	if _, ok := r.ResolveProject(ctx, "root@test.com", "memberless"); !ok {
		t.Error("an admin reaches a project with no members")
	}
}

// The resolver is the gate every guarded project route runs through, so its
// answer for a role this build does not know is the one that matters most.
//
// It must be no. A member holding such a role holds nothing: the projection
// binds them nowhere, the project index hides the project from them, and this
// refuses them. All three have to agree, because a role arrives by kubectl, by
// a restore, or by a migration from a cluster that had it, and none of those
// asks this build's permission first.
func TestTheResolverRefusesARoleThisBuildDoesNotKnow(t *testing.T) {
	members := stubMembers{"blog": {
		"lead@test.com":     ProjectRoleOwner,
		"stranger@test.com": "acme.support",
	}}
	client := fake.NewClientset(kipperNamespace(), projectNamespace("blog", "blog"))
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(
		`{"lead@test.com":"member","stranger@test.com":"member"}`,
	)))
	resolver := NewProjectAccessResolver(client, roles, members, ownersFor(t,
		projectNamespace("blog", "blog"),
	))

	if _, ok := resolver.Resolve(context.Background(), "stranger@test.com", "blog"); ok {
		t.Error("the resolver admitted a member holding a role it does not know; nothing else grants them anything, so this would be their only access")
	}

	access, ok := resolver.Resolve(context.Background(), "lead@test.com", "blog")
	if !ok {
		t.Fatal("the resolver refused the owner, so it is refusing everybody rather than the unknown role")
	}
	if access.Role != ProjectRoleOwner {
		t.Errorf("the owner resolved as %q", access.Role)
	}
}

// ownersFor builds the owner reader from the namespaces a test declares, with
// a Project claiming each one.
//
// Namespace ownership is now the claim rather than the label, so a fixture that
// sets only the label describes a cluster that cannot happen without somebody
// having forged it. Deriving the projects from the namespaces keeps the two
// consistent by construction: whatever a test says the label is, the project of
// that name holds the namespace.
func ownersFor(t *testing.T, namespaces ...*corev1.Namespace) nsowner.Reader {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := kipperv1.AddToScheme(scheme); err != nil {
		t.Fatalf("registering the kipper scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("registering the core scheme: %v", err)
	}

	claims := map[string][]kipperv1.NamespaceClaim{}
	objs := make([]crclient.Object, 0, len(namespaces))
	for _, ns := range namespaces {
		ns := ns.DeepCopy()
		if ns.UID == "" {
			ns.UID = types.UID(ns.Name + "-uid")
		}
		objs = append(objs, ns)
		if project := ns.Labels[kipperlabels.Project]; project != "" {
			claims[project] = append(claims[project], kipperv1.NamespaceClaim{Name: ns.Name, UID: ns.UID})
		}
	}
	for project, held := range claims {
		objs = append(objs, &kipperv1.Project{
			ObjectMeta: metav1.ObjectMeta{Name: project},
			Status:     kipperv1.ProjectStatus{NamespaceClaims: held},
		})
	}
	return crfake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
}

// The resolver reads a namespace and a Project on every gated request. Until
// the manager's cache is warm those are two live API calls; once it is, they
// are two informer reads. The swap has to be safe while requests are in flight,
// because that is exactly when it happens.
func TestResolverReadsThroughTheCacheOnceItIsWarm(t *testing.T) {
	direct := &countingReader{}
	cached := &countingReader{}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace()), roles, stubMembers{}, direct)

	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")
	if direct.calls == 0 {
		t.Fatal("the resolver did not read through the reader it was built with")
	}
	before := cached.calls

	r.UseOwners(cached)
	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if cached.calls == before {
		t.Error("the resolver kept reading directly after the cache was offered")
	}
}

// A manager that never starts — a cluster whose CRDs have not been applied yet
// is the documented case — must leave the resolver working. Refusing to
// authorize until an informer syncs would take the console down on exactly the
// cluster that comment protects.
func TestResolverKeepsWorkingWhenNoCacheEverArrives(t *testing.T) {
	direct := &countingReader{}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace()), roles, stubMembers{}, direct)

	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if direct.calls == 0 {
		t.Error("the resolver stopped reading when no cache was ever offered")
	}
}

type countingReader struct {
	calls int
	// onGet runs after the call is counted, so a test can move the world
	// between a reader being taken and the lookup finishing.
	onGet func()
}

func (c *countingReader) Get(_ context.Context, _ crclient.ObjectKey, _ crclient.Object, _ ...crclient.GetOption) error {
	c.calls++
	if c.onGet != nil {
		c.onGet()
	}
	return k8serrors.NewNotFound(schema.GroupResource{Resource: "namespaces"}, "shop-prod")
}

// Two goroutines offer readers and neither orders against the other: the
// manager's cache arrives when its informers sync, and the live client comes
// back when the manager stops. A manager that dies in the window between its
// cache syncing and the swap landing would otherwise have its frozen cache
// installed last, with no later event to take it out again.
func TestACacheOfferedAfterTheManagerStoppedIsRefused(t *testing.T) {
	direct := &countingReader{}
	stopped := &countingReader{}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace()), roles, stubMembers{}, direct)

	r.RetireOwners(direct)
	r.UseOwners(stopped)

	before := stopped.calls
	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if stopped.calls != before {
		t.Error("a stopped manager's cache was installed after it had been withdrawn")
	}
	if direct.calls == 0 {
		t.Error("the resolver stopped reading live after the cache was withdrawn")
	}
}

// The ordinary order still works: cache in while the manager runs, live again
// when it stops.
func TestTheCacheIsUsedWhileTheManagerRunsAndDroppedWhenItStops(t *testing.T) {
	direct := &countingReader{}
	cached := &countingReader{}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace()), roles, stubMembers{}, direct)

	r.UseOwners(cached)
	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")
	if cached.calls == 0 {
		t.Fatal("the cache was not used while the manager was running")
	}

	r.RetireOwners(direct)
	was := cached.calls
	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if cached.calls != was {
		t.Error("the resolver kept reading a cache whose manager had stopped")
	}
}

// Taking the reader is atomic and the lookup that follows is not. A request
// that took the manager's cache and was descheduled would otherwise finish both
// its reads through a cache whose manager had stopped in the meantime, and
// answer from whatever those informers last saw.
func TestALookupThatBeganOnAWithdrawnCacheIsRedone(t *testing.T) {
	direct := &countingReader{}
	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	r := NewProjectAccessResolver(fake.NewClientset(kipperNamespace()), roles, stubMembers{}, direct)

	// A cache that withdraws itself the moment it is read, standing in for the
	// manager dying between the reader being taken and the lookup running.
	withdrawing := &countingReader{}
	withdrawing.onGet = func() {
		if withdrawing.calls == 1 {
			r.RetireOwners(direct)
		}
	}
	r.UseOwners(withdrawing)

	before := direct.calls
	_, _ = r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if direct.calls == before {
		t.Error("a lookup that began on a cache withdrawn under it was not redone against the live reader")
	}
}

// hookReader delegates to a real reader and runs a hook after each read, so a
// test can swap the resolver's reader between one being taken and its lookup
// finishing.
type hookReader struct {
	inner nsowner.Reader
	calls int
	onGet func()
}

func (h *hookReader) Get(ctx context.Context, key crclient.ObjectKey, obj crclient.Object, opts ...crclient.GetOption) error {
	err := h.inner.Get(ctx, key, obj, opts...)
	h.calls++
	if h.onGet != nil {
		h.onGet()
	}
	return err
}

// A process swaps its owner reader twice: the manager's cache arrives, and the
// cache is withdrawn when the manager stops. A single request slow enough to
// span both had every read invalidated under it, and the answer it carried out
// was the one the withdrawn cache gave — which is the cache's last view of who
// owned a namespace, not the cluster's.
func TestARequestSpanningBothReaderSwapsAnswersFromTheLiveReader(t *testing.T) {
	live := ownersFor(t, projectNamespace("shop-prod", "shop"))
	// The cache's frozen view: it still has the namespace under its former
	// owner, who is this caller's own project.
	withdrawn := ownersFor(t, projectNamespace("shop-prod", "former"))

	roles := NewRoleStore(fake.NewClientset(kipperNamespace(), roleConfigMap(`{"someone@test.com":"deployer"}`)))
	members := stubMembers{
		"shop":   {},
		"former": {"someone@test.com": ProjectRoleOwner},
	}

	var r *ProjectAccessResolver
	hookedLive := &hookReader{inner: live}
	hookedCache := &hookReader{inner: withdrawn}
	hookedLive.onGet = func() {
		if hookedLive.calls == 1 {
			r.UseOwners(hookedCache)
		}
	}
	hookedCache.onGet = func() {
		if hookedCache.calls == 1 {
			r.RetireOwners(hookedLive)
		}
	}
	r = NewProjectAccessResolver(fake.NewClientset(kipperNamespace(), projectNamespace("shop-prod", "shop")), roles, members, hookedLive)

	access, ok := r.Resolve(context.Background(), "someone@test.com", "shop-prod")

	if ok {
		t.Errorf("a request spanning both reader swaps was answered from the withdrawn cache: it granted %s on project %q", access.Role, access.Project)
	}
	if hookedCache.calls == 0 {
		t.Fatal("the test never read through the cache, so it is not exercising the interleaving it describes")
	}
}
