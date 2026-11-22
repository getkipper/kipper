package installer

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"text/template"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func shareManagerPod(volume, node, encrypted string) corev1.Pod {
	env := []corev1.EnvVar{{Name: "SHARE_MANAGER", Value: "x"}}
	if encrypted != "" {
		env = append(env, corev1.EnvVar{Name: "ENCRYPTED", Value: encrypted})
	}
	return corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "share-manager-" + volume, Namespace: "longhorn-system"},
		Spec:       corev1.PodSpec{NodeName: node, Containers: []corev1.Container{{Name: "share-manager", Env: env}}},
	}
}

func TestOffServerShareManagersListsEncryptedOnesOutsideTheServers(t *testing.T) {
	pending := shareManagerPod("pvc-pending", "", "True")
	leaving := shareManagerPod("pvc-leaving", "worker-2", "True")
	now := metav1.Now()
	leaving.DeletionTimestamp = &now
	pods := []corev1.Pod{
		shareManagerPod("pvc-b", "worker-1", "True"),
		shareManagerPod("pvc-a", "worker-2", "True"),
		shareManagerPod("pvc-home", "server-1", "True"),
		shareManagerPod("pvc-plain", "worker-1", "False"),
		shareManagerPod("pvc-unset", "worker-1", ""),
		pending,
		leaving,
	}
	got := OffServerShareManagers(pods, []string{"server-1"}, ShareManagerClasses{
		Volume: map[string]string{"pvc-a": "longhorn-replicated", "pvc-b": "custom"},
		Pinned: map[string]bool{"longhorn-replicated": true},
	})
	assert.Equal(t, []OffServerShareManager{
		{Pod: "share-manager-pvc-a", Node: "worker-2", Volume: "pvc-a", Class: "longhorn-replicated", Pinned: true},
		{Pod: "share-manager-pvc-b", Node: "worker-1", Volume: "pvc-b", Class: "custom"},
	}, got)
}

func TestOffServerShareManagersReadsThePodsAndServers(t *testing.T) {
	h := &drainHost{replies: map[string]string{
		"get pods -l longhorn.io/component=share-manager": renderShareManagerPods(`{"items":[{"metadata":{"name":"share-manager-pvc-a"},"spec":{"nodeName":"worker-1","containers":[{"name":"s","env":[{"name":"ENCRYPTED","value":"True"}]}]}}]}`),
		"get nodes -l " + ServerNodeLabel:                 "node/server-1\n",
		"get pv ":                                         "driver.longhorn.io\tpvc-a\tlonghorn-replicated\n",
		"get storageclasses ":                             "longhorn-replicated\tnode-role.kubernetes.io/control-plane:true\ncustom\t\n",
	}}
	got, err := ReadOffServerShareManagers(h)
	require.NoError(t, err)
	assert.Equal(t, []OffServerShareManager{{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a", Class: "longhorn-replicated", Pinned: true}}, got)
}

func TestShareManagerClassesComeFromTheVolumesAndClasses(t *testing.T) {
	volumes := "driver.longhorn.io\tpvc-a\tlonghorn-replicated\n" +
		"driver.longhorn.io\tpvc-b\tcustom\n" +
		"driver.longhorn.io\tpvc-c\t\n" +
		"driver.longhorn.io\trestored-vol\tlonghorn-replicated\n" +
		"driver.longhorn.io\ttwice\tlonghorn-replicated\n" +
		"driver.longhorn.io\ttwice\tcustom\n" +
		"other.csi.example\tpvc-x\tlonghorn-replicated\n" +
		"\t\tlonghorn-replicated\n"
	c := ParseShareManagerClasses(volumes, "longhorn-replicated\tnode-role.kubernetes.io/control-plane:true\ncustom\tnode-role.kubernetes.io/worker:true\n")
	assert.Equal(t, map[string]string{"pvc-a": "longhorn-replicated", "pvc-b": "custom", "pvc-c": "", "restored-vol": "longhorn-replicated", "twice": ""}, c.Volume,
		"volumes are keyed by the Longhorn volume the CSI handle names, other drivers are ignored, and an ambiguous volume has no class")
	assert.Equal(t, map[string]bool{"longhorn-replicated": true}, c.Pinned)
}

func TestOffServerShareManagersReportsAFailedRead(t *testing.T) {
	h := &drainHost{failures: map[string]string{"get pods -l longhorn.io/component=share-manager": "the server is unavailable"}}
	_, err := ReadOffServerShareManagers(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "listing the Longhorn share-manager pods")
}

func TestAnOffServerShareManagerNamesTheRemedy(t *testing.T) {
	s := OffServerShareManager{Pod: "share-manager-pvc-a", Node: "worker-1", Volume: "pvc-a", Class: "longhorn-replicated", Pinned: true}.String()
	assert.Contains(t, s, "Encrypted share manager share-manager-pvc-a runs on node worker-1, which is not a server")
	assert.Contains(t, s, "Run 'kip cluster volume-encryption enable', which moves it to a server. Apps that mount volume pvc-a pause while it moves")
	assert.NotContains(t, s, "kip app stop")
}

func TestAnOffServerShareManagerOfAnUnpinnedClassIsNotSentToARestart(t *testing.T) {
	s := OffServerShareManager{Pod: "share-manager-pvc-b", Node: "worker-1", Volume: "pvc-b", Class: "custom"}.String()
	assert.Contains(t, s, "Encrypted share manager share-manager-pvc-b runs on node worker-1, which is not a server")
	assert.Contains(t, s, "storage class custom does not set shareManagerNodeSelector to node-role.kubernetes.io/control-plane:true")
	assert.Contains(t, s, "Keep the apps that mount volume pvc-b running until the class sets it, then run 'kip cluster volume-encryption enable' to move it")
	assert.NotContains(t, s, "kip app stop")

	s = OffServerShareManager{Pod: "share-manager-pvc-c", Node: "worker-1", Volume: "pvc-c"}.String()
	assert.Contains(t, s, "volume pvc-c has no storage class")
	assert.NotContains(t, s, "kip app stop")
}

// moveHost answers the reads of a share-manager move. Each pod list read takes
// the next entry of pods and repeats the last one once they run out.
type moveHost struct {
	pods        []string
	deleteFails string
	deleted     []string
	bodies      []string
}

func (h *moveHost) Run(cmd string) (string, error) {
	switch {
	case strings.Contains(cmd, "get pods -l longhorn.io/component=share-manager"):
		out := h.pods[0]
		if len(h.pods) > 1 {
			h.pods = h.pods[1:]
		}
		return out, nil
	case strings.Contains(cmd, "get nodes -l "+ServerNodeLabel):
		return "node/server-1\n", nil
	case strings.Contains(cmd, "get pv "):
		return "driver.longhorn.io\tpvc-a\tlonghorn-replicated\ndriver.longhorn.io\tpvc-b\tcustom\n", nil
	case strings.Contains(cmd, "get storageclasses "):
		return "longhorn-replicated\tnode-role.kubernetes.io/control-plane:true\ncustom\t\n", nil
	}
	return "", errors.New("unexpected command: " + cmd)
}

func (h *moveHost) RunStdin(cmd string, stdin io.Reader) (string, error) {
	if !strings.Contains(cmd, "delete --raw") {
		return h.Run(cmd)
	}
	body, _ := io.ReadAll(stdin)
	h.deleted = append(h.deleted, cmd)
	h.bodies = append(h.bodies, string(body))
	if h.deleteFails != "" {
		return h.deleteFails, errors.New("exit status 1")
	}
	return "", nil
}

type podState struct{ volume, uid, node, phase string }

func podList(pods ...podState) string {
	items := make([]any, 0, len(pods))
	for _, p := range pods {
		items = append(items, map[string]any{
			"metadata": map[string]any{"name": "share-manager-" + p.volume, "uid": p.uid},
			"spec": map[string]any{"nodeName": p.node, "containers": []any{map[string]any{"name": "share-manager",
				"env": []any{map[string]any{"name": "ENCRYPTED", "value": "True"}}}}},
			"status": map[string]any{"phase": p.phase},
		})
	}
	b, _ := json.Marshal(map[string]any{"items": items})
	return renderShareManagerPods(string(b))
}

func quickMoveWait(t *testing.T) {
	saved := shareManagerMoveWait
	shareManagerMoveWait = joinTimeouts{ready: 50 * time.Millisecond, interval: time.Millisecond}
	t.Cleanup(func() { shareManagerMoveWait = saved })
}

func TestMoveShareManagersRestartsThePinnedOnesAndWaitsForAServer(t *testing.T) {
	quickMoveWait(t)
	unpinned := podState{"pvc-b", "uid-b", "worker-1", "Running"}
	h := &moveHost{pods: []string{
		podList(podState{"pvc-a", "uid-1", "worker-1", "Running"}, unpinned),
		podList(podState{"pvc-a", "uid-1", "worker-1", "Running"}, unpinned),
		podList(podState{"pvc-a", "uid-2", "server-1", "Pending"}, unpinned),
		podList(podState{"pvc-a", "uid-2", "server-1", "Running"}, unpinned),
	}}
	moved, left, err := moveShareManagers(h)
	require.NoError(t, err)
	assert.Equal(t, []MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1", To: "server-1"}}, moved)
	assert.Equal(t, []OffServerShareManager{{Pod: "share-manager-pvc-b", Node: "worker-1", Volume: "pvc-b", Class: "custom"}}, left,
		"a class without the server selector cannot place it on a server, so kip leaves it running")
	require.Len(t, h.deleted, 1)
	assert.Contains(t, h.deleted[0], "kubectl delete --raw /api/v1/namespaces/longhorn-system/pods/share-manager-pvc-a -f -")
	assert.JSONEq(t, `{"kind":"DeleteOptions","apiVersion":"v1","preconditions":{"uid":"uid-1"}}`, h.bodies[0],
		"the delete only matches the pod kip read, with its normal grace period")
}

func TestMoveShareManagersLeavesAPodThatWasReplacedBeforeTheDelete(t *testing.T) {
	quickMoveWait(t)
	for _, reply := range []string{
		"Error from server (Conflict): Operation cannot be fulfilled on Pod \"share-manager-pvc-a\": Precondition failed: UID in precondition: uid-1, UID in object meta: uid-2",
		"Error from server (NotFound): pods \"share-manager-pvc-a\" not found",
	} {
		h := &moveHost{deleteFails: reply, pods: []string{
			podList(podState{"pvc-a", "uid-1", "worker-1", "Running"}),
			podList(podState{"pvc-a", "uid-2", "server-1", "Running"}),
		}}
		moved, _, err := moveShareManagers(h)
		require.NoError(t, err, reply)
		assert.Equal(t, []MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1", To: "server-1"}}, moved, reply)
	}
}

func TestMoveShareManagersReportsOneThatDidNotReachAServer(t *testing.T) {
	quickMoveWait(t)
	h := &moveHost{pods: []string{
		podList(podState{"pvc-a", "uid-1", "worker-1", "Running"}),
		podList(podState{"pvc-a", "uid-2", "worker-1", "Running"}),
	}}
	moved, left, err := moveShareManagers(h)
	require.NoError(t, err)
	assert.Equal(t, []MovedShareManager{{Pod: "share-manager-pvc-a", Volume: "pvc-a", From: "worker-1"}}, moved,
		"a new pod on a worker is not a move")
	assert.Empty(t, left)
}

func TestMoveShareManagersDeletesNothingWithoutAPinnedOne(t *testing.T) {
	h := &moveHost{pods: []string{podList(podState{"pvc-b", "uid-b", "worker-1", "Running"}, podState{"pvc-c", "uid-c", "server-1", "Running"})}}
	moved, left, err := moveShareManagers(h)
	require.NoError(t, err)
	assert.Empty(t, moved)
	assert.Len(t, left, 1)
	assert.Empty(t, h.deleted)
}

func TestMoveShareManagersStopsWhenADeleteFails(t *testing.T) {
	h := &moveHost{deleteFails: "Error from server (InternalError): etcd timeout", pods: []string{podList(podState{"pvc-a", "uid-1", "worker-1", "Running"})}}
	_, _, err := moveShareManagers(h)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "restarting share manager share-manager-pvc-a on worker-1 so that it starts on a server failed: Error from server (InternalError): etcd timeout")
}

func TestMoveShareManagersRefusesANameItCannotPassToTheShell(t *testing.T) {
	h := &moveHost{pods: []string{podList(podState{"pvc-a;reboot", "uid-1", "worker-1", "Running"})}}
	_, _, err := moveShareManagers(&classedMoveHost{h, "pvc-a;reboot"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is not a valid pod name")
	assert.Empty(t, h.deleted)
}

// classedMoveHost reports volume as a volume of the pinned class.
type classedMoveHost struct {
	*moveHost
	volume string
}

func (h *classedMoveHost) Run(cmd string) (string, error) {
	if strings.Contains(cmd, "get pv ") {
		return "driver.longhorn.io\t" + h.volume + "\tlonghorn-replicated\n", nil
	}
	return h.moveHost.Run(cmd)
}

func (h *classedMoveHost) RunStdin(cmd string, r io.Reader) (string, error) { return h.Run(cmd) }

// renderShareManagerPods decodes a JSON pod list and applies the query's Go
// template with missing keys allowed, so fixtures use the query's output format.
func renderShareManagerPods(list string) string {
	var obj map[string]any
	if err := json.Unmarshal([]byte(list), &obj); err != nil {
		panic(err)
	}
	tmpl := template.Must(template.New("output").Parse(shareManagerPodsTemplate))
	var out bytes.Buffer
	if err := tmpl.Execute(&out, obj); err != nil {
		panic(err)
	}
	return out.String()
}

func TestShareManagerPodsQueryPrintsOnlyItsSixFields(t *testing.T) {
	const envValue = "unrelated-setting-value"
	list := `{"items":[
		{"metadata":{"name":"share-manager-pvc-a","uid":"uid-a","deletionTimestamp":"2026-11-22T10:00:00Z"},
		 "spec":{"nodeName":"worker-1","containers":[{"name":"share-manager","env":[
			{"name":"EXAMPLE_SETTING","value":"` + envValue + `"},
			{"name":"ENCRYPTED","value":"True"},
			{"name":"POD_IP","valueFrom":{"fieldRef":{"fieldPath":"status.podIP"}}}]}]},
		 "status":{"phase":"Running"}},
		{"metadata":{"name":"share-manager-pvc-b","uid":"uid-b"},
		 "spec":{"containers":[{"name":"share-manager","env":[{"name":"ENCRYPTED","value":"False"},{"name":"EXAMPLE_SETTING","value":""}]}]},
		 "status":{"phase":"Pending"}},
		{"metadata":{"name":"share-manager-pvc-c"},"spec":{"containers":[{"name":"share-manager"}]}}]}`

	out := renderShareManagerPods(list)

	assert.NotContains(t, out, envValue)
	assert.NotContains(t, out, "<no value>")
	pods, err := parseShareManagerPods(out)
	require.NoError(t, err)
	require.Len(t, pods, 3)
	assert.Equal(t, "share-manager-pvc-a", pods[0].Name)
	assert.Equal(t, "uid-a", string(pods[0].UID))
	assert.Equal(t, "worker-1", pods[0].Spec.NodeName)
	assert.NotNil(t, pods[0].DeletionTimestamp)
	assert.Equal(t, corev1.PodRunning, pods[0].Status.Phase)
	assert.True(t, encryptedShareManager(pods[0].Spec))
	assert.Equal(t, "", pods[1].Spec.NodeName)
	assert.Nil(t, pods[1].DeletionTimestamp)
	assert.False(t, encryptedShareManager(pods[1].Spec))
	assert.False(t, encryptedShareManager(pods[2].Spec))
}

func TestShareManagerPodsRefusesOutputItDoesNotRecognize(t *testing.T) {
	_, err := parseShareManagerPods("share-manager-pvc-a\tuid-a\n")
	require.Error(t, err)
}

func TestParseShareManagerPodsSkipsKubectlWarnings(t *testing.T) {
	out := "Warning: some deprecation notice\nshare-manager-pvc-a\tuid-a\tserver-1\t\tRunning\tencrypted\n"
	pods, err := parseShareManagerPods(out)
	require.NoError(t, err)
	require.Len(t, pods, 1)
	assert.Equal(t, "server-1", pods[0].Spec.NodeName)

	_, err = parseShareManagerPods("share-manager-pvc-a\tonly-two\n")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "only-two", "an unrecognized line stays out of the error")
}
