package handlers

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/console-api/middleware"
)

// TestTheResourceLogKeepsNodeEntriesFromProjectMembers protects workload names
// from other projects that can appear in node memory pressure reports.
func TestTheResourceLogKeepsNodeEntriesFromProjectMembers(t *testing.T) {
	kubeSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	useSystemProject(t, projectNS("system", "system"), kubeSystem)
	workload := ResourceLogEntry{Namespace: "system", App: "cluster", Action: "memory increased"}
	data, err := json.Marshal([]ResourceLogEntry{{Namespace: "system", App: "cluster", Action: "node memory pressure"}, workload})
	require.NoError(t, err)
	h := &Mode{Client: fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: resourceLogConfigMap, Namespace: modeConfigMapNamespace},
		Data:       map[string]string{"entries": string(data)},
	})}
	for email, want := range map[string]int{"dev@example.com": 1, "root@example.com": 2} {
		w := httptest.NewRecorder()
		h.GetResourceLog(w, reqAs(email, ""))
		var got resourceLogResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &got))
		assert.Len(t, got.Entries, want, email)
		assert.Contains(t, got.Entries, workload)
	}
}

// useSystemProject makes dev@example.com a member of the system project and
// root@example.com a cluster admin.
func useSystemProject(t *testing.T, namespaces ...*corev1.Namespace) {
	t.Helper()
	objects := make([]runtime.Object, 0, len(namespaces))
	for _, ns := range namespaces {
		objects = append(objects, ns)
	}
	roles := middleware.NewRoleStore(fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: "kipper-users", Namespace: "kipper-system"},
		Data:       map[string]string{"users": `{"root@example.com":"admin","dev@example.com":"member"}`},
	}))
	restore := projectResolver
	SetProjectResolver(middleware.NewProjectAccessResolver(fake.NewClientset(objects...), roles,
		stubMemberSource{"system": {"dev@example.com": "owner"}}, handlerOwners(t, namespaces...)))
	t.Cleanup(func() { projectResolver = restore })
}

func TestNodeAlertsReachOnlyClusterAdmins(t *testing.T) {
	workload := Alert{Namespace: "system", App: "cluster", Action: "rollout stuck"}
	stored := []Alert{
		{Namespace: NodeAlertNamespace, App: "cluster", Action: "node NotReady"},
		{Namespace: "system", App: "cluster", Action: "node NotReady"},
		{Namespace: "system", App: "cluster", Action: "node NotReady resolved"},
		{Namespace: "system", App: "cluster", Action: "node memory pressure"},
		workload,
	}
	data, err := json.Marshal(stored)
	require.NoError(t, err)
	h := &Alerts{Client: fake.NewClientset(&corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: alertsConfigMapName, Namespace: alertsNamespace},
		Data:       map[string]string{"alerts": string(data)},
	})}
	seenBy := func(email string) (alerts []Alert, unread int) {
		w := httptest.NewRecorder()
		h.List(w, reqAs(email, ""))
		var list alertsListResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &list))
		w = httptest.NewRecorder()
		h.UnreadCount(w, reqAs(email, ""))
		var count unreadCountResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &count))
		return list.Alerts, count.Count
	}

	kubeSystem := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "kube-system"}}
	for name, namespace := range map[string]*corev1.Namespace{
		"the project owns a namespace named system": projectNS("system", "system"),
		"the project has only suffixed namespaces":  projectNS("system-prod", "system"),
	} {
		t.Run(name, func(t *testing.T) {
			useSystemProject(t, namespace, kubeSystem)
			alerts, unread := seenBy("dev@example.com")
			assert.Equal(t, []Alert{workload}, alerts, "a member sees the project's own alert")
			assert.Equal(t, 1, unread)
			alerts, unread = seenBy("root@example.com")
			assert.Len(t, alerts, len(stored))
			assert.Equal(t, len(stored), unread)
		})
	}
}
