package cmd

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubefake "k8s.io/client-go/kubernetes/fake"

	"github.com/getkipper/kipper/controller/pkg/consistentdump"
	"github.com/getkipper/kipper/kip/internal/manifest"
)

func TestConsistentBackupsOnCreate(t *testing.T) {
	cases := []struct {
		svcType    string
		set, value bool
		want       bool
		wantErr    bool
	}{
		{"postgres", false, true, true, false},
		{"postgres", true, false, false, false},
		{"postgres", true, true, true, false},
		{"redis", false, true, false, false},
		{"mysql", false, true, true, false},
		{"mysql", true, false, false, false},
		{"mongodb", true, true, false, true},
		{"mongodb", true, false, false, false},
	}
	for _, c := range cases {
		got, err := consistentBackupsOnCreate(c.svcType, c.set, c.value)
		if c.wantErr {
			assert.Error(t, err, "%+v", c)
			continue
		}
		require.NoError(t, err, "%+v", c)
		assert.Equal(t, c.want, got, "%+v", c)
	}
}

func TestSetConsistentBackupsPatchesSupportedTypes(t *testing.T) {
	ctx := context.Background()
	for _, svcType := range []string{"postgres", "mysql"} {
		t.Run(svcType, func(t *testing.T) {
			dyn := serviceCRs(t, map[string]string{"db": "shop"})
			db, err := dyn.Resource(manifest.ServiceGVR).Namespace("shop").Get(ctx, "db", metav1.GetOptions{})
			require.NoError(t, err)
			require.NoError(t, unstructured.SetNestedField(db.Object, svcType, "spec", "type"))
			_, err = dyn.Resource(manifest.ServiceGVR).Namespace("shop").Update(ctx, db, metav1.UpdateOptions{})
			require.NoError(t, err)

			changed, err := setConsistentBackups(ctx, dyn, "shop", "db", true)
			require.NoError(t, err)
			assert.True(t, changed)
			changed, err = setConsistentBackups(ctx, dyn, "shop", "db", true)
			require.NoError(t, err)
			assert.False(t, changed, "kip must not announce a restart that does not happen")
		})
	}

	cache := serviceCRs(t, map[string]string{"cache": "shop"})
	_, err := setConsistentBackups(ctx, cache, "shop", "cache", true)
	assert.Error(t, err)
}

func TestTurningOnDumpsIsConfirmedOnTheDatabase(t *testing.T) {
	sts := &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: "db", Namespace: "shop"}}
	err := confirmDumpHook(context.Background(), kubefake.NewClientset(sts), "shop", "db", 10*time.Millisecond)
	require.ErrorContains(t, err, "kip upgrade", "an older console-api stores the setting and ignores it")

	err = confirmDumpHook(context.Background(), kubefake.NewClientset(), "shop", "db", 10*time.Millisecond)
	require.ErrorContains(t, err, "could not read the StatefulSet")

	sts.Spec.Template.Annotations = map[string]string{consistentdump.HookAnnotation: "dump"}
	require.NoError(t, confirmDumpHook(context.Background(), kubefake.NewClientset(sts), "shop", "db", time.Second))
}
