package ai

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func dynamicWithStorageMode(t *testing.T, mode string) *dynamicfake.FakeDynamicClient {
	t.Helper()
	dyn := newDynamicFake(t)
	pc := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "kipper.run/v1alpha1",
		"kind":       "PlatformConfig",
		"metadata":   map[string]any{"name": "platform"},
		"spec":       map[string]any{"storage": mode},
	}}
	_, err := dyn.Resource(platformConfigGVR).Create(context.Background(), pc, metav1.CreateOptions{})
	require.NoError(t, err)
	return dyn
}

func storageClassObject(name string) *storagev1.StorageClass {
	return &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: name}}
}

func claimWithClass(name, class string) *corev1.PersistentVolumeClaim {
	return &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: Namespace},
		Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: &class},
	}
}

func helmChartValues(t *testing.T, manifest, name string) map[string]any {
	t.Helper()
	for _, doc := range SplitYAMLDocuments(manifest) {
		parsed := parseDoc(t, doc)
		meta, _ := parsed["metadata"].(map[string]any)
		if parsed["kind"] != "HelmChart" || meta["name"] != name {
			continue
		}
		var values map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(parsed["spec"].(map[string]any)["valuesContent"].(string)), &values))
		return values
	}
	t.Fatalf("no HelmChart %s in manifest", name)
	return nil
}

func nested(values map[string]any, path ...string) any {
	var cur any = values
	for _, p := range path {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil
		}
		cur = m[p]
	}
	return cur
}

func TestDataManifestsRenderTheStorageClassOnlyWhenSet(t *testing.T) {
	q := qdrantTestConfig()
	assert.Nil(t, nested(helmChartValues(t, QdrantManifest(q), "qdrant"), "persistence", "storageClassName"))
	q.StorageClass = "longhorn-single"
	assert.Equal(t, "longhorn-single", nested(helmChartValues(t, QdrantManifest(q), "qdrant"), "persistence", "storageClassName"))

	a := anythingLLMTestConfig()
	assert.Nil(t, nested(helmChartValues(t, AnythingLLMManifest(a), "anythingllm"), "persistentVolume", "storageClass"))
	a.StorageClass = "longhorn-single"
	values := helmChartValues(t, AnythingLLMManifest(a), "anythingllm")
	assert.Equal(t, "longhorn-single", nested(values, "persistentVolume", "storageClass"))
	assert.Equal(t, "10Gi", nested(values, "persistentVolume", "size"), "the class line must not displace the size")

	l := LibreChatConfig{Host: "chat.example.com", Model: "m"}
	values = helmChartValues(t, LibreChatManifest(l), "librechat")
	assert.Nil(t, nested(values, "mongodb", "persistence", "storageClass"))
	assert.Nil(t, nested(values, "meilisearch", "persistence", "storageClass"))
	l.MongoDBClass, l.MeilisearchClass = "longhorn-single", "longhorn-single"
	values = helmChartValues(t, LibreChatManifest(l), "librechat")
	assert.Equal(t, "longhorn-single", nested(values, "mongodb", "persistence", "storageClass"))
	assert.Equal(t, "longhorn-single", nested(values, "meilisearch", "persistence", "storageClass"))
	assert.Equal(t, "keep", nested(values, "mongodb", "persistence", "resourcePolicy"), "the class line must not displace keep")
	assert.Equal(t, map[string]any{"helm.sh/resource-policy": "keep"}, nested(values, "meilisearch", "persistence", "annotations"))
	assert.Nil(t, nested(values, "librechat", "imageVolume", "storageClassName"), "kip's own claim carries the images class")
	assert.Equal(t, "bitnamilegacy/mongodb", nested(values, "mongodb", "image", "repository"))
	assert.NotNil(t, nested(values, "meilisearch", "auth", "existingMasterKeySecret"))
	assert.NotNil(t, nested(values, "librechat", "existingConfigYaml"))
}

func TestLibreChatAndMongoDBStopTheOldPodBeforeStartingTheNewOne(t *testing.T) {
	for _, class := range []string{"", "longhorn-single"} {
		l := LibreChatConfig{Host: "chat.example.com", Model: "m", MongoDBClass: class}
		values := helmChartValues(t, LibreChatManifest(l), "librechat")
		assert.Equal(t, "Recreate", nested(values, "updateStrategy", "type"),
			"a second LibreChat pod on another node cannot attach the ReadWriteOnce images volume")
		assert.Equal(t, "Recreate", nested(values, "mongodb", "updateStrategy", "type"),
			"a second MongoDB pod on another node cannot attach the ReadWriteOnce data volume")
	}
}

func TestDataClaimClass(t *testing.T) {
	cases := []struct {
		name    string
		mode    string
		objects []runtime.Object
		want    string
	}{
		{"new claim on Longhorn", "longhorn", []runtime.Object{storageClassObject("longhorn-single")}, "longhorn-single"},
		{"Longhorn without the class", "longhorn", nil, ""},
		{"local storage", "local", []runtime.Object{storageClassObject("longhorn-single")}, ""},
		{"existing local claim keeps its class", "longhorn", []runtime.Object{
			storageClassObject("longhorn-single"), claimWithClass(mongoDBClaim, "local-path"),
		}, ""},
		{"existing Longhorn claim keeps its class", "longhorn", []runtime.Object{
			storageClassObject("longhorn-single"), claimWithClass(mongoDBClaim, "longhorn-single"),
		}, "longhorn-single"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Installer{
				Clientset: fake.NewSimpleClientset(tc.objects...), //nolint:staticcheck
				Dynamic:   dynamicWithStorageMode(t, tc.mode),
			}
			got, err := inst.dataClaimClass(context.Background(), mongoDBClaim)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDataClaimClassStopsWhenTheClaimCannotBeRead(t *testing.T) {
	clientset := fake.NewSimpleClientset(storageClassObject("longhorn-single")) //nolint:staticcheck
	clientset.PrependReactor("get", "persistentvolumeclaims", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "persistentvolumeclaims"}, mongoDBClaim, nil)
	})
	inst := &Installer{Clientset: clientset, Dynamic: dynamicWithStorageMode(t, "longhorn")}
	_, err := inst.dataClaimClass(context.Background(), mongoDBClaim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), mongoDBClaim)
}

func TestInstallPutsLibreChatDataOnLonghorn(t *testing.T) {
	clientset := fake.NewSimpleClientset( //nolint:staticcheck
		readyDeployment("ollama"),
		readyDeployment("librechat-librechat"),
		storageClassObject("longhorn-single"),
	)
	autoSucceedProbeJob(clientset)
	autoSucceedHelmInstallJob(clientset)
	inst := &Installer{
		Clientset:    clientset,
		Dynamic:      dynamicWithStorageMode(t, "longhorn"),
		Metadata:     deployedReleases(t),
		PollInterval: time.Millisecond,
		PollTimeout:  100 * time.Millisecond,
	}
	require.NoError(t, inst.Install(context.Background(), TierOne, Options{Host: "chat.example.com", NodeName: "box"}))

	images, err := clientset.CoreV1().PersistentVolumeClaims(Namespace).Get(context.Background(), LibreChatImagesClaimName, metav1.GetOptions{})
	require.NoError(t, err)
	require.NotNil(t, images.Spec.StorageClassName, "kip creates the images claim on the Longhorn class")
	assert.Equal(t, "longhorn-single", *images.Spec.StorageClassName)

	chart, err := inst.Dynamic.Resource(helmChartGVR).Namespace("kube-system").Get(context.Background(), "librechat", metav1.GetOptions{})
	require.NoError(t, err)
	content, _, _ := unstructured.NestedString(chart.Object, "spec", "valuesContent")
	var values map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(content), &values))
	assert.Equal(t, "longhorn-single", nested(values, "mongodb", "persistence", "storageClass"))
	assert.Equal(t, "longhorn-single", nested(values, "meilisearch", "persistence", "storageClass"))

	ollama, err := inst.Dynamic.Resource(helmChartGVR).Namespace("kube-system").Get(context.Background(), "ollama", metav1.GetOptions{})
	require.NoError(t, err)
	content, _, _ = unstructured.NestedString(ollama.Object, "spec", "valuesContent")
	assert.NotContains(t, content, "storageClass", "the model cache stays on the default class")
}

func TestInstallRAGPutsDataOnLonghorn(t *testing.T) {
	inst, _ := ragInstallerWithReadyPhase1(t, func(c *fake.Clientset) { //nolint:staticcheck
		require.NoError(t, c.Tracker().Add(storageClassObject("longhorn-single")))
		// On a fresh install the StatefulSet appears only after the chart is applied.
		seen := false
		c.PrependReactor("get", "statefulsets", func(k8stesting.Action) (bool, runtime.Object, error) {
			if seen {
				return false, nil, nil
			}
			seen = true
			return true, nil, apierrors.NewNotFound(schema.GroupResource{Group: "apps", Resource: "statefulsets"}, QdrantServiceName)
		})
	})
	inst.Dynamic = dynamicWithStorageMode(t, "longhorn")
	require.NoError(t, inst.InstallRAG(context.Background(), RAGOptions{Host: "ask.example.com"}))

	for chart, path := range map[string][]string{
		"qdrant":      {"persistence", "storageClassName"},
		"anythingllm": {"persistentVolume", "storageClass"},
	} {
		obj, err := inst.Dynamic.Resource(helmChartGVR).Namespace("kube-system").Get(context.Background(), chart, metav1.GetOptions{})
		require.NoError(t, err)
		content, _, _ := unstructured.NestedString(obj.Object, "spec", "valuesContent")
		var values map[string]any
		require.NoError(t, yaml.Unmarshal([]byte(content), &values))
		assert.Equal(t, "longhorn-single", nested(values, path...), chart)
	}
}

func qdrantStatefulSet(class *string) *appsv1.StatefulSet {
	return &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{Name: QdrantServiceName, Namespace: Namespace},
		Spec: appsv1.StatefulSetSpec{VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{Name: "qdrant-storage"},
			Spec:       corev1.PersistentVolumeClaimSpec{StorageClassName: class},
		}}},
	}
}

func TestQdrantClaimClassFollowsTheStatefulSetTemplate(t *testing.T) {
	longhorn := "longhorn-single"
	cases := []struct {
		name    string
		objects []runtime.Object
		want    string
	}{
		{"unset template with a defaulted Longhorn claim", []runtime.Object{
			storageClassObject(longhorn), qdrantStatefulSet(nil), claimWithClass(qdrantClaim, longhorn),
		}, ""},
		{"unset template without a claim", []runtime.Object{storageClassObject(longhorn), qdrantStatefulSet(nil)}, ""},
		{"Longhorn template", []runtime.Object{storageClassObject(longhorn), qdrantStatefulSet(&longhorn)}, longhorn},
		{"no StatefulSet, claim left from an uninstall", []runtime.Object{
			storageClassObject(longhorn), claimWithClass(qdrantClaim, "local-path"),
		}, ""},
		{"new install", []runtime.Object{storageClassObject(longhorn)}, longhorn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			inst := &Installer{
				Clientset: fake.NewSimpleClientset(tc.objects...), //nolint:staticcheck
				Dynamic:   dynamicWithStorageMode(t, "longhorn"),
			}
			got, err := inst.qdrantClaimClass(context.Background())
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestDataClaimClassStopsWhenTheStorageModeCannotBeRead(t *testing.T) {
	dyn := newDynamicFake(t)
	dyn.PrependReactor("get", "platformconfigs", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "platformconfigs"}, "platform", nil)
	})
	inst := &Installer{
		Clientset: fake.NewSimpleClientset(storageClassObject("longhorn-single")), //nolint:staticcheck
		Dynamic:   dyn,
	}
	_, err := inst.dataClaimClass(context.Background(), mongoDBClaim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "storage mode")
}

func TestDataClaimClassUsesTheDefaultClassWithoutAPlatformConfig(t *testing.T) {
	inst := &Installer{
		Clientset: fake.NewSimpleClientset(storageClassObject("longhorn-single")), //nolint:staticcheck
		Dynamic:   newDynamicFake(t),
	}
	got, err := inst.dataClaimClass(context.Background(), mongoDBClaim)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestDataClaimClassStopsWhenTheClassCannotBeRead(t *testing.T) {
	clientset := fake.NewSimpleClientset() //nolint:staticcheck
	clientset.PrependReactor("get", "storageclasses", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "storageclasses"}, "longhorn-single", nil)
	})
	inst := &Installer{Clientset: clientset, Dynamic: dynamicWithStorageMode(t, "longhorn")}
	_, err := inst.dataClaimClass(context.Background(), mongoDBClaim)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "longhorn-single")
}
