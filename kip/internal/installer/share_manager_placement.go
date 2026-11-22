package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
)

// shareManagerPodsTemplate prints one tab-separated line per pod: name, UID,
// node, "deleting" for a terminating pod, phase, and "encrypted" for each
// ENCRYPTED=True entry in the pod's containers. It prints only the fields the
// placement checks use.
const shareManagerPodsTemplate = `{{range .items}}` +
	`{{.metadata.name}}{{"\t"}}{{with .metadata.uid}}{{.}}{{end}}{{"\t"}}{{with .spec.nodeName}}{{.}}{{end}}{{"\t"}}` +
	`{{if .metadata.deletionTimestamp}}deleting{{end}}{{"\t"}}{{with .status}}{{with .phase}}{{.}}{{end}}{{end}}{{"\t"}}` +
	`{{range .spec.containers}}{{range .env}}{{if eq .name "ENCRYPTED"}}{{with .value}}{{if eq . "True"}}encrypted{{end}}{{end}}{{end}}{{end}}{{end}}` +
	`{{"\n"}}{{end}}`

const shareManagerPodsQuery = "kubectl -n longhorn-system get pods -l longhorn.io/component=share-manager --request-timeout=30s -o go-template='" + shareManagerPodsTemplate + "'"

const (
	shareManagerVolumeClassQuery = `kubectl get pv --request-timeout=30s -o jsonpath='{range .items[*]}{.spec.csi.driver}{"\t"}{.spec.csi.volumeHandle}{"\t"}{.spec.storageClassName}{"\n"}{end}'`
	shareManagerClassQuery       = `kubectl get storageclasses --request-timeout=30s -o jsonpath='{range .items[*]}{.metadata.name}{"\t"}{.parameters.shareManagerNodeSelector}{"\n"}{end}'`
)

// ServerShareManagerSelector is the shareManagerNodeSelector value that makes
// Longhorn start a class's share managers on server nodes.
const ServerShareManagerSelector = "node-role.kubernetes.io/control-plane:true"

const longhornDriver = "driver.longhorn.io"

// OffServerShareManager is an encrypted Longhorn share-manager pod scheduled
// on a node that is not a server. Class is the storage class of its volume,
// and Pinned reports that the class selects server nodes for share managers.
type OffServerShareManager struct {
	Pod, Node, Volume, Class string
	Pinned                   bool
}

// String describes the pod and, when its class selects server nodes, how to
// move it back to a server.
func (s OffServerShareManager) String() string {
	head := fmt.Sprintf("Encrypted share manager %s runs on node %s, which is not a server.", s.Pod, s.Node)
	switch {
	case s.Pinned:
		return fmt.Sprintf("%s Run 'kip cluster volume-encryption enable', which moves it to a server. Apps that mount volume %s pause while it moves", head, s.Volume)
	case s.Class == "":
		return fmt.Sprintf("%s Its volume %s has no storage class that selects server nodes for share managers, so the share-manager pin refuses a new share manager for it. Keep the apps that mount volume %s running", head, s.Volume, s.Volume)
	default:
		return fmt.Sprintf("%s Its storage class %s does not set shareManagerNodeSelector to %s, so the share-manager pin refuses a new share manager for it. Keep the apps that mount volume %s running until the class sets it, then run 'kip cluster volume-encryption enable' to move it", head, s.Class, ServerShareManagerSelector, s.Volume)
	}
}

// ShareManagerClasses maps each Longhorn volume to the storage class of its
// persistent volume and names the classes whose share managers Longhorn starts
// on server nodes.
type ShareManagerClasses struct {
	Volume map[string]string
	Pinned map[string]bool
}

// NewShareManagerClasses initializes writable volume and pinned-class maps.
func NewShareManagerClasses() ShareManagerClasses {
	return ShareManagerClasses{Volume: map[string]string{}, Pinned: map[string]bool{}}
}

// AddVolume records the class of a persistent volume whose CSI source names a
// Longhorn volume. Other drivers and empty handles are ignored. A volume named by two
// persistent volumes of different classes gets no class, so it never counts
// as pinned. The Volume map must be initialized before calling AddVolume.
func (c ShareManagerClasses) AddVolume(driver, handle, class string) {
	if driver != longhornDriver || handle == "" {
		return
	}
	if prev, seen := c.Volume[handle]; seen && prev != class {
		class = ""
	}
	c.Volume[handle] = class
}

// ParseShareManagerClasses reads tab-separated "driver handle class" lines
// for persistent volumes and "class selector" lines for storage classes.
// It skips volume rows without exactly three fields and pins classes only when
// their trimmed selector matches ServerShareManagerSelector.
func ParseShareManagerClasses(volumes, classes string) ShareManagerClasses {
	c := NewShareManagerClasses()
	for _, line := range strings.Split(volumes, "\n") {
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) == 3 {
			c.AddVolume(strings.TrimSpace(f[0]), strings.TrimSpace(f[1]), strings.TrimSpace(f[2]))
		}
	}
	for _, f := range encryptionRows(classes) {
		if f[1] == ServerShareManagerSelector {
			c.Pinned[f[0]] = true
		}
	}
	return c
}

// OffServerShareManagers returns encrypted pods scheduled on nodes outside
// servers, sorted by pod name, or nil if none qualify. The caller must supply
// only Longhorn share-manager pods because labels are not checked. A pod is
// encrypted when a container's ENCRYPTED variable is the literal "True", which
// is what the pin policy matches. Unscheduled and terminating pods are skipped.
func OffServerShareManagers(pods []corev1.Pod, servers []string, classes ShareManagerClasses) []OffServerShareManager {
	var off []OffServerShareManager
	for _, p := range pods {
		if p.Spec.NodeName == "" || p.DeletionTimestamp != nil || !encryptedShareManager(p.Spec) || slices.Contains(servers, p.Spec.NodeName) {
			continue
		}
		volume := strings.TrimPrefix(p.Name, "share-manager-")
		class := classes.Volume[volume]
		off = append(off, OffServerShareManager{Pod: p.Name, Node: p.Spec.NodeName, Volume: volume, Class: class, Pinned: class != "" && classes.Pinned[class]})
	}
	slices.SortFunc(off, func(a, b OffServerShareManager) int { return strings.Compare(a.Pod, b.Pod) })
	return off
}

func encryptedShareManager(spec corev1.PodSpec) bool {
	for _, c := range spec.Containers {
		for _, e := range c.Env {
			if e.Name == "ENCRYPTED" && e.Value == "True" {
				return true
			}
		}
	}
	return false
}

// ReadOffServerShareManagers reads Longhorn share-manager pods, server nodes,
// persistent volumes and storage classes. It returns encrypted share managers
// scheduled outside the servers, sorted by pod name, or nil if none qualify.
// Unscheduled and terminating pods are skipped. Read and decoding failures
// return an error.
func ReadOffServerShareManagers(client CommandRunner) ([]OffServerShareManager, error) {
	off, _, _, err := shareManagerPlacement(client)
	return off, err
}

// shareManagerPlacement returns OffServerShareManagers together with the pods
// and server nodes it was computed from.
func shareManagerPlacement(client CommandRunner) ([]OffServerShareManager, []corev1.Pod, []string, error) {
	pods, err := shareManagerPods(client)
	if err != nil {
		return nil, nil, nil, err
	}
	servers, err := ServerNodeNames(client)
	if err != nil {
		return nil, nil, nil, err
	}
	volumes, err := client.Run(shareManagerVolumeClassQuery)
	if err != nil {
		return nil, nil, nil, failedRead("reading the persistent volumes' storage classes", volumes, err)
	}
	classes, err := client.Run(shareManagerClassQuery)
	if err != nil {
		return nil, nil, nil, failedRead("reading the storage classes", classes, err)
	}
	return OffServerShareManagers(pods, servers, ParseShareManagerClasses(volumes, classes)), pods, servers, nil
}

// shareManagerPods queries Longhorn share-manager pods for the fields kip uses
// to check placement and track replacements.
func shareManagerPods(client CommandRunner) ([]corev1.Pod, error) {
	out, err := client.Run(shareManagerPodsQuery)
	if err != nil {
		return nil, failedRead("listing the Longhorn share-manager pods", out, err)
	}
	return parseShareManagerPods(out)
}

// parseShareManagerPods reconstructs partial pods from shareManagerPodsTemplate
// output. It restores ENCRYPTED=True for encryptedShareManager to recognize and
// marks terminating pods with a placeholder deletion timestamp. It skips blank
// lines and lines starting with "Warning:". Any other line must have exactly
// six fields. Errors omit the malformed line to keep command output private.
func parseShareManagerPods(out string) ([]corev1.Pod, error) {
	var pods []corev1.Pod
	for _, line := range strings.Split(out, "\n") {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(line, "Warning:") {
			continue
		}
		f := strings.Split(strings.TrimRight(line, "\r"), "\t")
		if len(f) != 6 {
			return nil, errors.New("reading the Longhorn share-manager pods: kubectl returned an unrecognized output line")
		}
		p := corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: f[0], Namespace: "longhorn-system", UID: types.UID(f[1])},
			Spec:       corev1.PodSpec{NodeName: f[2]},
			Status:     corev1.PodStatus{Phase: corev1.PodPhase(f[4])},
		}
		if f[3] != "" {
			p.DeletionTimestamp = &metav1.Time{}
		}
		if f[5] != "" {
			p.Spec.Containers = []corev1.Container{{Env: []corev1.EnvVar{{Name: "ENCRYPTED", Value: "True"}}}}
		}
		pods = append(pods, p)
	}
	return pods, nil
}

// MovedShareManager describes an encrypted share manager whose restart kip
// requested to move it to a server. To names the server where kip observed a
// running replacement. It is empty if polling timed out, including read failures.
type MovedShareManager struct {
	Pod, Volume, From, To string
}

var shareManagerMoveWait = joinTimeouts{ready: 90 * time.Second, interval: 2 * time.Second}

// moveShareManagers restarts encrypted share managers outside the servers when
// their classes select server nodes. It processes them one at a time, waiting
// for a running replacement on a server. Deletes require the observed pod UID
// to preserve concurrent replacements. It returns the requested moves and the
// pods left running because their classes lack the server selector.
// Initial read failures and delete failures stop the run with an error.
// Polling timeouts, including read failures, leave the move's To field empty.
func moveShareManagers(client CommandRunner) ([]MovedShareManager, []OffServerShareManager, error) {
	off, pods, servers, err := shareManagerPlacement(client)
	if err != nil {
		return nil, nil, err
	}
	var moved []MovedShareManager
	var left []OffServerShareManager
	for _, sm := range off {
		if !sm.Pinned {
			left = append(left, sm)
			continue
		}
		m, err := moveShareManager(client, sm, podUID(pods, sm.Pod), servers)
		if err != nil {
			return nil, nil, err
		}
		moved = append(moved, m)
	}
	return moved, left, nil
}

func moveShareManager(client CommandRunner, sm OffServerShareManager, uid string, servers []string) (MovedShareManager, error) {
	if errs := validation.IsDNS1123Subdomain(sm.Pod); len(errs) > 0 {
		return MovedShareManager{}, fmt.Errorf("%q is not a valid pod name, so kip does not pass it to kubectl", sm.Pod)
	}
	if err := deleteShareManagerPod(client, sm.Pod, uid); err != nil {
		return MovedShareManager{}, fmt.Errorf("restarting share manager %s on %s so that it starts on a server failed: %w", sm.Pod, sm.Node, err)
	}
	m := MovedShareManager{Pod: sm.Pod, Volume: sm.Volume, From: sm.Node}
	_ = pollUntil(shareManagerMoveWait.ready, shareManagerMoveWait.interval, func() (bool, error) {
		pods, err := shareManagerPods(client)
		if err != nil {
			return false, err
		}
		for _, p := range pods {
			if p.Name == sm.Pod && string(p.UID) != uid && p.DeletionTimestamp == nil &&
				p.Status.Phase == corev1.PodRunning && slices.Contains(servers, p.Spec.NodeName) {
				m.To = p.Spec.NodeName
				return true, nil
			}
		}
		return false, nil
	})
	return m, nil
}

// deleteShareManagerPod deletes the named Longhorn pod with its normal grace
// period only if its UID matches uid. NotFound and Conflict responses count as
// success because the observed pod is already gone or has been replaced.
func deleteShareManagerPod(client CommandRunner, name, uid string) error {
	if uid == "" {
		return errors.New("its UID is unknown")
	}
	body, err := json.Marshal(map[string]any{"kind": "DeleteOptions", "apiVersion": "v1", "preconditions": map[string]string{"uid": uid}})
	if err != nil {
		return err
	}
	out, err := client.RunStdin(fmt.Sprintf("kubectl delete --raw /api/v1/namespaces/longhorn-system/pods/%s -f - --request-timeout=30s >/dev/null", name), bytes.NewReader(body))
	if err == nil || strings.Contains(out, "(NotFound)") || strings.Contains(out, "(Conflict)") {
		return nil
	}
	return errors.New(kubectlWriteFailure(out, err))
}

func podUID(pods []corev1.Pod, name string) string {
	for _, p := range pods {
		if p.Name == name {
			return string(p.UID)
		}
	}
	return ""
}
