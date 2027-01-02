package middleware

import (
	"context"
	"fmt"
	"sync"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/console-api/internal/nsowner"
	"github.com/getkipper/kipper/controller/pkg/capability"
	"github.com/getkipper/kipper/controller/pkg/platform"
)

// ProjectMemberSource returns a project's members as an email->role map.
// found is false when the project does not exist.
type ProjectMemberSource interface {
	ProjectMembers(ctx context.Context, project string) (members map[string]string, found bool, err error)
}

// ProjectAccess describes the caller's project and role. Cluster admins get
// the owner role, with an empty Project for existing unowned namespaces.
// System marks a reserved name without a project claim, even if the namespace
// is absent. Check [ProjectAccess.Allows] because this limits even admins.
type ProjectAccess struct {
	Project string
	Role    string
	IsAdmin bool
	System  bool
}

// ProjectRoleViewer, ProjectRoleDeployer, and ProjectRoleOwner are the role
// names operators supply and projects store. The capability catalog defines
// their permissions.
const (
	ProjectRoleViewer   = "viewer"
	ProjectRoleDeployer = "deployer"
	ProjectRoleOwner    = "owner"
)

// Allows reports whether the role grants the requested capability. Access
// to an unowned system namespace is limited to workloads.read, even for admins.
// Unknown roles grant nothing, consistent with the reconciler.
//
// The built-in roles have nested permissions, but checking the catalog directly
// also supports roles that fall outside that ordering.
func (a ProjectAccess) Allows(required capability.Name) bool {
	if a.System && required != "workloads.read" {
		return false
	}
	return capability.Holds(capability.Role(a.Role), required)
}

// ProjectAccessResolver resolves project roles for cluster admins and project
// members. Only admins can access an existing namespace without an owning
// project, including one without a project label.
type ProjectAccessResolver struct {
	client  kubernetes.Interface
	roles   *RoleStore
	members ProjectMemberSource

	ownersMu      sync.RWMutex
	owners        nsowner.Reader
	ownersRetired bool
	ownersGen     uint64
}

// UseOwners switches ownership lookups to the supplied reader. It ignores
// nil readers and calls after [ProjectAccessResolver.RetireOwners].
//
// The manager supplies its cache after the informers sync, replacing two
// live API reads per labeled namespace with cache reads. Requests can use
// the original client during startup or indefinitely if missing CRDs keep
// the manager from starting.
func (r *ProjectAccessResolver) UseOwners(owners nsowner.Reader) {
	if owners == nil {
		return
	}
	r.ownersMu.Lock()
	defer r.ownersMu.Unlock()
	if r.ownersRetired {
		// Cache sync and manager shutdown run concurrently. A late cache
		// installation would leave the stopped manager's data in use.
		return
	}
	r.owners = owners
	r.ownersGen++
}

// RetireOwners permanently disables reader swaps through UseOwners and
// switches to live if supplied. A nil argument leaves the current reader
// in place. In-flight lookups detect the generation change and retry.
//
// Pass the live client when the manager stops. The manager's informers can
// silently serve stale ownership even as membership updates continue.
// After a transfer, members of the previous project could retain access
// until the process restarts.
func (r *ProjectAccessResolver) RetireOwners(live nsowner.Reader) {
	r.ownersMu.Lock()
	defer r.ownersMu.Unlock()
	r.ownersRetired = true
	if live != nil {
		r.owners = live
	}
	r.ownersGen++
}

// ownerReader returns the reader and its generation under the same lock.
func (r *ProjectAccessResolver) ownerReader() (nsowner.Reader, uint64) {
	r.ownersMu.RLock()
	defer r.ownersMu.RUnlock()
	return r.owners, r.ownersGen
}

// ownersChangedSince reports whether the reader has been swapped since a lookup
// took it.
func (r *ProjectAccessResolver) ownersChangedSince(gen uint64) bool {
	r.ownersMu.RLock()
	defer r.ownersMu.RUnlock()
	return r.ownersGen != gen
}

// NewProjectAccessResolver uses owners for namespace lookups and client to
// distinguish unowned namespaces from missing ones. A nil owners reader
// leaves existing namespaces unowned until a reader is installed.
func NewProjectAccessResolver(client kubernetes.Interface, roles *RoleStore, members ProjectMemberSource, owners nsowner.Reader) *ProjectAccessResolver {
	return &ProjectAccessResolver{
		client:  client,
		roles:   roles,
		members: members,
		owners:  owners,
	}
}

// Resolve returns the caller's access to the namespace's owning project.
// If the namespace is missing, it checks the project with the same name.
// It returns false for unknown users, denied access, and lookup failures.
// Check [ProjectAccess.Allows] before acting, even for admins.
//
// Use [ProjectAccessResolver.ResolveProject] for project names. A namespace
// with the same name can belong to a different project.
func (r *ProjectAccessResolver) Resolve(ctx context.Context, email, namespace string) (ProjectAccess, bool) {
	globalRole := r.roles.GetRole(email)
	if globalRole == "" {
		return ProjectAccess{}, false
	}

	project, owned, err := r.projectForName(ctx, namespace)
	if err != nil {
		return ProjectAccess{}, false
	}
	access, ok := r.resolveProject(ctx, email, project, globalRole)
	access.System = !owned && platform.IsSystemNamespace(namespace)
	return access, ok
}

// ResolveProject checks membership by project name. Cluster admins pass for
// any name. Other callers need a nonempty global role and a recognized role on
// an existing project. Lookup failures deny access.
// Use [ProjectAccessResolver.Resolve] for namespaces to avoid authorizing
// a different project when names collide.
func (r *ProjectAccessResolver) ResolveProject(ctx context.Context, email, project string) (ProjectAccess, bool) {
	return r.resolveProject(ctx, email, project, r.roles.GetRole(email))
}

// resolveProject uses one snapshot of the caller's global role so a change
// during the request cannot produce inconsistent authorization decisions.
func (r *ProjectAccessResolver) resolveProject(ctx context.Context, email, project, globalRole string) (ProjectAccess, bool) {
	if globalRole == "" {
		return ProjectAccess{}, false
	}

	if globalRole == RoleAdmin {
		return ProjectAccess{Project: project, Role: ProjectRoleOwner, IsAdmin: true}, true
	}

	if project == "" {
		return ProjectAccess{}, false
	}

	members, found, err := r.members.ProjectMembers(ctx, project)
	if err != nil || !found {
		return ProjectAccess{}, false
	}
	role, ok := members[email]
	if !ok || !capability.KnownRole(capability.Role(role)) {
		return ProjectAccess{}, false
	}
	return ProjectAccess{Project: project, Role: role}, true
}

// projectForName returns the namespace owner without caching the result.
// If owned is false, project is empty for an existing namespace or the
// supplied name for a missing namespace.
func (r *ProjectAccessResolver) projectForName(ctx context.Context, name string) (project string, owned bool, err error) {
	// The manager can stop during a lookup, leaving its cache stale. Retry
	// if the reader changed. Four attempts cover the usual two swaps when
	// the cache starts and stops, with a bound to avoid retrying forever.
	settled := false
	for attempt := 0; attempt < 4 && !settled; attempt++ {
		owners, gen := r.ownerReader()
		project, owned, err = nsowner.Of(ctx, owners, name)
		if err != nil {
			return "", false, err
		}
		settled = !r.ownersChangedSince(gen)
	}
	if !settled {
		return "", false, fmt.Errorf("resolving the owner of namespace %s: the ownership reader changed during every attempt", name)
	}
	if owned {
		return project, true, nil
	}

	// Only a missing namespace can fall back to a project of the same name.
	if _, err := r.client.CoreV1().Namespaces().Get(ctx, name, metav1.GetOptions{}); err != nil {
		if apierrors.IsNotFound(err) {
			return name, false, nil
		}
		return "", false, err
	}
	return "", false, nil
}
