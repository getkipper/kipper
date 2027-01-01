package controllers

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
)

func TestEventScalerCountsRowsWhereThePollerReadsThem(t *testing.T) {
	yes := true
	for name, tc := range map[string]struct {
		service  string
		bindings []kipperv1.ServiceBinding
		want     map[string]interface{}
	}{
		"mysql without a binding": {service: "mysql",
			want: map[string]interface{}{"host": "db.shop", "port": "4711", "username": "app", "dbName": "service_default",
				"query": "SELECT COUNT(*) FROM (SELECT id FROM jobs) AS kipper_count", "queryValue": "1"}},
		"mysql with a bound database": {service: "mysql",
			bindings: []kipperv1.ServiceBinding{{Name: "before", Database: "wrong"}, {Name: "db", Database: "jobs"}, {Name: "after", Database: "wrong"}},
			want: map[string]interface{}{"host": "db.shop", "port": "4711", "username": "app", "dbName": "jobs",
				"query": "SELECT COUNT(*) FROM (SELECT id FROM jobs) AS kipper_count", "queryValue": "1"}},
		"postgres with a bound database": {service: "postgres",
			bindings: []kipperv1.ServiceBinding{{Name: "db", Database: "jobs"}},
			want: map[string]interface{}{"host": "db.shop", "port": "4711", "userName": "app", "dbName": "jobs", "sslmode": "prefer",
				"query": "SELECT COUNT(*) FROM (SELECT id FROM jobs) AS kipper_count", "targetQueryValue": "1"}},
		"postgres bound without a database": {service: "postgres",
			bindings: []kipperv1.ServiceBinding{{Name: "db"}},
			want: map[string]interface{}{"host": "db.shop", "port": "4711", "userName": "app", "dbName": "service_default", "sslmode": "prefer",
				"query": "SELECT COUNT(*) FROM (SELECT id FROM jobs) AS kipper_count", "targetQueryValue": "1"}},
	} {
		t.Run(name, func(t *testing.T) {
			trigger := kipperv1.FunctionTrigger{Type: tc.service, Config: map[string]string{"source": "db", "query": "SELECT id FROM jobs"}}
			fn := &kipperv1.Function{
				ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "shop", UID: types.UID("uid-worker")},
				Spec:       kipperv1.FunctionSpec{Triggers: []kipperv1.FunctionTrigger{trigger}, ServiceBindings: tc.bindings},
			}
			svc := &kipperv1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop", UID: types.UID("uid-db")},
				Spec:       kipperv1.ServiceSpec{Type: tc.service},
			}
			credentials := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "db-credentials", Namespace: "shop", OwnerReferences: []metav1.OwnerReference{
					{APIVersion: "kipper.run/v1alpha1", Kind: "Service", Name: "db", UID: svc.UID, Controller: &yes},
				}},
				Data: map[string][]byte{"HOST": []byte("db.shop"), "PORT": []byte("4711"), "NAME": []byte("service_default"),
					"USERNAME": []byte("app"), "PASSWORD": []byte("pw")},
			}
			c := crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(fn, svc, credentials).Build()
			r := &FunctionReconciler{Client: c, Scheme: testScheme()}

			require.NoError(t, r.reconcileEventScaledObject(context.Background(), fn, &trigger))

			var scaled unstructured.Unstructured
			scaled.SetGroupVersionKind(schema.GroupVersionKind{Group: "keda.sh", Version: "v1alpha1", Kind: "ScaledObject"})
			require.NoError(t, c.Get(context.Background(), types.NamespacedName{Name: "worker", Namespace: "shop"}, &scaled))
			triggers, _, err := unstructured.NestedSlice(scaled.Object, "spec", "triggers")
			require.NoError(t, err)
			require.Len(t, triggers, 1)
			assert.Equal(t, tc.want, triggers[0].(map[string]interface{})["metadata"])
		})
	}
}
