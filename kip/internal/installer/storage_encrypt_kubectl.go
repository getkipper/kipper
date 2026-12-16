package installer

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"

	"github.com/getkipper/kipper/controller/pkg/platform"
)

var _ EncryptionCluster = KubectlMoveCluster{}

func (k KubectlMoveCluster) ReadVolume(handle string) (*MoveVolume, error) {
	var object map[string]any
	found, err := k.getJSON("Longhorn volume "+handle, "kubectl -n longhorn-system get volumes.longhorn.io "+shellQuote(handle), &object)
	if err != nil || !found {
		return nil, err
	}
	body, err := json.Marshal(object)
	if err != nil {
		return nil, err
	}
	var volume struct {
		Spec struct {
			Encrypted        bool `json:"encrypted"`
			NumberOfReplicas int  `json:"numberOfReplicas"`
		} `json:"spec"`
		Status struct {
			ActualSize int64 `json:"actualSize"`
		} `json:"status"`
	}
	if err := json.Unmarshal(body, &volume); err != nil {
		return nil, fmt.Errorf("reading Longhorn volume %s: %w", handle, err)
	}
	var replicas struct {
		Items []struct {
			Spec struct {
				HealthyAt     string `json:"healthyAt"`
				FailedAt      string `json:"failedAt"`
				LastFailedAt  string `json:"lastFailedAt"`
				LastHealthyAt string `json:"lastHealthyAt"`
			} `json:"spec"`
		} `json:"items"`
	}
	if err := kubectlJSON(k.Server, "the copies of "+handle, "kubectl -n longhorn-system get replicas.longhorn.io -l "+shellQuote("longhornvolume="+handle)+" -o json", &replicas); err != nil {
		return nil, err
	}
	markers := make([]platform.CopyMarkers, 0, len(replicas.Items))
	for _, r := range replicas.Items {
		markers = append(markers, platform.CopyMarkers(r.Spec))
	}
	out := &MoveVolume{Encrypted: volume.Spec.Encrypted, Replicas: volume.Spec.NumberOfReplicas, ActualBytes: volume.Status.ActualSize}
	for _, healthy := range platform.HealthyCopies(platform.CopyVolumeOf(object), markers) {
		if healthy {
			out.HealthyReplicas++
		}
	}
	return out, nil
}

func (k KubectlMoveCluster) EncryptionBlockers() ([]string, error) {
	return VolumeEncryptionBlockers(k.Server)
}

func (k KubectlMoveCluster) EncryptionKey(class string) (string, error) {
	rec, err := ReadVolumeEncryptionRecord(k.Server)
	if err != nil {
		return "", err
	}
	switch {
	case rec == nil:
		return "", errors.New("volume encryption is off. Turn it on with 'kip cluster volume-encryption enable', save the key with 'kip cluster volume-encryption key export --to <file>', then run this command again")
	case !rec.WellFormed():
		return "", fmt.Errorf("ConfigMap %s/%s is not in the form kip writes, so kip cannot check the volume encryption key", NodeRecordsNamespace, VolumeEncryptionConfigMap)
	case rec.State != "on" || rec.ReplacingKey:
		return "", errors.New("turning on volume encryption has not finished. Run 'kip cluster volume-encryption enable' to finish it, then run this command again")
	case !rec.Exported:
		return "", errors.New("the volume encryption key was never exported, and without it this service's data cannot be recovered after the server is lost. Save it with 'kip cluster volume-encryption key export --to <file>', then run this command again")
	}
	if err := requireRecordedKey(k.Server, rec); err != nil {
		return "", err
	}
	var sc storagev1.StorageClass
	found, err := k.getJSON("the storage class "+class, "kubectl get storageclass "+shellQuote(class), &sc)
	if err != nil {
		return "", err
	}
	if !found {
		return "", fmt.Errorf("the storage class %s is missing. Run 'kip cluster volume-encryption enable' to restore it, then run this command again", class)
	}
	if drift := EncryptedClassDrift(sc.Parameters); sc.Provisioner != longhornDriver || len(drift) > 0 {
		return "", fmt.Errorf("the storage class %s does not encrypt new volumes as kip sets it up (%s). Run 'kip cluster volume-encryption enable' to restore it, then run this command again", class, strings.Join(append(drift, "provisioner "+sc.Provisioner), ", "))
	}
	return rec.Fingerprint, nil
}

// VolumeUsage reads the statistics the kubelet keeps for the volume of the
// service's running pod.
func (k KubectlMoveCluster) VolumeUsage(namespace, svc string) (int64, int64, bool) {
	pod, found, err := k.getPod("pod "+svc+"-0", namespace, svc+"-0")
	if err != nil || !found || pod.Spec.NodeName == "" || pod.Status.Phase != corev1.PodRunning {
		return 0, 0, false
	}
	var summary struct {
		Pods []struct {
			Volumes []struct {
				UsedBytes  *int64 `json:"usedBytes"`
				InodesUsed int64  `json:"inodesUsed"`
				PVCRef     struct {
					Namespace string `json:"namespace"`
					Name      string `json:"name"`
				} `json:"pvcRef"`
			} `json:"volume"`
		} `json:"pods"`
	}
	if err := kubectlJSON(k.Server, "the volume statistics of "+pod.Spec.NodeName, "kubectl get --raw "+shellQuote("/api/v1/nodes/"+pod.Spec.NodeName+"/proxy/stats/summary"), &summary); err != nil {
		return 0, 0, false
	}
	for _, p := range summary.Pods {
		for _, v := range p.Volumes {
			if v.PVCRef.Namespace == namespace && v.PVCRef.Name == ServiceDataClaim(svc) && v.UsedBytes != nil {
				return *v.UsedBytes, v.InodesUsed, true
			}
		}
	}
	return 0, 0, false
}

func (k KubectlMoveCluster) KeptCopies(serviceUID string) ([]string, error) {
	var pvs corev1.PersistentVolumeList
	if err := kubectlJSON(k.Server, "the kept volumes", "kubectl get pv -l "+platform.RetainedLocalCopyLabel+"=true -o json", &pvs); err != nil {
		return nil, err
	}
	var kept []string
	for _, pv := range pvs.Items {
		if pv.Annotations[retainedServiceUIDAnnotation] == serviceUID {
			kept = append(kept, pv.Name)
		}
	}
	return kept, nil
}

// AnnotateClaim names the claim's UID in the patch, which the API server
// rejects for any other claim.
func (k KubectlMoveCluster) AnnotateClaim(namespace, name, uid string, annotations map[string]*string) error {
	return k.mergePatch("claim "+name, fmt.Sprintf("-n %s patch pvc %s", shellQuote(namespace), shellQuote(name)), map[string]any{
		"metadata": map[string]any{"uid": uid, "annotations": annotations},
	})
}
