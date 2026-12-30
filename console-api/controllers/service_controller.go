package controllers

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	stderrors "errors"
	"fmt"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/tools/record"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/console-api/internal/resourcebounds"
	"github.com/getkipper/kipper/console-api/serviceui"
	"github.com/getkipper/kipper/console-api/share"
	"github.com/getkipper/kipper/console-api/uisession"
	"github.com/getkipper/kipper/controller/pkg/datavolume"
	kipperlabels "github.com/getkipper/kipper/controller/pkg/labels"
	"github.com/getkipper/kipper/controller/pkg/platform"
	"github.com/getkipper/kipper/controller/pkg/secretname"
	"github.com/getkipper/kipper/controller/pkg/servicecatalog"
	"github.com/getkipper/kipper/controller/pkg/stranded"
)

// ServiceFinalizer holds a deleting Service until its cleanup has finished. The
// console adds it along with the delete-data annotation, because a CR that has
// never been reconciled carries neither, and without it the API server would
// take the service away before anything had destroyed its data.
const ServiceFinalizer = "kipper.run/service-cleanup"

// ServiceReconciler reconciles a Service CR.
type ServiceReconciler struct {
	client.Client
	// APIReader is an uncached reader, used for the resource recommendation so
	// a missing permission never starts a cache that cannot sync.
	APIReader client.Reader
	Scheme    *runtime.Scheme
	// Writer is the controller Lease identity recorded on service StatefulSets.
	Writer string
	// Domain is the cluster's base domain (e.g. "example.com"). Used
	// to build per-service UI hostnames as <svc>-<namespace>.<Domain>.
	// Empty disables UI ingress reconciliation — services still come
	// up, they just aren't reachable from the browser.
	Domain string
	// ConsoleAuthCheckURL is the absolute URL of the console-api's
	// /auth/check forwardAuth endpoint, used by Traefik middlewares
	// to gate UI ingress traffic. Typically
	// https://console.<Domain>/api/v1/auth/check.
	ConsoleAuthCheckURL string
	// ShareGrants revokes a deleted service's share links during
	// finalization, before the UI Ingress teardown. Production always
	// sets it (a nil store is a fatal misconfiguration at startup). A nil
	// store here makes finalization fail closed — the finalizer is
	// retained and deletion errors — so only non-deleting unit fixtures
	// may leave it unset.
	ShareGrants *share.GrantStore
	// RouteNames says whether this process may publish a UI route that does
	// not exist yet. Nil disables tenant route-name reservations.
	RouteNames             *RouteNameGate
	Recorder               record.EventRecorder
	watchesLonghornVolumes bool
}

func (r *ServiceReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var svc kipperv1.Service
	if err := r.Get(ctx, req.NamespacedName, &svc); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	if !svc.DeletionTimestamp.IsZero() {
		logger.Info("cleaning up service resources", "service", svc.Name)
		done, reason, err := r.cleanUp(ctx, &svc)
		if err != nil {
			r.reportCleanupBlocked(ctx, &svc, err, reason)
			return ctrl.Result{}, err
		}
		// The step that failed has succeeded, so the reason it left behind is
		// no longer true. A service waiting normally for its workload to stop
		// would otherwise keep telling an operator it is blocked on something
		// that cleared several passes ago.
		r.retractCleanupBlocked(ctx, &svc)
		if !done {
			return ctrl.Result{RequeueAfter: destroyDataInterval}, nil
		}
		controllerutil.RemoveFinalizer(&svc, ServiceFinalizer)
		controllerutil.RemoveFinalizer(&svc, DataFinalizer)
		return ctrl.Result{}, r.Update(ctx, &svc)
	}

	if !controllerutil.ContainsFinalizer(&svc, ServiceFinalizer) {
		controllerutil.AddFinalizer(&svc, ServiceFinalizer)
		if err := r.Update(ctx, &svc); err != nil {
			return ctrl.Result{}, err
		}
	}

	if err := r.reconcileCredentialsSecret(ctx, &svc); err != nil {
		// Record permanent credential failures on the Service before returning,
		// since this path exits before updateStatus. Transient API failures remain
		// retryable errors rather than operator-action conditions.
		if reason, permanent := permanentCredentialsFailure(err); permanent {
			r.reportCredentialsBlocked(ctx, &svc, err, reason)
		}
		return ctrl.Result{}, fmt.Errorf("reconciling credentials secret: %w", err)
	}
	// Retracted here rather than at the end of the reconcile, because this is
	// where the thing it describes stopped being true. Deferring it to the last
	// step means a later failure, a quota or a timeout on the StatefulSet, keeps
	// the object blaming credentials that are fine.
	if err := r.retractCredentialsBlocked(ctx, &svc); err != nil {
		return ctrl.Result{}, fmt.Errorf("retracting the credentials condition: %w", err)
	}

	if err := r.reconcileStatefulSet(ctx, &svc); err != nil {
		if stderrors.Is(err, errAwaitingCertificate) {
			return ctrl.Result{RequeueAfter: tlsIssuanceRetry}, nil
		}
		var gate *storageGateError
		if stderrors.As(err, &gate) {
			return ctrl.Result{RequeueAfter: storageRefreshUnsettled}, r.reportStorageGate(ctx, &svc, gate)
		}
		r.reportNameTaken(ctx, &svc, err)
		return ctrl.Result{}, fmt.Errorf("reconciling statefulset: %w", err)
	}
	if err := r.reconcileHeadlessService(ctx, &svc); err != nil {
		r.reportNameTaken(ctx, &svc, err)
		return ctrl.Result{}, fmt.Errorf("reconciling headless service: %w", err)
	}
	// Retracted where the thing it describes stopped being true: both objects
	// this service needs under its own name are now its own. An operator who
	// cleared the collision the message named would otherwise be told the name
	// is taken by a service that has been running since.
	r.retractNameTaken(ctx, &svc)

	if err := r.reconcileUIIngress(ctx, &svc); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling ui ingress: %w", err)
	}

	if err := r.reconcileUINetworkPolicy(ctx, &svc); err != nil {
		return ctrl.Result{}, fmt.Errorf("reconciling ui network policy: %w", err)
	}

	if err := r.updateStatus(ctx, &svc); err != nil {
		return ctrl.Result{}, fmt.Errorf("updating status: %w", err)
	}
	dumpRetry, err := r.reportDumpVolume(ctx, &svc)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("reporting the dump volume: %w", err)
	}
	lookAgain, err := r.replaceStuckPod(ctx, &svc)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("replacing the pod that is not ready: %w", err)
	}

	after := serviceRouteNameRetry(&svc)
	// Polling keeps copy status current because Longhorn replicas and nodes are not watched.
	after = earliest(after, storageRequeue(svc.Status.Conditions))
	after = earliest(after, dumpRetry)
	// Poll after deletion conflicts and during startup because pod changes
	// do not trigger reconciliation.
	if lookAgain && (after == 0 || after > pendingPodRetry) {
		after = pendingPodRetry
	}
	return ctrl.Result{RequeueAfter: after}, nil
}

// serviceRouteNameRetry returns the retry delay for name or host conflicts so
// freed names and hosts can be claimed. It returns zero for other conditions.
func serviceRouteNameRetry(svc *kipperv1.Service) time.Duration {
	if c := meta.FindStatusCondition(svc.Status.Conditions, kipperv1.ConditionRouteReady); c != nil &&
		(c.Reason == reasonRouteNameTaken || c.Reason == reasonUIHostUnavailable) {
		return routeNameTakenRetry
	}
	return 0
}

func (r *ServiceReconciler) reconcileCredentialsSecret(ctx context.Context, svc *kipperv1.Service) error {
	secretName := secretname.ServiceCredentials(svc.Name)

	var existing corev1.Secret
	err := r.Get(ctx, types.NamespacedName{Name: secretName, Namespace: svc.Namespace}, &existing)
	if err == nil {
		// Require the same ownership as bindings so the engine uses credentials
		// its workloads can read. This catches name collisions and stale owner
		// references after a restore; Secret writers can change the reference.
		if owner := metav1.GetControllerOf(&existing); owner == nil || owner.UID != svc.UID {
			return &credentialsNotOursError{Secret: secretName}
		}
		return r.repairCredentials(ctx, &existing, svc)
	}
	if !errors.IsNotFound(err) {
		return err
	}

	if err := r.refuseToMintOverExistingData(ctx, svc, ""); err != nil {
		return err
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secretName,
			Namespace: svc.Namespace,
			Labels:    serviceLabels(svc),
		},
		Data: credentialData(svc, generatePassword()),
	}

	if err := controllerutil.SetControllerReference(svc, secret, r.Scheme); err != nil {
		return err
	}

	return r.Create(ctx, secret)
}

// credentialData is every key a credentials Secret of this service type carries,
// with password filling whichever one holds the secret material. One definition,
// because a Secret is built twice: minted when there is none, and restored key
// by key when one comes back from a restore with keys missing.
func credentialData(svc *kipperv1.Service, password string) map[string][]byte {
	catalog := serviceCatalog(svc.Spec.Type)
	host := fmt.Sprintf("%s.%s.svc.cluster.local", svc.Name, svc.Namespace)

	var data map[string][]byte
	if svc.Spec.Type == "minio" {
		// MinIO is S3: bound apps want a single endpoint URL plus an
		// access key / secret key, not host/port/user/pass. The
		// endpoint is composed here because a bound app receives its
		// environment through envFrom, and the kubelet passes those
		// values straight into the container without expanding
		// anything in them. $(VAR) is expanded only in a container's
		// own env, command and args, so an app cannot assemble the
		// endpoint from HOST and PORT wherever Kipper puts them.
		//
		// A template resolves it now — ENDPOINT=http://${S3_HOST}:${S3_PORT}
		// is rendered before the pod sees it — so this is the default
		// rather than the only route.
		//
		// The rule the other way round still holds for anything added
		// to directEnv: link addresses and runtime variables are
		// container env, so the kubelet does expand $(VAR) in them,
		// against every envFrom value as well as their own.
		data = map[string][]byte{
			"ENDPOINT":   []byte(fmt.Sprintf("http://%s:%d", host, catalog.port)),
			"ACCESS_KEY": []byte("kipper"),
			"SECRET_KEY": []byte(password),
		}
	} else {
		data = map[string][]byte{
			"HOST": []byte(host),
			"PORT": []byte(fmt.Sprintf("%d", catalog.port)),
		}
		// A service started without authentication gets no credentials.
		// Minting them anyway put a generated password into every bound
		// workload for a server that never asks for one, and redis does
		// worse than ignore it: it answers AUTH with an error when no
		// password is set, so redis://:${REDIS_PASSWORD}@host fails to
		// connect and names the wrong cause.
		if servicecatalog.HasAuth(svc.Spec.Type) {
			data["USERNAME"] = []byte(defaultEngineUsername)
			data["PASSWORD"] = []byte(password)
		}
		// Type-specific defaults: NAME=app for databases, VHOST=/ for
		// rabbitmq, nothing for minio (buckets are per-binding, not a
		// single logical namespace).
		for k, v := range kipperv1.CredentialDefaults(svc.Spec.Type) {
			data[k] = []byte(v)
		}
	}
	return data
}

// secretCredentialKey names the one key in a credentials Secret that cannot be
// worked out again from the Service. Everything else is derived from the
// service's own name, namespace and type. An empty answer means the type
// authenticates nobody, so its whole Secret is reconstructible.
func secretCredentialKey(svcType string) string {
	if !servicecatalog.HasAuth(svcType) {
		return ""
	}
	if svcType == "minio" {
		return "SECRET_KEY"
	}
	return "PASSWORD"
}

// refuseToMintOverExistingData treats an existing data PVC as evidence that
// an authenticated service may already be initialized. Require credential
// recovery in that case: generating a new password would leave the database
// and its bound workloads using different credentials.
func (r *ServiceReconciler) refuseToMintOverExistingData(ctx context.Context, svc *kipperv1.Service, missing string) error {
	// A server that asks for no credential cannot be locked out by one. Its
	// Secret is HOST and PORT, both derived from the service's own name and its
	// type's port, so minting it again produces the same two values the volume
	// was already being served under. Refusing would strand a restored redis,
	// opensearch or mailhog permanently, and this refusal's remedy is to delete
	// the volume.
	if !servicecatalog.HasAuth(svc.Spec.Type) {
		return nil
	}
	initialised, err := r.serviceHasData(ctx, svc)
	if err != nil || !initialised {
		return err
	}
	return &credentialsMissingError{
		Service: svc.Name, Claim: dataClaim(svc.Name),
		Secret: secretname.ServiceCredentials(svc.Name), Key: missing,
	}
}

// dataClaim is the volume a service keeps its data on. The StatefulSet's claim
// template is named "data" and it runs a single replica.
func dataClaim(service string) string {
	return fmt.Sprintf("data-%s-0", service)
}

// serviceHasData says whether an engine has already initialised and made up its
// mind about its credentials. A genuinely new service has no volume, and a
// deleted one has its volumes removed alongside it, so this is only true where
// the data and the credentials have come apart.
func (r *ServiceReconciler) serviceHasData(ctx context.Context, svc *kipperv1.Service) (bool, error) {
	var pvc corev1.PersistentVolumeClaim
	err := r.Get(ctx, types.NamespacedName{Name: dataClaim(svc.Name), Namespace: svc.Namespace}, &pvc)
	if errors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// convergedKey says whether the reconciler owns a key's value outright, so it is
// recomputed on every pass and overwrites whatever is there.
//
// Address keys locate the service. A Secret restored into another namespace
// carries the old namespace's host, so
// every workload bound to the restored service would open its connections
// against the one it was copied from. SSLROOTCERT locates the managed CA file.
// MinIO's ACCESS_KEY is the root user the StatefulSet passes at every start,
// so the running server answers to that name
// whatever the Secret happens to say.
//
// Nothing else is overwritten. A password, and USERNAME on the types that bake
// it in when they initialise, are what the engine holds rather than anything
// derived from the Service. NAME and VHOST are the operator's to choose.
func convergedKey(svcType, key string) bool {
	switch key {
	case "HOST", "PORT", "ENDPOINT", sslRootCertKey:
		return true
	case "ACCESS_KEY":
		return svcType == "minio"
	}
	return false
}

// engineIdentityKey names the key recording who the engine answers to, where
// that is something it baked in as it initialised rather than something the
// container is handed at every start.
//
// An empty answer means the identity is not the Secret's to remember: minio
// takes its root user from the StatefulSet every time it starts, and a type that
// authenticates nobody has no identity at all.
func engineIdentityKey(svcType string) string {
	if svcType == "minio" || !servicecatalog.HasAuth(svcType) {
		return ""
	}
	return "USERNAME"
}

// credentialKeys is every key this reconciler writes into a credentials Secret,
// across every service type. One of these that the service's own type does not
// want is stale, whether it was minted under an older shape or belongs to
// another type entirely, and envFrom injects it into every bound workload either
// way.
//
// A key that is not on this list is left alone, which covers both an operator's
// own additions and rabbitmq's management URL, written by the CLI's own service
// manager and by nothing here. Adding a key to this list prunes it from every
// Secret that carries it, so a key another writer maintains belongs on it only
// alongside a definition of what this reconciler should write in its place.
func credentialKeys() []string {
	return []string{
		"HOST", "PORT", "USERNAME", "PASSWORD",
		"ENDPOINT", "ACCESS_KEY", "SECRET_KEY",
		"NAME", "VHOST", sslRootCertKey,
	}
}

// carryLegacyMinioCredential moves a minio root credential to the key the server
// reads it from.
//
// MinIO Secrets exist in the shape every authenticating service once shared,
// holding the root credential under PASSWORD, and the container takes
// MINIO_ROOT_PASSWORD from SECRET_KEY. Refusing such a Secret as material that
// cannot be reconstructed would send an operator to a backup, or to deleting the
// volume, while the credential its data was written under sits in the same
// Secret under the other name.
func carryLegacyMinioCredential(secret *corev1.Secret, svcType string) bool {
	if svcType != "minio" || len(secret.Data["SECRET_KEY"]) > 0 || len(secret.Data["PASSWORD"]) == 0 {
		return false
	}
	secret.Data["SECRET_KEY"] = secret.Data["PASSWORD"]
	return true
}

// repairCredentials brings an existing credentials Secret to the shape this
// service type carries, in one write.
//
// Ownership is not readiness. A restore can bring the Secret back with the right
// controller reference and none of the keys a bound workload reads, and taking
// that as reconciled retracts the credentials condition and leaves the pod in
// CreateContainerConfigError with nothing on the object saying why. Address keys
// converge, everything else is filled only where it is missing, and the password
// is the one key that cannot be worked out again: over an initialised volume the
// engine already knows the old one, so that case is refused exactly as a Secret
// deleted outright is.
func (r *ServiceReconciler) repairCredentials(ctx context.Context, secret *corev1.Secret, svc *kipperv1.Service) error {
	// A Secret created out of band, or drained of its keys, has Data == nil;
	// assigning to a nil map panics.
	if secret.Data == nil {
		secret.Data = map[string][]byte{}
	}

	changed := carryLegacyMinioCredential(secret, svc.Spec.Type)

	desired := credentialData(svc, "")
	published, err := r.serviceCAPublished(ctx, svc)
	if err != nil {
		return fmt.Errorf("checking for the service CA: %w", err)
	}
	if published {
		desired[sslRootCertKey] = []byte(serviceCAPath(svc.Name))
	}

	// The Secret records the engine's password and identity, which the Service
	// spec does not store. Once a volume is initialized, replacing a missing key
	// with a default would give bound workloads credentials the engine rejects.
	// Preserve an existing identity even before initialization because the
	// StatefulSet uses it to start the engine.
	identity := engineIdentityKey(svc.Spec.Type)
	missing := ""
	for _, key := range []string{secretCredentialKey(svc.Spec.Type), identity} {
		if key != "" && len(secret.Data[key]) == 0 {
			missing = key
			break
		}
	}

	if missing != "" {
		initialised, err := r.serviceHasData(ctx, svc)
		if err != nil {
			return err
		}
		switch {
		case initialised && missing != "":
			return &credentialsMissingError{
				Service: svc.Name, Claim: dataClaim(svc.Name),
				Secret: secretname.ServiceCredentials(svc.Name), Key: missing,
			}
		case !initialised:
			if key := secretCredentialKey(svc.Spec.Type); key != "" && len(secret.Data[key]) == 0 {
				desired[key] = []byte(generatePassword())
			}
		}
	}

	for k, v := range desired {
		if convergedKey(svc.Spec.Type, k) {
			if !bytes.Equal(secret.Data[k], v) {
				secret.Data[k] = v
				changed = true
			}
			continue
		}
		if len(secret.Data[k]) > 0 {
			continue
		}
		secret.Data[k] = v
		changed = true
	}
	for _, k := range credentialKeys() {
		if _, wanted := desired[k]; wanted {
			continue
		}
		if _, present := secret.Data[k]; present {
			delete(secret.Data, k)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return r.Update(ctx, secret)
}

// defaultEngineUsername is the account a new service's engine is created with.
const defaultEngineUsername = "kipper"

// engineUsername returns the identity from the service's credentials Secret,
// preserving migrated and older accounts. It defaults to kipper when the engine
// has no identity key or the Secret or identity is missing. Other read errors
// are returned to the caller.
func (r *ServiceReconciler) engineUsername(ctx context.Context, svc *kipperv1.Service) (string, error) {
	if engineIdentityKey(svc.Spec.Type) == "" {
		return defaultEngineUsername, nil
	}
	var secret corev1.Secret
	err := r.Get(ctx, client.ObjectKey{Namespace: svc.Namespace, Name: secretname.ServiceCredentials(svc.Name)}, &secret)
	if errors.IsNotFound(err) {
		return defaultEngineUsername, nil
	}
	if err != nil {
		return "", fmt.Errorf("reading the credentials of %s: %w", svc.Name, err)
	}
	if username := string(secret.Data[engineIdentityKey(svc.Spec.Type)]); username != "" {
		return username, nil
	}
	return defaultEngineUsername, nil
}

func (r *ServiceReconciler) reconcileStatefulSet(ctx context.Context, svc *kipperv1.Service) error {
	if err := storageMoveGate(svc); err != nil {
		return err
	}
	catalog := serviceCatalog(svc.Spec.Type)
	labels := serviceLabels(svc)

	storage := svc.Spec.Storage
	if storage == "" {
		storage = catalog.defaultStorage
	}

	version := svc.Spec.Version
	if version == "" {
		version = catalog.defaultVersion
	}

	image := fmt.Sprintf("%s:%s", catalog.image, version)
	if svc.Spec.Type == "minio" {
		image = servicecatalog.MinIOImage(version)
	}

	username, err := r.engineUsername(ctx, svc)
	if err != nil {
		return err
	}

	containerPorts := []corev1.ContainerPort{{Name: "main", ContainerPort: catalog.port}}
	if catalog.ui != nil {
		containerPorts = append(containerPorts, corev1.ContainerPort{Name: "ui", ContainerPort: catalog.ui.port})
	}
	container := corev1.Container{
		Name:    svc.Name,
		Image:   image,
		Command: catalog.command,
		Args:    catalog.args,
		Ports:   containerPorts,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "data", MountPath: catalog.dataPath},
		},
		ReadinessProbe: readinessProbe(catalog.readiness, username),
	}

	// Start from the type's default profile, then honour any explicit CR
	// fields, so every service pod always declares requests and limits.
	pCPUReq, pCPULim, pMemReq, pMemLim := profileResources(catalog.resourceProfile)
	cpuReq, cpuLim := ResolveResourcePair(svc.Spec.Resources.CPURequest, svc.Spec.Resources.CPULimit, pCPUReq, pCPULim)
	memReq, memLim := ResolveResourcePair(svc.Spec.Resources.MemoryRequest, svc.Spec.Resources.MemoryLimit, pMemReq, pMemLim)
	container.Resources = corev1.ResourceRequirements{
		Requests: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpuReq),
			corev1.ResourceMemory: resource.MustParse(memReq),
		},
		Limits: corev1.ResourceList{
			corev1.ResourceCPU:    resource.MustParse(cpuLim),
			corev1.ResourceMemory: resource.MustParse(memLim),
		},
	}

	container.Env = catalog.envVars(svc.Name, username)

	var podVolumes []corev1.Volume
	if svc.Spec.Type == "mongodb" {
		if err := r.reconcileMongoshConfig(ctx, svc); err != nil {
			return err
		}
		container.VolumeMounts = append(container.VolumeMounts, mongoshConfigMount())
		podVolumes = append(podVolumes, mongoshConfigPodVolume(svc.Name))
	}

	certHash, awaitCertificate, err := r.reconcilePostgresTLS(ctx, svc)
	if err != nil {
		return err
	}

	replicas := int32(1)
	mode, err := clusterStorageMode(ctx, r.Client)
	if err != nil {
		return err
	}
	storageClass := platform.ClaimClassForCopies(mode, svc.Spec.Copies)
	// The dump is transient, so it keeps one copy whatever the data has.
	dumpClass := platform.SingleWriterClass(mode)
	if err := r.gateNewDataClaim(ctx, svc, mode); err != nil {
		return err
	}

	// Init container removes lost+found created by ext4 formatting on Longhorn volumes.
	// MySQL refuses to initialise if the data directory contains any files.
	initCPURequest, initMemoryRequest := servicecatalog.InitContainerRequests()
	initContainers := []corev1.Container{
		{
			Name:    "remove-lost-found",
			Image:   "busybox:1.36",
			Command: []string{"sh", "-c", fmt.Sprintf("rm -rf %s/lost+found", catalog.dataPath)},
			VolumeMounts: []corev1.VolumeMount{
				{Name: "data", MountPath: catalog.dataPath},
			},
			Resources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse(initCPURequest),
					corev1.ResourceMemory: resource.MustParse(initMemoryRequest),
				},
				Limits: corev1.ResourceList{
					corev1.ResourceCPU:    resource.MustParse("100m"),
					corev1.ResourceMemory: resource.MustParse("64Mi"),
				},
			},
		},
	}

	desired := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svc.Name,
			Namespace: svc.Namespace,
			Labels:    labels,
		},
		Spec: appsv1.StatefulSetSpec{
			Replicas:    &replicas,
			ServiceName: svc.Name,
			Selector:    &metav1.LabelSelector{MatchLabels: map[string]string{"app": svc.Name}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: restartStamp(svc)},
				Spec: corev1.PodSpec{
					InitContainers: initContainers,
					Containers:     []corev1.Container{container},
					Volumes:        podVolumes,
				},
			},
			VolumeClaimTemplates: []corev1.PersistentVolumeClaim{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "data"},
					Spec: corev1.PersistentVolumeClaimSpec{
						AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
						StorageClassName: &storageClass,
						Resources: corev1.VolumeResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceStorage: resource.MustParse(storage),
							},
						},
					},
				},
			},
		},
	}

	if certHash != "" {
		applyPostgresTLS(&desired.Spec.Template, svc.Name, image, certHash)
	}
	if wantsConsistentBackups(svc) {
		size, err := resource.ParseQuantity(storage)
		if err != nil {
			return fmt.Errorf("reading the storage size %q: %w", storage, err)
		}
		if err := r.ensureDumpClaim(ctx, svc, dumpClass, size); err != nil {
			return fmt.Errorf("reconciling the dump volume: %w", err)
		}
		applyConsistentBackups(&desired.Spec.Template, svc.Name, svc.Spec.Type, size)
	}

	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing appsv1.StatefulSet
	err = r.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		if awaitCertificate {
			return errAwaitingCertificate
		}
		r.reportTLSRollout(ctx, svc, certHash, nil)
		stampWriter(desired, r.Writer)
		if err := r.Create(ctx, desired); err != nil {
			return err
		}
		if err := r.removeStalePostgresTLS(ctx, svc); err != nil {
			return err
		}
		return r.removeDumpClaim(ctx, svc)
	}
	if err == nil {
		// The same rule the finalizer deletes by, applied before the first
		// write rather than only at the end. Taking a workload over here is
		// what stamps the label that later authorises destroying its volume,
		// so a foreign StatefulSet adopted at this point becomes one Kipper
		// believes it may delete.
		if err := objectIsOurs("workload", &existing, svc); err != nil {
			return err
		}
		if awaitCertificate && tlsRequired(svc) {
			// Rendering without a certificate would drop TLS from a service
			// that requires it, so the running pod stays as it is.
			return nil
		}
		r.reportTLSRollout(ctx, svc, certHash, &existing)
	}
	if err != nil {
		return err
	}

	// Apply recommendations within user bounds. If a quantity cannot be parsed,
	// preserve the live StatefulSet values for resources omitted from the spec.
	if len(existing.Spec.Template.Spec.Containers) > 0 {
		desiredRes := &desired.Spec.Template.Spec.Containers[0].Resources
		liveRes := &existing.Spec.Template.Spec.Containers[0].Resources
		res := svc.Spec.Resources
		if spec, err := resourcebounds.OwnedSpec(res.CPURequest, res.CPULimit, res.MemoryRequest, res.MemoryLimit); err == nil {
			// StatefulSets replace pods in place, so there is no surge.
			if applyTunedResources(ctx, r.hostReader(), tunedWorkload{
				Namespace: svc.Namespace, Kind: "Service", Name: svc.Name, UID: svc.UID, Spec: spec,
				Desired: desiredRes, Live: liveRes, LiveAnnotations: existing.Annotations,
				Replicas: replicasOf(desired.Spec.Replicas),
				InBackup: func() bool { return r.dumpInBackup(ctx, &existing) },
			}) {
				log.FromContext(ctx).Info("a CPU or memory request is above its limit, so the container runs at the limit", "service", svc.Name)
			}
		} else {
			cpuPinned := res.CPURequest != "" || res.CPULimit != ""
			memPinned := res.MemoryRequest != "" || res.MemoryLimit != ""
			preserveUnpinnedResources(desiredRes, *liveRes, cpuPinned, memPinned)
		}
	}
	// The restart stamp has to reach a StatefulSet that already exists, which is
	// the only case that matters: a service is restarted because it is running
	// badly, never because it is new. Merged rather than assigned, so an
	// annotation somebody else put on the template survives the reconcile.
	if stamp := restartStamp(svc); stamp != nil {
		if existing.Spec.Template.Annotations == nil {
			existing.Spec.Template.Annotations = map[string]string{}
		}
		for k, v := range stamp {
			existing.Spec.Template.Annotations[k] = v
		}
	}
	// Refresh labels on older StatefulSets so kip can find their service pods.
	// Merge them to preserve labels added by other controllers or users.
	if existing.Spec.Template.Labels == nil {
		existing.Spec.Template.Labels = map[string]string{}
	}
	for k, v := range desired.Spec.Template.Labels {
		existing.Spec.Template.Labels[k] = v
	}
	existing.Spec.Template.Spec.Containers = desired.Spec.Template.Spec.Containers
	for _, v := range podVolumes {
		existing.Spec.Template.Spec.Volumes = withVolume(existing.Spec.Template.Spec.Volumes, v)
	}
	syncPostgresTLSTemplate(&existing.Spec.Template, &desired.Spec.Template)
	syncDumpTemplate(&existing.Spec.Template, &desired.Spec.Template, svc.Name)
	existing.Labels = desired.Labels
	stampWriter(&existing, r.Writer)
	// Accepted is not adopted. A workload from before these records existed has
	// no owner, and without one garbage collection has nothing to follow when
	// the service goes, so an ordinary delete would leave it running against the
	// data it was keeping.
	if err := adopt(&existing, svc, r.Scheme); err != nil {
		return err
	}
	if err := r.Update(ctx, &existing); err != nil {
		return err
	}
	if err := r.syncDumpTimeout(ctx, &existing, desired.Spec.Template.Annotations[preHookTimeout]); err != nil {
		return fmt.Errorf("reconciling the dump timeout: %w", err)
	}
	if err := r.removeStalePostgresTLS(ctx, svc); err != nil {
		return err
	}
	return r.removeDumpClaim(ctx, svc)
}

// replaceStuckPod deletes an owned pod that is pending with no assigned node,
// pending on a Ready, unfenced node with an image pull failure in the service or
// an init container while the service container is not running,
// or running on a Ready, unfenced node with both the pod and service container
// unready, when its revision differs from the StatefulSet's non-empty update
// revision and the StatefulSet status reflects its current generation.
// Terminating pods are left alone.
// This lets template changes, including restarts, reach a hung database whose
// readiness blocks the StatefulSet rollout.
// It returns lookAgain on a deletion conflict or while a scheduled, pending pod
// on an old revision is within startingPodWindow of creation and its service
// container is not running, so the caller can retry.
func (r *ServiceReconciler) replaceStuckPod(ctx context.Context, svc *kipperv1.Service) (lookAgain bool, err error) {
	// Read fresh state and wait for the controller to observe the latest spec
	// so an outdated revision cannot trigger deletion of an up-to-date pod.
	var sts appsv1.StatefulSet
	if err := r.hostReader().Get(ctx, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name}, &sts); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	if sts.Status.UpdateRevision == "" || sts.Status.ObservedGeneration < sts.Generation {
		return false, nil
	}
	// The manager caches pods only in the monitoring namespace.
	var pod corev1.Pod
	if err := r.hostReader().Get(ctx, types.NamespacedName{Namespace: svc.Namespace, Name: svc.Name + "-0"}, &pod); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	owner := metav1.GetControllerOf(&pod)
	if owner == nil || owner.UID != sts.UID {
		return false, nil
	}
	if pod.DeletionTimestamp != nil || pod.Labels[appsv1.ControllerRevisionHashLabelKey] == sts.Status.UpdateRevision {
		return false, nil
	}
	unscheduled := pod.Status.Phase == corev1.PodPending && pod.Spec.NodeName == ""
	// A lost node can leave the pod unready while its last container status is
	// still ready. Require the container to be unready too, so a node outage
	// alone cannot trigger deletion and leave the pod waiting for termination.
	unready := pod.Status.Phase == corev1.PodRunning && !podReady(&pod) && !containerReported(&pod, svc.Name)
	// A mistyped version can block readiness on an image pull failure, so
	// replacing the pod lets the corrected template take effect.
	imageless := pod.Status.Phase == corev1.PodPending && pod.Spec.NodeName != "" && cannotPullImage(&pod, svc.Name)
	if !unscheduled && !unready && !imageless {
		// Poll during startup to catch image pull failures reported later by the
		// kubelet because this controller does not watch pods.
		return stillStarting(&pod, svc.Name, time.Now()), nil
	}
	if unready || imageless {
		// Leave recovery on lost or fenced nodes to the fencing workflow,
		// which establishes that the old database has stopped before replacement.
		healthy, err := r.nodeReady(ctx, pod.Spec.NodeName)
		if err != nil || !healthy {
			return false, err
		}
	}
	log.FromContext(ctx).Info("Replacing a pod that is not ready to apply the updated template.", "service", svc.Name, "pod", pod.Name)
	// Preconditions protect a pod replaced or scheduled since the read.
	uid, version := pod.UID, pod.ResourceVersion
	err = r.Delete(ctx, &pod, client.Preconditions{UID: &uid, ResourceVersion: &version})
	switch {
	case err == nil || errors.IsNotFound(err):
		return false, nil
	case errors.IsConflict(err):
		return true, nil
	}
	return false, err
}

// startingPodWindow limits frequent polling for image pull failures to the pod's
// initial startup period. Older pods wait for periodic reconciliation.
const startingPodWindow = 2 * time.Minute

// stillStarting reports whether a scheduled, pending pod is at most
// startingPodWindow old and its named service container is not running.
func stillStarting(pod *corev1.Pod, name string, now time.Time) bool {
	if pod.Status.Phase != corev1.PodPending || pod.Spec.NodeName == "" || now.Sub(pod.CreationTimestamp.Time) > startingPodWindow {
		return false
	}
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == name && c.State.Running != nil {
			return false
		}
	}
	return true
}

// nodeReady reports whether the named node exists, is Ready and is not fenced.
func (r *ServiceReconciler) nodeReady(ctx context.Context, name string) (bool, error) {
	var node corev1.Node
	if err := r.hostReader().Get(ctx, types.NamespacedName{Name: name}, &node); err != nil {
		if errors.IsNotFound(err) {
			return false, nil
		}
		return false, err
	}
	return stranded.Ready(&node), nil
}

// cannotPullImage reports an image pull failure or invalid image name in the
// named service container or any init container, unless the service container
// is running. It ignores other regular containers because an injected sidecar
// can keep a pod Pending while the database runs.
func cannotPullImage(pod *corev1.Pod, name string) bool {
	pullFailure := func(c corev1.ContainerStatus) bool {
		if c.State.Waiting == nil {
			return false
		}
		switch c.State.Waiting.Reason {
		case "ImagePullBackOff", "ErrImagePull", "InvalidImageName":
			return true
		}
		return false
	}
	failed := false
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name != name {
			continue
		}
		if c.State.Running != nil {
			return false
		}
		failed = pullFailure(c)
	}
	for _, c := range pod.Status.InitContainerStatuses {
		failed = failed || pullFailure(c)
	}
	return failed
}

// containerReported reports whether the kubelet last reported the named
// container as ready.
func containerReported(pod *corev1.Pod, name string) bool {
	for _, c := range pod.Status.ContainerStatuses {
		if c.Name == name {
			return c.Ready
		}
	}
	return false
}

// pendingPodRetry limits the delay before retrying a deletion conflict or
// checking a starting pod for an image pull failure.
const pendingPodRetry = 5 * time.Second

// adopt gives the service the object it has just been shown to own, so deleting
// the service takes the object with it.
func adopt(object client.Object, svc *kipperv1.Service, scheme *runtime.Scheme) error {
	if metav1.GetControllerOf(object) != nil {
		return nil
	}
	return controllerutil.SetControllerReference(svc, object, scheme)
}

func (r *ServiceReconciler) reconcileHeadlessService(ctx context.Context, svc *kipperv1.Service) error {
	catalog := serviceCatalog(svc.Spec.Type)
	labels := serviceLabels(svc)

	ports := []corev1.ServicePort{
		{Name: "main", Port: catalog.port, TargetPort: intstr.FromInt32(catalog.port)},
	}
	if catalog.ui != nil {
		ports = append(ports, corev1.ServicePort{
			Name: "ui", Port: catalog.ui.port, TargetPort: intstr.FromInt32(catalog.ui.port),
		})
	}

	desired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svc.Name,
			Namespace: svc.Namespace,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			ClusterIP: "None",
			Selector:  map[string]string{"app": svc.Name},
			Ports:     ports,
		},
	}

	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing corev1.Service
	err := r.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	// Same rule as the workload, and for the same reason: the update below
	// writes this service's labels onto whatever stands under the name, and the
	// management label among them is what a later delete reads as proof the
	// object is Kipper's.
	if err := objectIsOurs("address", &existing, svc); err != nil {
		return err
	}
	// Update if ports drifted — catalog changes (e.g. adding a UI
	// port to a service type that didn't have one) must propagate
	// to already-running services. An address with no owner is adopted whether
	// or not anything drifted, for the same reason the workload is.
	drifted := !servicePortsEqual(existing.Spec.Ports, desired.Spec.Ports)
	unowned := metav1.GetControllerOf(&existing) == nil
	if !drifted && !unowned {
		return nil
	}
	if drifted {
		existing.Spec.Ports = desired.Spec.Ports
		existing.Labels = desired.Labels
	}
	if err := adopt(&existing, svc, r.Scheme); err != nil {
		return err
	}
	return r.Update(ctx, &existing)
}

// servicePortsEqual compares two Service port lists by name + port +
// target port. Order matters: the existing object's ports are
// authoritative for ordering once it exists, but a name/port mismatch
// is treated as drift even if both sides carry the same set.
func servicePortsEqual(a, b []corev1.ServicePort) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Port != b[i].Port || a[i].TargetPort != b[i].TargetPort {
			return false
		}
	}
	return true
}

// uiHostname returns the per-service UI hostname Kipper exposes.
// For custom-domain clusters: <svc>-<namespace>.<cluster-domain>
// (one label under the wildcard cert). For free *.kipper.run
// clusters the cluster domain is itself a subdomain, so
// domain.SubdomainFor flattens the prefix with a hyphen to keep
// the result a single label under *.kipper.run — otherwise
// wildcard DNS and TLS would not cover the host.
func (r *ServiceReconciler) uiHostname(svc *kipperv1.Service) string {
	return serviceui.Hostname(svc.Name, svc.Namespace, r.Domain)
}

// reconcileUIIngress materialises a TLS Ingress + Traefik
// forwardAuth Middleware for services whose catalog ships a
// browseable UI (MailHog, future RabbitMQ Management, etc.). The
// Middleware points at the console-api /auth/check endpoint so
// only Dex-authenticated users reach the backend.
//
// When the catalog has no UI block, or the cluster has no Domain
// configured, any previously-created Ingress + Middleware are
// deleted so a flag flip is reversible without orphans.
func (r *ServiceReconciler) reconcileUIIngress(ctx context.Context, svc *kipperv1.Service) error {
	catalog := serviceCatalog(svc.Spec.Type)
	ingressName := svc.Name + "-ui"
	middlewareName := svc.Name + "-forward-auth"
	stripName := svc.Name + "-cookie-strip"

	if catalog.ui == nil || r.Domain == "" || r.ConsoleAuthCheckURL == "" {
		return r.deleteUIRoutingResources(ctx, svc, ingressName, middlewareName, stripName)
	}

	// Claim the host as app routes do to prevent apps in other projects from
	// serving it and receiving session cookies intended for this UI.
	host := r.uiHostname(svc)
	refusal, err := r.claimUIHost(ctx, svc, host)
	if err != nil {
		return err
	}
	if refusal != "" {
		r.refuseUIRoute(ctx, svc, reasonUIHostUnavailable, fmt.Sprintf("service UI host %q is %s", host, refusal))
		return r.deleteUIRoutingResources(ctx, svc, ingressName, middlewareName, stripName)
	}

	if err := r.reconcileForwardAuthMiddleware(ctx, svc, middlewareName); err != nil {
		return err
	}
	if err := r.reconcileCookieStripMiddleware(ctx, svc, stripName); err != nil {
		return err
	}

	pathType := networkingv1.PathTypePrefix
	path := "/"
	if catalog.ui.path != "" {
		path = catalog.ui.path
	}

	// On a kipper.run host the gateway terminates the public TLS and this
	// Ingress must fall through to Traefik's default store (the pinned hop
	// certificate): no cert-manager annotation (its HTTP-01 challenge would
	// 404 at the gateway) and no secretName. See the matching note in
	// app_controller.go reconcileIngress.
	gatewayTLS := strings.HasSuffix(host, ".kipper.run")

	// Middleware order matters and is applied left to right:
	//   rate-limit  — throttle the public gate (DoS protection);
	//   forward-auth — validate the Dex/share credential, which needs
	//                  to read the request's cookies;
	//   cookie-strip — blank the Cookie header before the request
	//                  reaches the backend UI, so a share credential
	//                  never lands in a third-party container's logs.
	annotations := map[string]string{
		"traefik.ingress.kubernetes.io/router.middlewares": fmt.Sprintf(
			"traefik-rate-limit@kubernetescrd,%s-%s@kubernetescrd,%s-%s@kubernetescrd",
			svc.Namespace, middlewareName, svc.Namespace, stripName,
		),
	}
	if !gatewayTLS {
		annotations["cert-manager.io/cluster-issuer"] = "letsencrypt-prod"
	}

	tlsEntry := networkingv1.IngressTLS{Hosts: []string{host}}
	if !gatewayTLS {
		tlsEntry.SecretName = ingressName + "-tls"
	}

	desired := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ingressName,
			Namespace: svc.Namespace,
			Labels: map[string]string{
				"app":             svc.Name,
				kipperLabel:       kipperValue,
				"kipper.run/role": "service-ui",
			},
			Annotations: annotations,
		},
		Spec: networkingv1.IngressSpec{
			IngressClassName: strPtr("traefik"),
			TLS:              []networkingv1.IngressTLS{tlsEntry},
			Rules: []networkingv1.IngressRule{{
				Host: host,
				IngressRuleValue: networkingv1.IngressRuleValue{
					HTTP: &networkingv1.HTTPIngressRuleValue{
						Paths: []networkingv1.HTTPIngressPath{{
							Path:     path,
							PathType: &pathType,
							Backend: networkingv1.IngressBackend{
								Service: &networkingv1.IngressServiceBackend{
									Name: svc.Name,
									Port: networkingv1.ServiceBackendPort{Name: "ui"},
								},
							},
						}},
					},
				},
			}},
		},
	}

	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing networkingv1.Ingress
	err = r.Get(ctx, types.NamespacedName{Name: ingressName, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		return r.createUIIngress(ctx, svc, desired)
	}
	if err != nil {
		return err
	}
	if r.RouteNames != nil {
		if release, ok := r.RouteNames.Admit(); ok {
			defer release()
		}
	}
	existing.Spec = desired.Spec
	existing.Annotations = desired.Annotations
	existing.Labels = desired.Labels
	return r.Update(ctx, &existing)
}

// reconcileForwardAuthMiddleware creates the Traefik Middleware
// resource the Ingress references. It points at the console-api
// /auth/check endpoint and forwards X-Auth-User on success so any
// downstream UI that grows its own user concept can auto-login.
func (r *ServiceReconciler) reconcileForwardAuthMiddleware(ctx context.Context, svc *kipperv1.Service, name string) error {
	gvk := schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
	// The gate re-mints the per-host session cookie on the /auth/check
	// response when it is close to expiry; addAuthCookiesToResponse tells
	// Traefik to copy exactly that cookie back to the browser (Traefik
	// otherwise drops Set-Cookie headers from a forwardAuth response).
	// Traefik also suppresses a backend Set-Cookie of the same name, which
	// is moot today because reconcileCookieStripMiddleware blanks the
	// backend's cookies anyway, but keeps the session cookie ours alone.
	sessionCookie := uisession.CookieName(r.uiHostname(svc))
	desired := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": svc.Namespace,
				"labels": map[string]interface{}{
					"app":       svc.Name,
					kipperLabel: kipperValue,
				},
			},
			"spec": map[string]interface{}{
				"forwardAuth": map[string]interface{}{
					"address":                  r.ConsoleAuthCheckURL,
					"trustForwardHeader":       true,
					"authResponseHeaders":      []interface{}{"X-Auth-User"},
					"addAuthCookiesToResponse": []interface{}{sessionCookie},
				},
			},
		},
	}
	desired.SetGroupVersionKind(gvk)
	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing unstructured.Unstructured
	existing.SetGroupVersionKind(gvk)
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	existing.Object["spec"] = desired.Object["spec"]
	return r.Update(ctx, &existing)
}

// reconcileCookieStripMiddleware manages the Traefik headers Middleware
// that blanks the Cookie request header before the request reaches the
// service UI backend. It runs after forwardAuth (which needs to read
// the cookie), so a validated share or Dex cookie authorises the
// request but is never forwarded to the third-party UI container. Every
// current browseable UI (MailHog) is cookieless, so blanking all
// cookies is safe; a UI that needs its own cookies is a v1 concern.
func (r *ServiceReconciler) reconcileCookieStripMiddleware(ctx context.Context, svc *kipperv1.Service, name string) error {
	gvk := schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"}
	desired := &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": "traefik.io/v1alpha1",
			"kind":       "Middleware",
			"metadata": map[string]interface{}{
				"name":      name,
				"namespace": svc.Namespace,
				"labels": map[string]interface{}{
					"app":       svc.Name,
					kipperLabel: kipperValue,
				},
			},
			"spec": map[string]interface{}{
				"headers": map[string]interface{}{
					"customRequestHeaders": map[string]interface{}{
						"Cookie": "",
					},
				},
			},
		},
	}
	desired.SetGroupVersionKind(gvk)
	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing unstructured.Unstructured
	existing.SetGroupVersionKind(gvk)
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	existing.Object["spec"] = desired.Object["spec"]
	return r.Update(ctx, &existing)
}

// deleteUIRoutingResources removes the service's UI Ingress and Middlewares
// when the host is refused, the catalog UI block is removed, or the domain or
// auth-check URL is unset. It preserves objects owned by other workloads.
func (r *ServiceReconciler) deleteUIRoutingResources(ctx context.Context, svc *kipperv1.Service, ingressName string, middlewareNames ...string) error {
	if err := r.deleteOwnedUIObject(ctx, svc, ingressName, &networkingv1.Ingress{}); err != nil {
		return err
	}
	for _, name := range middlewareNames {
		mw := &unstructured.Unstructured{}
		mw.SetGroupVersionKind(schema.GroupVersionKind{Group: "traefik.io", Version: "v1alpha1", Kind: "Middleware"})
		if err := r.deleteOwnedUIObject(ctx, svc, name, mw); err != nil {
			return err
		}
	}
	return nil
}

func (r *ServiceReconciler) deleteOwnedUIObject(ctx context.Context, svc *kipperv1.Service, name string, obj client.Object) error {
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: svc.Namespace}, obj)
	if errors.IsNotFound(err) || meta.IsNoMatchError(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !ownedByWorkload(obj, serviceOwner(svc)) {
		return nil
	}
	return client.IgnoreNotFound(r.Delete(ctx, obj))
}

// ingressControllerSelector is the resolved identity of the cluster's
// ingress controller pods — the only peers allowed to reach a
// service UI port. Sourced from the kipper-system/ingress-controller
// ConfigMap, with built-in defaults that match a stock Traefik
// Helm-chart install. Operators on non-standard setups (custom
// labels, an Nginx ingress controller, a different namespace
// restriction) override by editing the ConfigMap; no code change
// or restart needed.
type ingressControllerSelector struct {
	// LabelKey + LabelValue identify the ingress controller pods.
	// Defaults: "app.kubernetes.io/name" + "traefik".
	LabelKey   string
	LabelValue string
	// Namespace, when set, restricts the policy to ingress
	// controller pods in that namespace. Empty means "any
	// namespace that happens to run a pod with the matching
	// label" — the safer default on multi-tenant clusters where
	// the operator can't fully predict where ingress controllers
	// land.
	Namespace string
}

const (
	ingressControllerConfigMapName      = "ingress-controller"
	ingressControllerConfigMapNamespace = "kipper-system"
	defaultIngressControllerLabelKey    = "app.kubernetes.io/name"
	defaultIngressControllerLabelValue  = "traefik"
)

// resolveIngressController reads the cluster's ingress-controller
// config from kipper-system/ingress-controller and returns the
// selector the NetworkPolicy template should use. Missing
// ConfigMap, missing keys, or read errors all fall through to the
// Traefik-Helm defaults — the same behaviour every Kipper install
// has shipped with, so a clean cluster needs no extra
// configuration.
func (r *ServiceReconciler) resolveIngressController(ctx context.Context) ingressControllerSelector {
	sel := ingressControllerSelector{
		LabelKey:   defaultIngressControllerLabelKey,
		LabelValue: defaultIngressControllerLabelValue,
	}
	var cm corev1.ConfigMap
	err := r.Get(ctx, types.NamespacedName{
		Name:      ingressControllerConfigMapName,
		Namespace: ingressControllerConfigMapNamespace,
	}, &cm)
	if err != nil {
		return sel
	}
	if v := cm.Data["labelKey"]; v != "" {
		sel.LabelKey = v
	}
	if v := cm.Data["labelValue"]; v != "" {
		sel.LabelValue = v
	}
	if v := cm.Data["namespace"]; v != "" {
		sel.Namespace = v
	}
	return sel
}

// reconcileUINetworkPolicy locks the UI port down to the cluster's
// ingress controller. SMTP / binding traffic on the main port is
// untouched — that's the path bound apps use, which already lives
// inside the cluster network.
//
// Without this policy, any pod in the same cluster (including
// other tenants' workloads on multi-tenant deployments) could
// reach the MailHog UI directly on its ClusterIP, bypassing the
// forwardAuth gate. The policy is best-effort: clusters without a
// running NetworkPolicy controller (e.g. raw k3s without flannel
// network policy) will accept the resource but not enforce it.
//
// Selector is sourced from resolveIngressController so operators
// can adapt to non-standard ingress setups (custom labels, Nginx,
// stricter namespace restrictions) without changing Kipper code.
// Defaults match a stock Traefik Helm install.
func (r *ServiceReconciler) reconcileUINetworkPolicy(ctx context.Context, svc *kipperv1.Service) error {
	catalog := serviceCatalog(svc.Spec.Type)
	name := svc.Name + "-ui-traffic"

	if catalog.ui == nil {
		existing := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: svc.Namespace}}
		if err := r.Delete(ctx, existing); err != nil && !errors.IsNotFound(err) {
			return err
		}
		return nil
	}

	uiPort := intstr.FromInt32(catalog.ui.port)
	mainPort := intstr.FromInt32(catalog.port)
	tcp := corev1.ProtocolTCP

	ingress := r.resolveIngressController(ctx)
	nsSelector := &metav1.LabelSelector{}
	if ingress.Namespace != "" {
		nsSelector = &metav1.LabelSelector{
			MatchLabels: map[string]string{"kubernetes.io/metadata.name": ingress.Namespace},
		}
	}

	desired := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: svc.Namespace,
			Labels: map[string]string{
				"app":             svc.Name,
				kipperLabel:       kipperValue,
				"kipper.run/role": "service-ui",
			},
		},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": svc.Name}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{
				// UI port: only ingress-controller pods so the
				// forwardAuth gate isn't bypassed. Selector +
				// namespace come from the configurable
				// ingressControllerSelector so a chart upgrade
				// that renames labels, or a swap to a different
				// ingress controller, is a ConfigMap edit
				// rather than a Kipper release.
				{
					From: []networkingv1.NetworkPolicyPeer{{
						NamespaceSelector: nsSelector,
						PodSelector: &metav1.LabelSelector{
							MatchLabels: map[string]string{ingress.LabelKey: ingress.LabelValue},
						},
					}},
					Ports: []networkingv1.NetworkPolicyPort{{Port: &uiPort, Protocol: &tcp}},
				},
				// Main service port (SMTP for MailHog): open to
				// every pod. Without this, the NetworkPolicy's
				// default-deny on selected pods would block the
				// binding traffic apps depend on.
				{
					Ports: []networkingv1.NetworkPolicyPort{{Port: &mainPort, Protocol: &tcp}},
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(svc, desired, r.Scheme); err != nil {
		return err
	}

	var existing networkingv1.NetworkPolicy
	err := r.Get(ctx, types.NamespacedName{Name: name, Namespace: svc.Namespace}, &existing)
	if errors.IsNotFound(err) {
		return r.Create(ctx, desired)
	}
	if err != nil {
		return err
	}
	existing.Spec = desired.Spec
	existing.Labels = desired.Labels
	return r.Update(ctx, &existing)
}

func (r *ServiceReconciler) updateStatus(ctx context.Context, svc *kipperv1.Service) error {
	before := svc.Status.DeepCopy()

	var sts appsv1.StatefulSet
	err := r.Get(ctx, types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}, &sts)
	if errors.IsNotFound(err) {
		svc.Status.Phase = "Pending"
		return r.writeStatusIfChanged(ctx, svc, before)
	}
	if err != nil {
		return err
	}

	catalog := serviceCatalog(svc.Spec.Type)
	svc.Status.Host = fmt.Sprintf("%s.%s.svc.cluster.local", svc.Name, svc.Namespace)
	svc.Status.Port = catalog.port
	svc.Status.CredentialsSecret = secretname.ServiceCredentials(svc.Name)

	if sts.Status.ReadyReplicas > 0 {
		svc.Status.Phase = "Running"
	} else {
		svc.Status.Phase = "Pending"
	}
	if err := r.reportStorageCopies(ctx, svc); err != nil {
		return err
	}

	return r.writeStatusIfChanged(ctx, svc, before)
}

// writeStatusIfChanged writes only when the status says something new.
//
// A status write is an update event on the object being reconciled, so writing
// an identical status every pass keeps the queue busy with work that changes
// nothing, and on a service that reconciles often that is most of the work.
func (r *ServiceReconciler) writeStatusIfChanged(ctx context.Context, svc *kipperv1.Service, before *kipperv1.ServiceStatus) error {
	if equality.Semantic.DeepEqual(before, &svc.Status) {
		return nil
	}
	return r.Status().Update(ctx, svc)
}

// retractCredentialsBlocked takes off the condition once the credentials Secret
// is reconciled, because it describes a state that has passed.
//
// A failed write has to reach the caller. The condition is already off the copy
// in memory by then, so the status diff that closes the pass compares two
// objects that both lack it and writes nothing; on a service whose status is
// otherwise settled the pass ends clean and the object goes on claiming its
// credentials are blocked until something else happens to it. Returning the
// error requeues the service, and the next pass retracts against a fresh copy.
func (r *ServiceReconciler) retractCredentialsBlocked(ctx context.Context, svc *kipperv1.Service) error {
	if !meta.RemoveStatusCondition(&svc.Status.Conditions, kipperv1.ConditionCredentialsReady) {
		return nil
	}
	return r.Status().Update(ctx, svc)
}

func (r *ServiceReconciler) SetupWithManager(mgr ctrl.Manager) error {
	b, watched := watchLonghornVolumes(mgr, ownTuningRecords(mgr, ctrl.NewControllerManagedBy(mgr).
		For(&kipperv1.Service{})).
		Owns(&appsv1.StatefulSet{}).
		Owns(&corev1.Service{}).
		Owns(&corev1.Secret{}).
		Owns(&corev1.ConfigMap{}).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(serviceForTLSSecret)), serviceForLonghornVolume)
	r.watchesLonghornVolumes = watched
	return b.Complete(r)
}

// Service catalog

type serviceCatalogEntry struct {
	image          string
	defaultVersion string
	// port is the binding port — what gets written into the
	// credentials Secret's PORT field and what bound apps reach via
	// the k8s Service. Always exposed on the pod and the Service.
	port int32
	// ui, if set, declares a second port on the service pod that
	// hosts a browseable web UI (MailHog's inbox, RabbitMQ
	// Management, etc.). The service reconciler exposes the port
	// on the headless Service and creates a TLS Ingress at
	// <svc>-<namespace>.<cluster-domain> gated by Traefik
	// forwardAuth so only Dex-authenticated users reach it.
	ui             *serviceCatalogUI
	dataPath       string
	defaultStorage string
	// resourceProfile names the profileResources() preset applied when a
	// service pins no explicit resources, so every service pod declares
	// requests and limits (databases need more than a plain app).
	resourceProfile string
	envVars         func(name, username string) []corev1.EnvVar
	command         []string
	args            []string
	readiness       func(username string) *corev1.ProbeHandler
}

// serviceCatalogUI describes the browseable UI a service ships.
// Kept minimal: port + the path the backend serves under. Auth,
// TLS, and security headers are added by the reconciler from a
// fixed policy so individual catalog entries can't accidentally
// opt out of them.
type serviceCatalogUI struct {
	port int32
	path string // typically "/"
}

func serviceCatalog(svcType string) serviceCatalogEntry {
	// Probes distinguish process startup from database readiness. TCP probes
	// wait for the Postgres and MySQL images to finish socket-only initialization
	// of an empty data directory.
	switch svcType {
	case "postgres":
		return serviceCatalogEntry{
			image: "postgres", defaultVersion: "16-alpine", port: 5432, resourceProfile: "database",
			dataPath: "/var/lib/postgresql/data", defaultStorage: "5Gi",
			readiness: func(username string) *corev1.ProbeHandler {
				// Use the engine's role and the postgres database created by initdb
				// to avoid logging a failed connection attempt on every probe.
				return execCheck("pg_isready", "-U", username, "-d", "postgres", "-h", "127.0.0.1", "-p", "5432")
			},
			envVars: func(name, username string) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "POSTGRES_USER", Value: username},
					{Name: "POSTGRES_DB", Value: "app"},
					{Name: "PGDATA", Value: "/var/lib/postgresql/data/pgdata"},
					secretEnvPassword("POSTGRES_PASSWORD", secretname.ServiceCredentials(name)),
				}
			},
		}
	case "mysql":
		return serviceCatalogEntry{
			image: "mysql", defaultVersion: "8-oracle", port: 3306, resourceProfile: "database",
			dataPath: "/var/lib/mysql", defaultStorage: "5Gi",
			readiness: anyUser(execCheck("mysqladmin", "ping", "-h", "127.0.0.1", "--protocol=tcp")),
			envVars: func(name, username string) []corev1.EnvVar {
				// The image reserves MYSQL_USER for an additional account and
				// rejects root. Root uses MYSQL_ROOT_PASSWORD. Preserve the
				// existing environment variable order to avoid restarting pods
				// solely because the order changed.
				if username == "root" {
					return []corev1.EnvVar{
						{Name: "MYSQL_DATABASE", Value: "app"},
						secretEnvPassword("MYSQL_ROOT_PASSWORD", secretname.ServiceCredentials(name)),
					}
				}
				return []corev1.EnvVar{
					{Name: "MYSQL_USER", Value: username},
					{Name: "MYSQL_DATABASE", Value: "app"},
					secretEnvPassword("MYSQL_PASSWORD", secretname.ServiceCredentials(name)),
					secretEnvPassword("MYSQL_ROOT_PASSWORD", secretname.ServiceCredentials(name)),
				}
			},
		}
	case "redis":
		return serviceCatalogEntry{
			image: "redis", defaultVersion: "7-alpine", port: 6379, resourceProfile: "standard",
			dataPath: "/data", defaultStorage: "1Gi",
			// redis-cli exits 0 on an error reply such as LOADING, so the
			// probe checks for the reply itself.
			readiness: anyUser(execCheck("sh", "-c", "redis-cli ping | grep -q PONG")),
			envVars:   func(_, _ string) []corev1.EnvVar { return nil },
		}
	case "mongodb":
		return serviceCatalogEntry{
			image: "mongo", defaultVersion: "7", port: 27017, resourceProfile: "database",
			dataPath: "/data/db", defaultStorage: "5Gi",
			// The image listens only on loopback while it initializes an empty
			// data directory, so probing the pod's address waits for initialization.
			readiness: anyUser(tcpCheck(27017)),
			envVars: func(name, username string) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "MONGO_INITDB_ROOT_USERNAME", Value: username},
					secretEnvPassword("MONGO_INITDB_ROOT_PASSWORD", secretname.ServiceCredentials(name)),
				}
			},
		}
	case "rabbitmq":
		return serviceCatalogEntry{
			image: "rabbitmq", defaultVersion: "3-management-alpine", port: 5672, resourceProfile: "memory-heavy",
			dataPath: "/var/lib/rabbitmq", defaultStorage: "1Gi",
			readiness: anyUser(tcpCheck(5672)),
			envVars: func(name, username string) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "RABBITMQ_DEFAULT_USER", Value: username},
					secretEnvPassword("RABBITMQ_DEFAULT_PASS", secretname.ServiceCredentials(name)),
				}
			},
		}
	case "opensearch":
		return serviceCatalogEntry{
			image: "opensearchproject/opensearch", defaultVersion: "2", port: 9200, resourceProfile: "jvm",
			dataPath: "/usr/share/opensearch/data", defaultStorage: "5Gi",
			envVars: func(_, _ string) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "discovery.type", Value: "single-node"},
					{Name: "DISABLE_SECURITY_PLUGIN", Value: "true"},
				}
			},
		}
	case "minio":
		return serviceCatalogEntry{
			// Keep the default aligned with the server release built in images/minio.
			image: "ghcr.io/getkipper/minio", defaultVersion: servicecatalog.MinIORelease, port: 9000, resourceProfile: "standard",
			dataPath: "/data", defaultStorage: "10Gi",
			command: []string{"minio"},
			args:    []string{"server", "/data", "--console-address", ":9001"},
			envVars: func(name, username string) []corev1.EnvVar {
				return []corev1.EnvVar{
					{Name: "MINIO_ROOT_USER", Value: "kipper"},
					secretEnv("MINIO_ROOT_PASSWORD", secretname.ServiceCredentials(name), "SECRET_KEY"),
					{Name: "MINIO_UPDATE", Value: "off"},
				}
			},
		}
	case "mailhog":
		// MailHog catches outgoing SMTP traffic for dev / test
		// environments and serves a browseable inbox on port 8025.
		//
		// Image pin: the upstream `mailhog/mailhog` repo is archived;
		// v1.0.1 is the last published release (verified against
		// Docker Hub on 2026-05-20). It is amd64-only — ARM clusters
		// need a community fork (e.g. cd2/mailhog) until upstream is
		// revived or replaced. Storage default is empty (in-memory
		// inbox); users wanting persistence pass --storage on
		// `kip service add`.
		port := int32(8025)
		return serviceCatalogEntry{
			image: "mailhog/mailhog", defaultVersion: "v1.0.1", port: 1025, resourceProfile: "standard",
			ui:             &serviceCatalogUI{port: port, path: "/"},
			dataPath:       "/maildir",
			defaultStorage: "1Gi",
			envVars:        func(_, _ string) []corev1.EnvVar { return nil },
		}
	default:
		return serviceCatalogEntry{
			// 3.24 is the current stable line, and floats on its patches the
			// way the database entries above do.
			image: "alpine", defaultVersion: "3.24", port: 80, resourceProfile: "standard",
			dataPath: "/data", defaultStorage: "1Gi",
			envVars: func(_, _ string) []corev1.EnvVar { return nil },
		}
	}
}

// stampWriter records on obj the console-api controller that writes it. An
// empty writer leaves obj as it is.
func stampWriter(obj metav1.Object, writer string) {
	if writer == "" {
		return
	}
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[kipperlabels.AnnoWrittenBy] = writer
	obj.SetAnnotations(annotations)
}

// readinessProbe returns a probe that runs check for an engine started as
// username, or nil for a nil check.
// Explicit timing and threshold values keep API server defaults from causing
// repeated template updates.
func readinessProbe(check func(username string) *corev1.ProbeHandler, username string) *corev1.Probe {
	if check == nil {
		return nil
	}
	return &corev1.Probe{
		ProbeHandler:        *check(username),
		InitialDelaySeconds: 5,
		PeriodSeconds:       10,
		TimeoutSeconds:      5,
		SuccessThreshold:    1,
		FailureThreshold:    3,
	}
}

func execCheck(command ...string) *corev1.ProbeHandler {
	return &corev1.ProbeHandler{Exec: &corev1.ExecAction{Command: command}}
}

// anyUser returns a readiness check that is the same for every engine username.
func anyUser(check *corev1.ProbeHandler) func(string) *corev1.ProbeHandler {
	return func(string) *corev1.ProbeHandler { return check }
}

func tcpCheck(port int32) *corev1.ProbeHandler {
	return &corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(port)}}
}

func secretEnvPassword(envName, secretName string) corev1.EnvVar {
	return secretEnv(envName, secretName, "PASSWORD")
}

func secretEnv(envName, secretName, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: envName,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  key,
			},
		},
	}
}

func serviceLabels(svc *kipperv1.Service) map[string]string {
	return map[string]string{
		"app":                     svc.Name,
		kipperLabel:               kipperValue,
		"kipper.run/service-type": svc.Spec.Type,
		// Record the same profile reconcileStatefulSet defaults from, so the
		// resource controller's floor and nil-defaults stay in lockstep with
		// the resources the reconciler applies.
		"kipper.run/resource-profile": serviceCatalog(svc.Spec.Type).resourceProfile,
	}
}

// ResolveResourcePair applies the request/limit contract shared by
// AppResources and ServiceResources on top of a profile baseline: an explicit
// request and limit are honoured as given; a one-sided value mirrors to the
// other side (Guaranteed QoS) so request never exceeds limit; and when neither
// is set the profile default is used.
func ResolveResourcePair(userReq, userLim, profileReq, profileLim string) (req, lim string) {
	switch {
	case userReq != "" && userLim != "":
		return userReq, userLim
	case userReq != "":
		return userReq, userReq
	case userLim != "":
		return userLim, userLim
	default:
		return profileReq, profileLim
	}
}

// preserveUnpinnedResources keeps the live workload's values for any resource
// type (cpu or memory) the CR does not pin, so adjustments made directly on the
// Deployment or StatefulSet (a VPA, an operator, a manual edit) survive a
// reconcile. A type the CR pins on either its request or limit is left as the
// reconciler computed it from the CR. Working per type means pinning one type
// no longer resets the other to its profile baseline.
func preserveUnpinnedResources(desired *corev1.ResourceRequirements, live corev1.ResourceRequirements, cpuPinned, memPinned bool) {
	keep := func(name corev1.ResourceName) {
		liveReq, hasReq := live.Requests[name]
		liveLim, hasLim := live.Limits[name]
		if !hasReq && !hasLim {
			return
		}
		if desired.Requests == nil {
			desired.Requests = corev1.ResourceList{}
		}
		if desired.Limits == nil {
			desired.Limits = corev1.ResourceList{}
		}
		// Copy the pair coherently. Copying a live request without its limit
		// onto a desired that still carries a smaller limit would make
		// request > limit, which the API server rejects, wedging the reconcile.
		// When the live side only pins one of the pair, mirror it so request
		// never exceeds limit.
		switch {
		case hasReq && hasLim:
			desired.Requests[name] = liveReq
			desired.Limits[name] = liveLim
		case hasReq:
			desired.Requests[name] = liveReq
			desired.Limits[name] = liveReq
		default:
			desired.Requests[name] = liveLim
			desired.Limits[name] = liveLim
		}
	}
	if !cpuPinned {
		keep(corev1.ResourceCPU)
	}
	if !memPinned {
		keep(corev1.ResourceMemory)
	}
}

func generatePassword() string {
	b := make([]byte, 24)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// cleanUp takes the service's dependants away before it goes, and reports
// whether that has finished and which step to name if it has not.
//
// Every step fails closed: the finalizer stays, the deletion retries, and
// nothing further is attempted. The data goes last because it cannot be undone
// and the two before it can, so a service whose bindings will not clear does not
// have its data destroyed on the way to failing.
func (r *ServiceReconciler) cleanUp(ctx context.Context, svc *kipperv1.Service) (bool, string, error) {
	// A grant that outlives its service could open a recreated namesake if the
	// UID check were ever bypassed. A missing store or a failed revoke keeps the
	// finalizer, so deletion retries rather than orphaning grants.
	if r.ShareGrants == nil {
		return false, "ShareLinksNotRevoked", fmt.Errorf("share grant store not configured; refusing to finalize service %s/%s with its links intact", svc.Namespace, svc.Name)
	}
	if err := r.ShareGrants.RevokeAllForService(ctx, svc.Namespace, svc.Name); err != nil {
		return false, "ShareLinksNotRevoked", fmt.Errorf("revoking share links: %w", err)
	}

	// A workload left bound to a service that has gone fails its own reconcile
	// outright and cannot be unbound afterwards, so the service must not finish
	// leaving until nothing depends on it.
	if err := ClearBindingsToService(ctx, r.Client, svc.Name, svc.Namespace); err != nil {
		return false, "BindingsNotCleared", fmt.Errorf("clearing bindings to %s: %w", svc.Name, err)
	}

	// Adoption only reaches a service the controller reconciles while it is
	// alive. One deleted before that, or restored without its owner references,
	// still has dependants nothing will collect, and leaving them means a
	// workload still running against the volume this delete meant to keep.
	if err := r.removeOrphanedDependants(ctx, svc); err != nil {
		return false, "DependantsNotRemoved", err
	}

	// cert-manager leaves the issued Secret behind, and with it the private key.
	if svc.Spec.Type == "postgres" {
		if err := r.removePostgresTLS(ctx, svc, true); err != nil {
			return false, "TLSNotRemoved", fmt.Errorf("removing the TLS certificate: %w", err)
		}
	}

	if svc.Annotations[datavolume.DeleteAnnotation] != "true" {
		return true, "", nil
	}
	destroyed, err := r.destroyData(ctx, svc)
	if err != nil {
		// The remedy is a deletion one. The service is already leaving, so
		// calling it something else is not on the table, and without this an
		// operator is left with a service that will not go and nothing saying
		// how to let it.
		return false, "DataNotDestroyed", fmt.Errorf(
			"%w; remove the %s annotation to let the service finish leaving, with its volume where it is",
			err, datavolume.DeleteAnnotation)
	}
	return destroyed, "", nil
}

// removeOrphanedDependants deletes the objects that would otherwise outlive the
// service because nothing owns them.
//
// An object this service owns is left to garbage collection, which is what
// takes it. An object that is somebody else's is left alone entirely: nothing
// here is destructive to data, so a collision is no reason to hold the service
// back from leaving.
func (r *ServiceReconciler) removeOrphanedDependants(ctx context.Context, svc *kipperv1.Service) error {
	name := types.NamespacedName{Name: svc.Name, Namespace: svc.Namespace}

	var workload appsv1.StatefulSet
	if err := r.orphanIsGone(ctx, name, &workload, svc); err != nil {
		return fmt.Errorf("removing the workload of %s: %w", svc.Name, err)
	}
	var address corev1.Service
	if err := r.orphanIsGone(ctx, name, &address, svc); err != nil {
		return fmt.Errorf("removing the cluster address of %s: %w", svc.Name, err)
	}
	return nil
}

// orphanIsGone deletes one dependant if it is the service's and nothing owns it.
func (r *ServiceReconciler) orphanIsGone(ctx context.Context, name types.NamespacedName, object client.Object, svc *kipperv1.Service) error {
	if err := r.Get(ctx, name, object); err != nil {
		if errors.IsNotFound(err) {
			return nil
		}
		return err
	}
	if metav1.GetControllerOf(object) != nil {
		return nil
	}
	if !isOurs(object, svc) {
		return nil
	}
	uid := object.GetUID()
	err := r.Delete(ctx, object, client.Preconditions{UID: &uid})
	if err != nil && !errors.IsNotFound(err) && !errors.IsConflict(err) {
		return err
	}
	return nil
}

// reportCleanupBlocked writes onto the Service which step of its deletion could
// not be completed.
//
// Best effort, like the credentials report: the deletion is failing already, and
// losing the explanation is better than losing the error that caused it. Without
// this the service sits in deleting with the reason only in the controller's log,
// which is not somewhere an operator watching it can look.
func (r *ServiceReconciler) reportCleanupBlocked(ctx context.Context, svc *kipperv1.Service, cause error, reason string) {
	if !meta.SetStatusCondition(&svc.Status.Conditions, metav1.Condition{
		Type:               kipperv1.ConditionCleanupComplete,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            cause.Error(),
		ObservedGeneration: svc.Generation,
	}) {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "recording why the service cannot finish deleting")
	}
}

// reportNameTaken writes onto the Service that an object of its name belongs to
// something else, and says nothing about any other failure.
//
// The refusal is permanent: no retry frees a name somebody holds. Left in the
// log it is a service that sits at Pending with the reason somewhere an operator
// cannot look, which is the thing this range set out to stop.
func (r *ServiceReconciler) reportNameTaken(ctx context.Context, svc *kipperv1.Service, cause error) {
	var taken *nameTakenError
	if !stderrors.As(cause, &taken) {
		return
	}
	changed := meta.SetStatusCondition(&svc.Status.Conditions, metav1.Condition{
		Type:               kipperv1.ConditionNameFree,
		Status:             metav1.ConditionFalse,
		Reason:             "NameTaken",
		Message:            cause.Error(),
		ObservedGeneration: svc.Generation,
	})
	if svc.Status.Phase != "Failed" {
		svc.Status.Phase = "Failed"
		changed = true
	}
	if !changed {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "recording that the service's name is taken")
	}
}

// retractNameTaken takes the refusal off once the name is the service's own.
func (r *ServiceReconciler) retractNameTaken(ctx context.Context, svc *kipperv1.Service) {
	if !meta.RemoveStatusCondition(&svc.Status.Conditions, kipperv1.ConditionNameFree) {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "retracting that the service's name is taken")
	}
}

// retractCleanupBlocked takes the reason off once the step that failed has run.
//
// Best effort for the same reason as writing it: losing the retraction costs an
// operator a stale line, and the next pass writes it again.
func (r *ServiceReconciler) retractCleanupBlocked(ctx context.Context, svc *kipperv1.Service) {
	if !meta.RemoveStatusCondition(&svc.Status.Conditions, kipperv1.ConditionCleanupComplete) {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "retracting why the service could not finish deleting")
	}
}

// reportCredentialsBlocked writes onto the Service why it cannot proceed.
//
// Best effort: the reconcile is failing already, and losing the explanation is
// better than losing the error that caused it.
func (r *ServiceReconciler) reportCredentialsBlocked(ctx context.Context, svc *kipperv1.Service, cause error, reason string) {
	changed := meta.SetStatusCondition(&svc.Status.Conditions, metav1.Condition{
		Type:               kipperv1.ConditionCredentialsReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            cause.Error(),
		ObservedGeneration: svc.Generation,
	})
	if svc.Status.Phase != "Failed" {
		svc.Status.Phase = "Failed"
		changed = true
	}
	// Only when it says something new. A status write is an update event on the
	// object being reconciled, so writing the same failure every pass feeds the
	// queue its own tail: the reconcile that failed is requeued with backoff,
	// and the event this would emit brings it straight back.
	if !changed {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "recording why the credentials secret is blocked")
	}
}

// credentialsNotOursError refuses a credentials Secret that belongs to something
// else. It is one of the two states an operator has to clear, and no amount of
// retrying changes it.
type credentialsNotOursError struct {
	Secret string
}

func (e *credentialsNotOursError) Error() string {
	return fmt.Sprintf("secret %s is not owned by this service, so its credentials cannot be injected into anything bound to it; set its controller reference to this Service, or remove it if the service holds no data yet", e.Secret)
}

// permanentCredentialsFailure says whether an error out of
// reconcileCredentialsSecret is one no retry clears, and under what reason it
// should be reported.
//
// Both of these need an operator. Everything else that reconcile can return is
// worth retrying and must not reach the object.
func permanentCredentialsFailure(err error) (string, bool) {
	var notOurs *credentialsNotOursError
	if stderrors.As(err, &notOurs) {
		return "SecretNotOwned", true
	}
	var missing *credentialsMissingError
	if stderrors.As(err, &missing) {
		return "DataWithoutCredentials", true
	}
	return "", false
}

// credentialsMissingError is the other one: the service has data and no password
// for it, either because the Secret is gone or because it came back without one,
// and minting a fresh password would lock the service out of its own volume.
type credentialsMissingError struct {
	Service string
	Claim   string
	Secret  string
	// Key is the one that is missing, where the Secret itself is still there.
	Key string
}

func (e *credentialsMissingError) Error() string {
	// Deleting the volume on its own is not the way out, whatever it looks
	// like from here: the statefulset recreates the claim from its template
	// before the next reconcile, so the refusal comes straight back, now
	// against an empty volume.
	lost := fmt.Sprintf("no credentials secret %s", e.Secret)
	if e.Key != "" {
		lost = fmt.Sprintf("no %s in %s", e.Key, e.Secret)
	}
	return fmt.Sprintf("service %s has data in %s and %s, and a new one would not be what that data was written under; restore %s from a backup, or delete the service together with its volume and create it again to start empty",
		e.Service, e.Claim, lost, e.Secret)
}

// restartStamp carries kipper.run/restartedAt from the Service CR onto the pod
// template, which is what makes the StatefulSet roll and so recreates the pod.
//
// Recreating the pod is the point rather than a side effect. A container
// restart leaves the volume mounted as it was, so a filesystem that remounted
// read-only underneath the workload stays read-only however many times the
// container dies; only a new pod makes kubelet detach and re-attach it.
//
// Returns nil rather than an empty map when the service has never been
// restarted, so an untouched StatefulSet carries no annotation at all.
func restartStamp(svc *kipperv1.Service) map[string]string {
	if stamp, ok := svc.Annotations["kipper.run/restartedAt"]; ok && stamp != "" {
		return map[string]string{"kipper.run/restartedAt": stamp}
	}
	return nil
}

func (r *ServiceReconciler) hostReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

// createUIIngress publishes a service UI route once its traffic name is the
// service's own. Its backend is filed by Traefik under the same key as an app
// route, so the same reservation applies.
func (r *ServiceReconciler) createUIIngress(ctx context.Context, svc *kipperv1.Service, desired *networkingv1.Ingress) error {
	decision, release, err := admitNewRoute(ctx, r.RouteNames, r.serviceReader(), r.Client, svc.Namespace, svc.Name)
	if err != nil {
		return err
	}
	switch decision {
	case routeNamePending:
		return fmt.Errorf("the service UI route is waiting for a name check; it will retry automatically")
	case routeNameTaken:
		r.refuseUIRoute(ctx, svc, reasonRouteNameTaken, routeNameIndistinguishable)
		return nil
	case routeNameReservedForPlatform:
		r.refuseUIRoute(ctx, svc, reasonRouteNamePlatform, routeNamePlatformReserved)
		return nil
	}
	if release != nil {
		defer release()
	}
	if meta.RemoveStatusCondition(&svc.Status.Conditions, kipperv1.ConditionRouteReady) {
		if err := r.Status().Update(ctx, svc); err != nil {
			log.FromContext(ctx).Error(err, "clearing the service UI route refusal")
		}
	}
	return r.Create(ctx, desired)
}

const reasonUIHostUnavailable = "HostUnavailable"

// claimUIHost reserves the service UI's host for the service's namespace. It
// returns a refusal reason, or an empty string on success. Reservation errors
// are returned separately.
func (r *ServiceReconciler) claimUIHost(ctx context.Context, svc *kipperv1.Service, host string) (string, error) {
	reserved, err := hostReservedForPlatform(ctx, r.hostReader(), host, r.Domain)
	if err != nil {
		return "", err
	}
	if reserved {
		return "reserved for a platform service", nil
	}
	owned, err := reserveHost(ctx, r.hostReader(), r.Client, svc.Namespace, host)
	if err != nil {
		return "", err
	}
	if !owned {
		return "already claimed by another project", nil
	}
	return "", nil
}

// refuseUIRoute records on the Service why its UI route was not published.
func (r *ServiceReconciler) refuseUIRoute(ctx context.Context, svc *kipperv1.Service, reason, message string) {
	if !meta.SetStatusCondition(&svc.Status.Conditions, metav1.Condition{
		Type:               kipperv1.ConditionRouteReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: svc.Generation,
	}) {
		return
	}
	if err := r.Status().Update(ctx, svc); err != nil {
		log.FromContext(ctx).Error(err, "recording the service UI route refusal")
	}
}

// serviceReader prefers uncached reads for route-name decisions.
func (r *ServiceReconciler) serviceReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}
