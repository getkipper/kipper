package cmd

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/kip/internal/installer"
)

// checkComponentVersions reports how the upgrade moves the components it does
// not simply re-apply: cert-manager, which goes one minor at a time, and Dex,
// whose image alone changes, and which components it leaves below their
// Kubernetes floor. A release kip leaves as it is gets a warning. State that
// would stop the upgrade in these steps needs a decision: a rollout it waits
// for, a missing or unavailable part or CRD it writes through, a paused
// Deployment. A plain upgrade prints the same report before it asks to go on.
func checkComponentVersions(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, out io.Writer, _ string) (int, error) {
	info, err := clientset.Discovery().ServerVersion()
	if err != nil {
		return 0, fmt.Errorf("reading the Kubernetes version: %w", err)
	}
	decisions, err := checkCertManager(ctx, clientset, dyn, out, info.GitVersion)
	if err != nil {
		return 0, err
	}
	n, err := checkDex(ctx, clientset, out)
	if err != nil {
		return 0, err
	}
	if err := checkKEDA(out, info.GitVersion); err != nil {
		return 0, err
	}
	return decisions + n, nil
}

// checkKEDA reports a KEDA the upgrade leaves below its Kubernetes floor. Above
// it KEDA is re-applied like the other components, so there is nothing to say.
func checkKEDA(out io.Writer, gitVersion string) error {
	err := installer.KEDAKubernetesFloor(gitVersion)
	if reason, ok := installer.SkipReason(err); ok {
		_, _ = fmt.Fprintf(out, "  !  The upgrade keeps KEDA's release: %s.\n", reason)
		return nil
	}
	return err
}

func checkCertManager(ctx context.Context, clientset kubernetes.Interface, dyn dynamic.Interface, out io.Writer, gitVersion string) (int, error) {
	floorErr := installer.CertManagerKubernetesFloor(gitVersion)
	belowFloor, below := installer.SkipReason(floorErr)
	if floorErr != nil && !below {
		return 0, floorErr
	}
	crdPresent, crd, err := certManagerCRDRelease(ctx, dyn)
	if err != nil {
		return 0, err
	}
	containers := map[string]map[string]string{}
	// The cert-manager step waits for every Deployment (settled). A release
	// the upgrade keeps is waited for only by placement, which skips
	// Deployments with an owner (placementSettled).
	settled, placementSettled := true, true
	var missing []string
	scaledDown, webhookUnavailable := false, false
	controllerScaledDown, controllerUnavailable := false, false
	var paused []string
	for _, name := range installer.CertManagerDeployments() {
		d, err := clientset.AppsV1().Deployments("cert-manager").Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, name)
			continue
		}
		if err != nil {
			return 0, fmt.Errorf("reading the %s Deployment: %w", name, err)
		}
		containers[name] = containerImages(d)
		settled = settled && deploymentRolledOut(d)
		placementSettled = placementSettled && (deploymentRolledOut(d) || len(d.OwnerReferences) > 0)
		if d.Spec.Paused {
			paused = append(paused, name)
		}
		switch name {
		case "cert-manager-webhook":
			scaledDown = d.Spec.Replicas != nil && *d.Spec.Replicas == 0
			webhookUnavailable = d.Status.AvailableReplicas == 0
		case "cert-manager":
			controllerScaledDown = d.Spec.Replicas != nil && *d.Spec.Replicas == 0
			controllerUnavailable = d.Status.AvailableReplicas == 0
		}
	}

	target := installer.CertManagerTarget()
	var installed, reason string
	var steps []string
	skipped := below
	if below {
		// Nothing is written to cert-manager below the floor, but the
		// components after it still write Certificates.
		reason = belowFloor
		if !crdPresent && len(containers) == 0 {
			_, _ = fmt.Fprintf(out, "  ✗  cert-manager is not installed, and the upgrade cannot install it: %s. The upgrade would stop at the first Certificate it writes.\n", belowFloor)
			return 1, nil
		}
	} else {
		installed, err = installer.CertManagerInstalled(crdPresent, crd, containers)
		if err == nil && installed == "" {
			_, _ = fmt.Fprintf(out, "  !  cert-manager: not installed. The upgrade installs %s, without the letsencrypt-prod issuer, which only kip install creates.\n", target)
			return 0, nil
		}
		if err == nil {
			steps, err = installer.CertManagerSteps(installed)
		}
		reason, skipped = installer.SkipReason(err)
		if err != nil && !skipped {
			return 0, err
		}
	}
	if skipped {
		_, _ = fmt.Fprintf(out, "  !  The upgrade keeps cert-manager's release: %s.\n", reason)
	}
	// A move waits for the Deployments it finds before it writes anything,
	// so one that has not finished rolling out is where it would stop first.
	if !skipped && !settled {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager has not finished rolling out. The upgrade waits for it and stops if it does not finish.\n")
		return 1, nil
	}
	// cert-manager's admission webhooks fail closed, so without a serving
	// webhook the API server rejects every Certificate write the upgrade makes
	// before it applies a manifest, and all of them on a release it keeps.
	writesBeforeApply := skipped || installer.CrossesKeepCAKeys(installed)
	// Reading or writing a Certificate needs the API before the webhook.
	if writesBeforeApply && !crdPresent {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager's Certificate CRD is missing, and the upgrade writes Certificates before any cert-manager manifest could restore it. "+
			"Restore the CRDs of the release cert-manager runs, then check again.\n")
		return 1, nil
	}
	// The service CA step needs these APIs before admission runs, and only a
	// release the upgrade applies restores them.
	if skipped {
		missingAPIs, err := missingIssuerCRDs(ctx, dyn)
		if err != nil {
			return 0, err
		}
		if len(missingAPIs) > 0 {
			_, _ = fmt.Fprintf(out, "  ✗  cert-manager is missing CRDs: %s. The service CA step writes an Issuer and a ClusterIssuer, and the upgrade keeps cert-manager's release. "+
				"Restore the CRDs of the release cert-manager runs, then check again.\n", strings.Join(missingAPIs, ", "))
			return 1, nil
		}
	}
	if writesBeforeApply && slices.Contains(missing, "cert-manager-webhook") {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager-webhook is missing, and the upgrade needs it to update Certificates. "+
			"Restore that Deployment from the release the rest of cert-manager runs, then check again.\n")
		return 1, nil
	}
	if writesBeforeApply && scaledDown {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager-webhook is scaled to zero, and the upgrade writes Certificates through it. Scale it back up, then check again.\n")
		return 1, nil
	}
	// An owner keeps a Deployment out of placement's wait, but the webhook
	// still has to serve those writes.
	if writesBeforeApply && webhookUnavailable {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager-webhook has no available pod, and the upgrade writes Certificates through it. Get it serving again, then check again.\n")
		return 1, nil
	}
	// A kept release gets no manifest, so nothing recreates a missing part,
	// and Certificates the later steps wait for need the controller to issue.
	if skipped && controllerScaledDown {
		_, _ = fmt.Fprintf(out, "  ✗  The cert-manager controller is scaled to zero, and the Certificates the upgrade waits for need it. Scale it back up, then check again.\n")
		return 1, nil
	}
	// An owner keeps the controller out of placement's wait, but not out of
	// issuing.
	if skipped && controllerUnavailable {
		_, _ = fmt.Fprintf(out, "  ✗  The cert-manager controller has no available pod, and the Certificates the upgrade waits for need it. Get it running again, then check again.\n")
		return 1, nil
	}
	if skipped && len(missing) > 0 {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager: Deployments missing: %s. The upgrade keeps cert-manager's release, so nothing recreates them. "+
			"Restore them from the release the rest of cert-manager runs, then check again.\n", strings.Join(missing, ", "))
		return 1, nil
	}
	// The release, the DNS settings and server placement can each change a
	// pod template, which a paused Deployment never rolls out.
	if len(paused) > 0 {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager has paused Deployments (%s), and the upgrade may change their pod templates. Resume the rollout, then check again.\n", strings.Join(paused, ", "))
		return 1, nil
	}
	// A cert-manager the upgrade leaves alone is still waited for when the
	// platform is placed on the server.
	if skipped && !placementSettled {
		_, _ = fmt.Fprintf(out, "  ✗  cert-manager has not finished rolling out. The upgrade waits for it and stops if it does not finish.\n")
		return 1, nil
	}
	if skipped {
		return 0, nil
	}
	if len(missing) > 0 {
		_, _ = fmt.Fprintf(out, "  !  cert-manager: Deployments missing: %s. The upgrade applies %s, which recreates them.\n", strings.Join(missing, ", "), steps[0])
	}
	if installed == target && len(missing) > 0 {
		return 0, nil
	}
	if installed == target {
		_, _ = fmt.Fprintf(out, "  ✔  cert-manager %s: nothing to move.\n", target)
		return 0, nil
	}
	if len(steps) == 1 {
		_, _ = fmt.Fprintf(out, "  ✔  cert-manager: the upgrade moves %s to %s.\n", installed, target)
		return 0, nil
	}
	_, _ = fmt.Fprintf(out, "  ✔  cert-manager: the upgrade moves %s to %s one minor at a time: %s.\n", installed, target, strings.Join(steps, ", "))
	return 0, nil
}

func checkDex(ctx context.Context, clientset kubernetes.Interface, out io.Writer) (int, error) {
	d, err := clientset.AppsV1().Deployments("dex").Get(ctx, "dex", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, _ = fmt.Fprintf(out, "  !  Dex: not installed. The upgrade leaves it out.\n")
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reading the dex Deployment: %w", err)
	}
	image, ok := containerImages(d)["dex"]
	if !ok {
		_, _ = fmt.Fprintf(out, "  ✗  Dex: the dex Deployment has no dex container. The upgrade stops at Dex.\n")
		return 1, nil
	}
	if d.Spec.Paused {
		_, _ = fmt.Fprintf(out, "  ✗  Dex: its Deployment is paused, and the upgrade may change its pod template. Resume the rollout, then check again.\n")
		return 1, nil
	}
	needed, err := installer.DexUpgradeNeeded(image)
	if reason, ok := installer.SkipReason(err); ok {
		_, _ = fmt.Fprintf(out, "  !  The upgrade leaves Dex as it is: %s.\n", reason)
		if !deploymentRolledOut(d) && len(d.OwnerReferences) == 0 {
			_, _ = fmt.Fprintf(out, "  ✗  Dex has not finished rolling out. The upgrade waits for it when it places the platform on the server and stops if it does not finish.\n")
			return 1, nil
		}
		return 0, nil
	}
	if !needed && !deploymentRolledOut(d) {
		_, _ = fmt.Fprintf(out, "  ✗  Dex %s has not finished rolling out. The upgrade waits for it and stops if it does not finish.\n", installer.DexTarget())
		return 1, nil
	}
	if !needed {
		_, _ = fmt.Fprintf(out, "  ✔  Dex %s: nothing to move.\n", installer.DexTarget())
		return 0, nil
	}
	shown, _, _ := strings.Cut(image, "@")
	if !deploymentRolledOut(d) {
		_, _ = fmt.Fprintf(out, "  !  Dex: %s has not finished rolling out. The upgrade replaces it with %s and waits for that rollout.\n", shown, installer.DexTarget())
		return 0, nil
	}
	_, _ = fmt.Fprintf(out, "  ✔  Dex: the upgrade moves %s to %s, keeping its configuration and users.\n", shown, installer.DexTarget())
	return 0, nil
}

// certManagerCRDRelease reports whether cert-manager's Certificate CRD exists
// and returns the app.kubernetes.io/version label its manifest sets.
func certManagerCRDRelease(ctx context.Context, dyn dynamic.Interface) (bool, string, error) {
	crd, err := dyn.Resource(crdGVR).Get(ctx, "certificates.cert-manager.io", metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, "", nil
	}
	if err != nil {
		return false, "", fmt.Errorf("reading the cert-manager Certificate CRD: %w", err)
	}
	return true, crd.GetLabels()["app.kubernetes.io/version"], nil
}

// issuerCRDs are the CRDs of the Issuer and ClusterIssuer that the service CA
// step writes after the cert-manager step.
var issuerCRDs = []string{"issuers.cert-manager.io", "clusterissuers.cert-manager.io"}

// missingIssuerCRDs returns the issuerCRDs the cluster does not serve.
func missingIssuerCRDs(ctx context.Context, dyn dynamic.Interface) ([]string, error) {
	var missing []string
	for _, name := range issuerCRDs {
		_, err := dyn.Resource(crdGVR).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			missing = append(missing, name)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading the %s CRD: %w", name, err)
		}
	}
	return missing, nil
}

// containerImages maps each container of a Deployment's pod template to its image.
func containerImages(d *appsv1.Deployment) map[string]string {
	images := map[string]string{}
	for _, c := range d.Spec.Template.Spec.Containers {
		images[c.Name] = c.Image
	}
	return images
}

// deploymentRolledOut reports whether every replica runs the current pod
// template, is available, and no pod from an older template remains.
func deploymentRolledOut(d *appsv1.Deployment) bool {
	want := int32(1)
	if d.Spec.Replicas != nil {
		want = *d.Spec.Replicas
	}
	s := d.Status
	// As kubectl rollout status: every updated replica must be available too,
	// which a scale-down the ReplicaSet has not finished is not, and an
	// expired progress deadline fails the wait whatever the counts say.
	for _, c := range s.Conditions {
		if c.Type == appsv1.DeploymentProgressing && c.Reason == "ProgressDeadlineExceeded" {
			return false
		}
	}
	return s.ObservedGeneration >= d.Generation && s.UpdatedReplicas >= want && s.AvailableReplicas >= want &&
		s.Replicas <= s.UpdatedReplicas && s.AvailableReplicas >= s.UpdatedReplicas
}
