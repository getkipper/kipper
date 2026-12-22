package cmd

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/utils/ptr"

	"github.com/getkipper/kipper/kip/internal/installer"
)

// rolledOutDeployment is a Deployment whose single replica runs its template.
func rolledOutDeployment(namespace, name string, containers ...corev1.Container) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 2},
		Spec:       appsv1.DeploymentSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: containers}}},
		Status:     appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 1, UpdatedReplicas: 1, AvailableReplicas: 1},
	}
}

// certManagerAt returns the three cert-manager Deployments on one release.
func certManagerAt(release string) []runtime.Object {
	return []runtime.Object{
		rolledOutDeployment("cert-manager", "cert-manager-cainjector", corev1.Container{Name: "cert-manager-cainjector", Image: "quay.io/jetstack/cert-manager-cainjector:" + release}),
		rolledOutDeployment("cert-manager", "cert-manager", corev1.Container{Name: "cert-manager-controller", Image: "quay.io/jetstack/cert-manager-controller:" + release}),
		rolledOutDeployment("cert-manager", "cert-manager-webhook", corev1.Container{Name: "cert-manager-webhook", Image: "quay.io/jetstack/cert-manager-webhook:" + release}),
	}
}

func dexAt(image string) *appsv1.Deployment {
	return rolledOutDeployment("dex", "dex", corev1.Container{Name: "dex", Image: image})
}

// certificateCRD is the cert-manager Certificate CRD with the manifest's release label.
func certificateCRD(release string) runtime.Object {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	crd.SetName("certificates.cert-manager.io")
	crd.SetLabels(map[string]string{"app.kubernetes.io/version": release})
	return crd
}

// clusterOn is a fake API server reporting Kubernetes gitVersion.
func clusterOn(gitVersion string, objects ...runtime.Object) *fake.Clientset {
	cs := fake.NewClientset(objects...)
	cs.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{GitVersion: gitVersion}
	return cs
}

func certManagerCRDs(crds ...runtime.Object) *dynamicfake.FakeDynamicClient {
	return dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{crdGVR: "CustomResourceDefinitionList"}, crds...)
}

func namedCRD(name string) runtime.Object {
	crd := &unstructured.Unstructured{}
	crd.SetAPIVersion("apiextensions.k8s.io/v1")
	crd.SetKind("CustomResourceDefinition")
	crd.SetName(name)
	return crd
}

// certManagerAPI is the CRDs of the cert-manager kinds Kipper writes, with
// the Certificate CRD labeled as release.
func certManagerAPI(release string) []runtime.Object {
	return []runtime.Object{certificateCRD(release), namedCRD("issuers.cert-manager.io"), namedCRD("clusterissuers.cert-manager.io")}
}

func checkComponents(t *testing.T, crds []runtime.Object, objects ...runtime.Object) (string, int) {
	t.Helper()
	return checkComponentsOn(t, "v1.36.8+k3s1", crds, objects...)
}

func checkComponentsOn(t *testing.T, gitVersion string, crds []runtime.Object, objects ...runtime.Object) (string, int) {
	t.Helper()
	var out bytes.Buffer
	n, err := checkComponentVersions(context.Background(), clusterOn(gitVersion, objects...), certManagerCRDs(crds...), &out, "0.48.0")
	require.NoError(t, err)
	return out.String(), n
}

func TestCheckComponentVersionsListsTheCertManagerSteps(t *testing.T) {
	objects := append(certManagerAt("v1.17.2"), dexAt("ghcr.io/dexidp/dex:v2.41.1@sha256:bc7cfce7c17f52864e2bb2a4dc1d2f86a41e3019f6d42e81d92a301fad0c8a1d"))
	out, n := checkComponents(t, certManagerAPI("v1.17.2"), objects...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "moves v1.17.2 to v1.21.4 one minor at a time: v1.18.6, v1.19.6, v1.20.5, v1.21.4.")
	assert.Contains(t, out, "Dex: the upgrade moves ghcr.io/dexidp/dex:v2.41.1 to v2.46.1")
	assert.NotContains(t, out, "sha256", "the digest adds nothing to the plan")
}

func TestCheckComponentVersionsReportsNewerReleasesAsLeftAlone(t *testing.T) {
	objects := append(certManagerAt("v1.22.0"), dexAt("ghcr.io/dexidp/dex:v2.47.0"))
	out, n := checkComponents(t, certManagerAPI("v1.22.0"), objects...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "The upgrade keeps cert-manager's release: it runs v1.22.0, newer than v1.21.4")
	assert.Contains(t, out, "The upgrade leaves Dex as it is: it runs v2.47.0, newer than v2.46.1")
}

// The check reads the release the way the upgrade does: the oldest of the CRD
// label and the three Deployments, so a half-applied step shows its start.
func TestCheckComponentVersionsStartsFromTheOldestCertManagerPart(t *testing.T) {
	objects := certManagerAt("v1.18.6")
	objects[2] = rolledOutDeployment("cert-manager", "cert-manager-webhook", corev1.Container{Name: "cert-manager-webhook", Image: "quay.io/jetstack/cert-manager-webhook:v1.17.2"})
	out, n := checkComponents(t, certManagerAPI("v1.18.6"), objects...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "moves v1.17.2 to v1.21.4")

	out, _ = checkComponents(t, certManagerAPI("v1.22.0"))
	assert.Contains(t, out, "keeps cert-manager's release: it runs v1.22.0", "CRDs alone still name the release")

	out, _ = checkComponents(t, certManagerAPI(""))
	assert.Contains(t, out, "no release label", "an unlabeled CRD is not a fresh cluster")
}

// A release kip cannot place on the path is left alone and the upgrade goes
// on, so it is a warning. A rollout the upgrade would wait for and stop on is a
// decision.
func TestCheckComponentVersionsCountsOnlyWhatStopsTheUpgrade(t *testing.T) {
	custom := certManagerAt("v1.21.4")
	custom[1] = rolledOutDeployment("cert-manager", "cert-manager", corev1.Container{Name: "cert-manager-controller", Image: "registry.example.com/cert-manager-controller:custom"})
	out, n := checkComponents(t, certManagerAPI("v1.21.4"), custom...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "!  The upgrade keeps cert-manager's release: kip cannot read a cert-manager release")
	assert.Contains(t, out, "Dex: not installed")

	out, n = checkComponents(t, certManagerAPI("v1.15.5"), certManagerAt("v1.15.5")...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "older than v1.17.2")

	stuck := certManagerAt("v1.18.6")
	stuck[1].(*appsv1.Deployment).Status.AvailableReplicas = 0
	out, n = checkComponents(t, nil, stuck...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager has not finished rolling out")

	stuckPin := rolledOutDeployment("dex", "dex", corev1.Container{Name: "dex", Image: installer.DexImage()})
	stuckPin.Status.UpdatedReplicas = 0
	out, n = checkComponents(t, nil, append(certManagerAt("v1.21.4"), stuckPin)...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "Dex v2.46.1 has not finished rolling out")

	out, n = checkComponents(t, nil, rolledOutDeployment("dex", "dex", corev1.Container{Name: "proxy", Image: "example.com/proxy:v1.0.0"}))
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "the dex Deployment has no dex container")
}

// An old Dex stuck mid-rollout is replaced rather than waited for, so the
// check says that instead of promising a wait.
func TestCheckComponentVersionsReplacesAStuckOldDex(t *testing.T) {
	stuck := dexAt("ghcr.io/dexidp/dex:v2.41.1")
	stuck.Status.UpdatedReplicas = 0
	out, n := checkComponents(t, nil, append(certManagerAt("v1.21.4"), stuck)...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "ghcr.io/dexidp/dex:v2.41.1 has not finished rolling out. The upgrade replaces it with v2.46.1")
}

// --skip-system never reaches cert-manager or Dex, so its check leaves them out.
func TestUpgradeChecksLeaveComponentsOutWithSkipSystem(t *testing.T) {
	broken := rolledOutDeployment("dex", "dex", corev1.Container{Name: "proxy", Image: "example.com/proxy:v1.0.0"})
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(appScheme(),
		map[schema.GroupVersionResource]string{crdGVR: "CustomResourceDefinitionList"})
	var out bytes.Buffer
	require.NoError(t, runUpgradeChecks(context.Background(), clusterOn("v1.32.5+k3s1", broken), dyn, &out, "0.48.0", false))
	assert.NotContains(t, out.String(), "Dex")
	assert.NotContains(t, out.String(), "KEDA")

	out.Reset()
	require.Error(t, runUpgradeChecks(context.Background(), clusterOn("v1.36.8+k3s1", broken), dyn, &out, "0.48.0", true))
	assert.Contains(t, out.String(), "no dex container")
}

func TestCheckComponentVersionsOnAnUpToDateCluster(t *testing.T) {
	out, n := checkComponents(t, certManagerAPI("v1.21.4"), certManagerAt("v1.21.4")...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "cert-manager v1.21.4: nothing to move.")
	assert.NotContains(t, out, "cert-manager: not installed")
}

func TestCheckComponentVersionsOnAFreshOrPatchOnlyCluster(t *testing.T) {
	out, n := checkComponents(t, nil)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "cert-manager: not installed. The upgrade installs v1.21.4, without the letsencrypt-prod issuer")
	assert.Contains(t, out, "Dex: not installed")

	out, n = checkComponents(t, nil, certManagerAt("v1.21.2")...)
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "cert-manager: the upgrade moves v1.21.2 to v1.21.4.\n", "a patch move is a single step")
}

// Placement waits for every platform Deployment without an owner, so a stuck
// one counts even when the component step leaves it alone.
func TestCheckComponentVersionsCountsAStuckReleaseItLeavesAlone(t *testing.T) {
	stuck := certManagerAt("v1.22.0")
	stuck[0].(*appsv1.Deployment).Status.AvailableReplicas = 0
	out, n := checkComponents(t, certManagerAPI("v1.22.0"), stuck...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "keeps cert-manager's release")
	assert.Contains(t, out, "cert-manager has not finished rolling out")

	stuckDex := dexAt("ghcr.io/dexidp/dex:v2.47.0")
	stuckDex.Status.AvailableReplicas = 0
	out, n = checkComponents(t, nil, append(certManagerAt("v1.21.4"), stuckDex)...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "leaves Dex as it is")
	assert.Contains(t, out, "Dex has not finished rolling out")
}

// Missing Deployments are recreated by applying the release again, which the
// check shows instead of "nothing to move".
func TestCheckComponentVersionsReportsMissingDeployments(t *testing.T) {
	out, n := checkComponents(t, certManagerAPI("v1.21.4"))
	assert.Equal(t, 0, n)
	assert.Contains(t, out, "cert-manager: Deployments missing: cert-manager-cainjector, cert-manager, cert-manager-webhook. The upgrade applies v1.21.4, which recreates them.")
	assert.NotContains(t, out, "nothing to move")

	out, _ = checkComponents(t, certManagerAPI("v1.20.5"), certManagerAt("v1.20.5")[:2]...)
	assert.Contains(t, out, "cert-manager: Deployments missing: cert-manager-webhook. The upgrade applies v1.21.4, which recreates them.")
	assert.Contains(t, out, "moves v1.20.5 to v1.21.4.")
}

// Before 1.18 the upgrade patches the CA Certificates, and a release it keeps
// is never re-applied, so in both cases a missing webhook stops the upgrade at
// the first Certificate write. The check must not suggest a full older apply,
// which would move parts that already advanced back.
func TestCheckComponentVersionsNeedsTheWebhookWhereTheUpgradeWontRecreateIt(t *testing.T) {
	out, n := checkComponents(t, certManagerAPI("v1.17.2"), certManagerAt("v1.17.2")[:2]...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager-webhook is missing")
	assert.NotContains(t, out, "kubectl apply")

	out, n = checkComponents(t, certManagerAPI("v1.18.6"), certManagerAt("v1.17.2")[:2]...)
	assert.Equal(t, 1, n, "a half-applied step with a missing webhook")
	assert.NotContains(t, out, "kubectl apply")

	out, n = checkComponents(t, certManagerAPI("v1.22.0"), certManagerAt("v1.22.0")[:2]...)
	assert.Equal(t, 1, n, "a kept newer release never recreates the webhook")
	assert.Contains(t, out, "cert-manager-webhook is missing")

	_, n = checkComponents(t, certManagerAPI("v1.17.2"))
	assert.Equal(t, 1, n, "CRDs alone below 1.18 still need the webhook for the CA step")

	out, n = checkComponents(t, certManagerAPI("v1.18.6"), certManagerAt("v1.18.6")[:2]...)
	assert.Equal(t, 0, n, "from 1.18 on the apply recreates the webhook itself")
	assert.Contains(t, out, "Deployments missing: cert-manager-webhook")
}

// A webhook scaled to zero counts as rolled out but serves nothing, so the
// Certificate writes before 1.18 would fail just as with a missing one.
func TestCheckComponentVersionsNeedsAWebhookThatServes(t *testing.T) {
	objects := certManagerAt("v1.17.2")
	webhook := objects[2].(*appsv1.Deployment)
	webhook.Spec.Replicas = ptr.To[int32](0)
	webhook.Status = appsv1.DeploymentStatus{ObservedGeneration: webhook.Generation}
	out, n := checkComponents(t, certManagerAPI("v1.17.2"), objects...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager-webhook is scaled to zero")
}

// Below a component's Kubernetes floor the upgrade writes nothing to it, so
// the check says so instead of listing steps that will not run.
func TestCheckComponentVersionsReportsTheKubernetesFloors(t *testing.T) {
	objects := append(certManagerAt("v1.17.2"), dexAt("ghcr.io/dexidp/dex:v2.41.1"))
	out, n := checkComponentsOn(t, "v1.32.5+k3s1", certManagerAPI("v1.17.2"), objects...)
	assert.Equal(t, 0, n, "a component kept below its floor is a warning, the upgrade goes on")
	assert.Contains(t, out, "!  The upgrade keeps cert-manager's release: this cluster runs Kubernetes v1.32.5+k3s1, and cert-manager v1.21.4 needs Kubernetes 1.33 or later")
	assert.NotContains(t, out, "one minor at a time: v1.18.6")
	assert.Contains(t, out, "!  The upgrade keeps KEDA's release: this cluster runs Kubernetes v1.32.5+k3s1, and KEDA 2.21.2 needs Kubernetes 1.34 or later")
	assert.Contains(t, out, "Dex: the upgrade moves", "Dex has no floor")

	out, _ = checkComponentsOn(t, "v1.33.4+k3s1", certManagerAPI("v1.17.2"), objects...)
	assert.Contains(t, out, "moves v1.17.2 to v1.21.4 one minor at a time")
	assert.Contains(t, out, "keeps KEDA's release")

	out, _ = checkComponentsOn(t, "v1.34.0-rc.1+k3s1", certManagerAPI("v1.17.2"), objects...)
	assert.NotContains(t, out, "KEDA", "KEDA is re-applied like every other component on its floor")
}

// The upgrade still waits for a cert-manager it leaves below the floor when it
// places the platform, so a stuck one stays a decision.
func TestCheckComponentVersionsCountsAStuckCertManagerBelowTheFloor(t *testing.T) {
	stuck := certManagerAt("v1.17.2")
	stuck[0].(*appsv1.Deployment).Status.AvailableReplicas = 0
	out, n := checkComponentsOn(t, "v1.32.5+k3s1", certManagerAPI("v1.17.2"), stuck...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "keeps cert-manager's release: this cluster runs Kubernetes")
	assert.Contains(t, out, "cert-manager has not finished rolling out")
}

// Below the floor the components after cert-manager still write
// Certificates, so they need a serving webhook and the cert-manager API.
func TestCheckComponentVersionsNeedsTheWebhookBelowTheFloor(t *testing.T) {
	crds := certManagerAPI("v1.17.2")
	out, n := checkComponentsOn(t, "v1.32.5+k3s1", crds, certManagerAt("v1.17.2")[:2]...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager-webhook is missing")

	scaled := certManagerAt("v1.17.2")
	webhook := scaled[2].(*appsv1.Deployment)
	webhook.Spec.Replicas = ptr.To[int32](0)
	webhook.Status = appsv1.DeploymentStatus{ObservedGeneration: webhook.Generation}
	out, n = checkComponentsOn(t, "v1.32.5+k3s1", crds, scaled...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager-webhook is scaled to zero")

	out, n = checkComponentsOn(t, "v1.32.5+k3s1", nil)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager is not installed, and the upgrade cannot install it: this cluster runs Kubernetes v1.32.5+k3s1")

	_, n = checkComponentsOn(t, "v1.32.5+k3s1", crds, certManagerAt("v1.17.2")...)
	assert.Equal(t, 0, n, "a healthy cert-manager below the floor is only a warning")
}

// Placement skips Deployments with an owner, so a stuck one there holds up
// only a component step that waits for it directly.
func TestCheckComponentVersionsCountsOnlyTheRolloutsTheUpgradeWaitsFor(t *testing.T) {
	owned := func(objects []runtime.Object) []runtime.Object {
		d := objects[0].(*appsv1.Deployment)
		d.Status.AvailableReplicas = 0
		d.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Operator", Name: "cert-manager", UID: "u1"}}
		return objects
	}
	_, n := checkComponentsOn(t, "v1.32.5+k3s1", certManagerAPI("v1.17.2"), owned(certManagerAt("v1.17.2"))...)
	assert.Equal(t, 0, n, "below the floor only placement waits, and it skips owned Deployments")

	_, n = checkComponents(t, certManagerAPI("v1.22.0"), owned(certManagerAt("v1.22.0"))...)
	assert.Equal(t, 0, n, "a kept release is waited for only by placement")

	out, n := checkComponents(t, certManagerAPI("v1.20.5"), owned(certManagerAt("v1.20.5"))...)
	assert.Equal(t, 1, n, "a release the upgrade moves is waited for directly, owner or not")
	assert.Contains(t, out, "cert-manager has not finished rolling out")

	dex := dexAt("ghcr.io/dexidp/dex:v2.47.0")
	dex.Status.AvailableReplicas = 0
	dex.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Operator", Name: "dex", UID: "u2"}}
	_, n = checkComponents(t, nil, append(certManagerAt("v1.21.4"), dex)...)
	assert.Equal(t, 0, n, "a Dex the upgrade leaves alone is waited for only by placement")
}

func TestCheckComponentVersionsStopsOnAnUnreadableKubernetesVersion(t *testing.T) {
	var out bytes.Buffer
	_, err := checkComponentVersions(context.Background(), clusterOn("1.36"), certManagerCRDs(), &out, "0.48.0")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "Kubernetes version")
}

// A plain upgrade says how cert-manager and Dex move before its one prompt,
// in the words --check uses, so the operator confirms the steps themselves.
func TestSystemUpgradePlanSaysHowComponentsMove(t *testing.T) {
	cs := clusterOn("v1.36.8+k3s1", append(certManagerAt("v1.17.2"), dexAt("ghcr.io/dexidp/dex:v2.41.1"))...)
	dyn := certManagerCRDs(certificateCRD("v1.17.2"))
	moves := func(w io.Writer) error {
		_, err := checkComponentVersions(context.Background(), cs, dyn, w, "0.48.0")
		return err
	}
	components := []installer.SystemComponent{{Name: "cert-manager"}, {Name: "dex"}}
	var out bytes.Buffer
	require.NoError(t, printSystemPlan(&out, "203.0.113.10", components, installer.NetworkChange{Running: "wireguard"}, longhornStep{}, moves))
	plan := out.String()
	assert.Contains(t, plan, "System components to reconcile on 203.0.113.10")
	assert.Contains(t, plan, "cert-manager: the upgrade moves v1.17.2 to v1.21.4 one minor at a time: v1.18.6, v1.19.6, v1.20.5, v1.21.4.")
	assert.Contains(t, plan, "Dex: the upgrade moves ghcr.io/dexidp/dex:v2.41.1 to v2.46.1")
	assert.Less(t, strings.Index(plan, "    - dex"), strings.Index(plan, "cert-manager: the upgrade moves"), "the moves follow the component list")
	assert.NotContains(t, plan, "pod network")

	failing := func(io.Writer) error { return errors.New("reading the cert-manager Certificate CRD: forbidden") }
	err := printSystemPlan(&out, "203.0.113.10", components, installer.NetworkChange{Running: "wireguard"}, longhornStep{}, failing)
	require.Error(t, err, "a plan it cannot read is not confirmed blind")
}

// A kept release and the first move into 1.18 both write Certificates before
// any manifest is applied, so they need the Certificate API and a webhook that
// serves, owner or not.
func TestCheckComponentVersionsNeedsTheCertificateAPIAndAServingWebhook(t *testing.T) {
	out, n := checkComponents(t, nil, certManagerAt("v1.22.0")...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "Certificate CRD is missing")

	_, n = checkComponents(t, nil, certManagerAt("v1.17.2")...)
	assert.Equal(t, 1, n, "the CA step before 1.18 reads Certificates")

	_, n = checkComponentsOn(t, "v1.32.5+k3s1", nil, certManagerAt("v1.17.2")...)
	assert.Equal(t, 1, n, "below the floor nothing restores the CRD")

	_, n = checkComponents(t, nil, certManagerAt("v1.20.5")...)
	assert.Equal(t, 0, n, "a move from 1.18 on applies the manifest, CRDs included, first")

	idle := certManagerAt("v1.22.0")
	webhook := idle[2].(*appsv1.Deployment)
	webhook.Status.AvailableReplicas = 0
	webhook.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Operator", Name: "cert-manager", UID: "u3"}}
	out, n = checkComponents(t, certManagerAPI("v1.22.0"), idle...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager-webhook has no available pod")

	controller := certManagerAt("v1.22.0")
	c := controller[1].(*appsv1.Deployment)
	c.Status.AvailableReplicas = 0
	c.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Operator", Name: "cert-manager", UID: "u4"}}
	out, n = checkComponents(t, certManagerAPI("v1.22.0"), controller...)
	assert.Equal(t, 1, n, "an owned controller skips placement's wait, but the Certificates the later steps wait for still need it")
	assert.Contains(t, out, "The cert-manager controller has no available pod")

	cainjector := certManagerAt("v1.22.0")
	ci := cainjector[0].(*appsv1.Deployment)
	ci.Status.AvailableReplicas = 0
	ci.OwnerReferences = []metav1.OwnerReference{{APIVersion: "example.com/v1", Kind: "Operator", Name: "cert-manager", UID: "u5"}}
	_, n = checkComponents(t, certManagerAPI("v1.22.0"), cainjector...)
	assert.Equal(t, 0, n, "a stuck owned cainjector with a serving webhook and controller holds nothing up")
}

// The release, the DNS settings and server placement can each change a pod
// template, and a paused Deployment never rolls a change out, so any paused
// cert-manager or Dex Deployment is a decision.
func TestCheckComponentVersionsNeedsPausedDeploymentsResumed(t *testing.T) {
	pausedDex := dexAt("ghcr.io/dexidp/dex:v2.41.1")
	pausedDex.Spec.Paused = true
	out, n := checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), pausedDex)...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "Dex: its Deployment is paused")

	pausedNewer := dexAt("ghcr.io/dexidp/dex:v2.47.0")
	pausedNewer.Spec.Paused = true
	_, n = checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), pausedNewer)...)
	assert.Equal(t, 1, n, "placement may still change a Dex the upgrade leaves as it is")

	pausedPin := dexAt(installer.DexImage())
	pausedPin.Spec.Paused = true
	_, n = checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), pausedPin)...)
	assert.Equal(t, 1, n, "placement may still change a Dex at the pin")

	for _, release := range []string{"v1.20.5", "v1.21.4", "v1.22.0"} {
		paused := certManagerAt(release)
		paused[1].(*appsv1.Deployment).Spec.Paused = true
		out, n = checkComponents(t, certManagerAPI(release), paused...)
		assert.Equal(t, 1, n, release)
		assert.Contains(t, out, "cert-manager has paused Deployments (cert-manager)", release)
	}

	// A paused part never hides an earlier stop: before 1.18 a missing CRD
	// fails the CA step before anything rolls out.
	paused := certManagerAt("v1.17.2")
	paused[1].(*appsv1.Deployment).Spec.Paused = true
	out, _ = checkComponents(t, nil, paused...)
	assert.Contains(t, out, "Certificate CRD is missing")
}

// Before 1.18 a move waits for every present Deployment before it reads a
// Certificate, and reading one needs the API before the webhook, so the check
// names the first stop.
func TestCheckComponentVersionsNamesTheFirstStopOfAMove(t *testing.T) {
	stuck := certManagerAt("v1.17.2")
	stuck[0].(*appsv1.Deployment).Status.AvailableReplicas = 0
	out, n := checkComponents(t, nil, stuck...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager has not finished rolling out")
	assert.NotContains(t, out, "Certificate CRD is missing")

	out, n = checkComponents(t, nil, certManagerAt("v1.17.2")[:2]...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "Certificate CRD is missing")
	assert.NotContains(t, out, "cert-manager-webhook is missing")
}

// The service CA step writes an Issuer and a ClusterIssuer after the
// cert-manager step, and only a release the upgrade applies brings their CRDs
// back.
func TestCheckComponentVersionsNeedsTheIssuerAPIsOnAKeptRelease(t *testing.T) {
	for _, missing := range []int{1, 2} {
		api := certManagerAPI("v1.22.0")
		name := api[missing].(*unstructured.Unstructured).GetName()
		without := append(append([]runtime.Object{}, api[:missing]...), api[missing+1:]...)
		out, n := checkComponents(t, without, certManagerAt("v1.22.0")...)
		assert.Equal(t, 1, n, name)
		assert.Contains(t, out, "cert-manager is missing CRDs: "+name+".", name)

		_, n = checkComponentsOn(t, "v1.32.5+k3s1", without, certManagerAt("v1.22.0")...)
		assert.Equal(t, 1, n, "below the floor too: %s", name)
	}

	_, n := checkComponents(t, []runtime.Object{certificateCRD("v1.20.5")}, certManagerAt("v1.20.5")...)
	assert.Equal(t, 0, n, "a move applies the manifest, which brings the issuer CRDs back")

	out, _ := checkComponents(t, certManagerAPI("v1.22.0")[:2], certManagerAt("v1.22.0")[:2]...)
	assert.Contains(t, out, "cert-manager is missing CRDs: clusterissuers.cert-manager.io", "the API is needed before admission runs")
	assert.NotContains(t, out, "cert-manager-webhook is missing")
}

// A kept release gets no manifest, so a missing part stays missing, and the
// Certificates the later steps wait for need a running controller.
func TestCheckComponentVersionsNeedsEveryPartOfAKeptRelease(t *testing.T) {
	noController := []runtime.Object{certManagerAt("v1.22.0")[0], certManagerAt("v1.22.0")[2]}
	out, n := checkComponents(t, certManagerAPI("v1.22.0"), noController...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "cert-manager: Deployments missing: cert-manager. The upgrade keeps cert-manager's release")

	_, n = checkComponentsOn(t, "v1.32.5+k3s1", certManagerAPI("v1.17.2"), certManagerAt("v1.17.2")[1:]...)
	assert.Equal(t, 1, n, "below the floor a missing cainjector stays missing")

	scaled := certManagerAt("v1.22.0")
	controller := scaled[1].(*appsv1.Deployment)
	controller.Spec.Replicas = ptr.To[int32](0)
	controller.Status = appsv1.DeploymentStatus{ObservedGeneration: controller.Generation}
	out, n = checkComponents(t, certManagerAPI("v1.22.0"), scaled...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "The cert-manager controller is scaled to zero")

	// The controller stops the upgrade before a missing cainjector would
	// matter, so it is named first.
	both := certManagerAt("v1.22.0")[1:]
	both[0].(*appsv1.Deployment).Status.AvailableReplicas = 0
	out, _ = checkComponents(t, certManagerAPI("v1.22.0"), both...)
	assert.Contains(t, out, "The cert-manager controller has no available pod")

	out, n = checkComponents(t, certManagerAPI("v1.20.5"), certManagerAt("v1.20.5")[0], certManagerAt("v1.20.5")[2])
	assert.Equal(t, 0, n, "a move applies the manifest, which recreates the controller")
	assert.Contains(t, out, "Deployments missing: cert-manager. The upgrade applies v1.21.4, which recreates them.")
}

// kubectl rollout status also waits for every updated replica to be
// available, which a scale-down the ReplicaSet has not finished is not.
func TestCheckComponentVersionsWaitsLikeRolloutStatus(t *testing.T) {
	scaling := dexAt(installer.DexImage())
	scaling.Status = appsv1.DeploymentStatus{ObservedGeneration: 2, Replicas: 2, UpdatedReplicas: 2, AvailableReplicas: 1}
	out, n := checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), scaling)...)
	assert.Equal(t, 1, n)
	assert.Contains(t, out, "Dex v2.46.1 has not finished rolling out")

	scaling.Status.AvailableReplicas = 2
	_, n = checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), scaling)...)
	assert.Equal(t, 0, n, "every updated replica available is done, as for kubectl")

	scaling.Status.Conditions = []appsv1.DeploymentCondition{{Type: appsv1.DeploymentProgressing, Status: corev1.ConditionFalse, Reason: "ProgressDeadlineExceeded"}}
	_, n = checkComponents(t, certManagerAPI("v1.21.4"), append(certManagerAt("v1.21.4"), scaling)...)
	assert.Equal(t, 1, n, "kubectl fails the wait on an expired progress deadline")
}
