package v1alpha1

import (
	"context"
	"fmt"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/scheme"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getkipper/kipper/console-api/internal/apiservertest"
)

const (
	shareManagerPinPolicy  = "../../../deploy/policies/kipper-longhorn-share-manager-pin.yaml"
	shareManagerPinRefusal = "An encrypted shared volume runs only on a server node"
)

func TestLonghornShareManagerPinPolicy(t *testing.T) {
	cfg := apiservertest.Start(t)
	s := runtime.NewScheme()
	if err := scheme.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	admin, err := crclient.New(cfg, crclient.Options{Scheme: s})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	for _, ns := range []string{"longhorn-system", "apps"} {
		if err := admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}}); err != nil {
			t.Fatal(err)
		}
	}

	n := 0
	type podOption func(*corev1.Pod)
	pod := func(opts ...podOption) *corev1.Pod {
		n++
		p := &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fmt.Sprintf("share-manager-pvc-%d", n),
				Namespace: "longhorn-system",
				Labels:    map[string]string{"longhorn.io/component": "share-manager"},
			},
			Spec: corev1.PodSpec{Containers: []corev1.Container{{
				Name:  "share-manager",
				Image: "longhornio/longhorn-share-manager:v1.13.0",
				Env:   []corev1.EnvVar{{Name: "ENCRYPTED", Value: "True"}, {Name: "FAST_FAILOVER", Value: "false"}},
			}}},
		}
		for _, o := range opts {
			o(p)
		}
		return p
	}
	onServers := func(p *corev1.Pod) {
		p.Spec.NodeSelector = map[string]string{"node-role.kubernetes.io/control-plane": "true"}
	}
	refused := func(err error) bool { return err != nil && strings.Contains(err.Error(), shareManagerPinRefusal) }

	early := pod()
	if err := admin.Create(ctx, early); err != nil {
		t.Fatal(err)
	}
	createManifest(ctx, t, admin, policyFile(t, shareManagerPinPolicy))
	eventually(t, "the policy never refused an unpinned encrypted share manager", func() error {
		if err := admin.Create(ctx, pod()); !refused(err) {
			return fmt.Errorf("want the pin refusal, got %v", err)
		}
		return nil
	})

	t.Run("an encrypted share manager off the servers is refused", func(t *testing.T) {
		for name, opt := range map[string]podOption{
			"no node selector":      func(*corev1.Pod) {},
			"another node selector": func(p *corev1.Pod) { p.Spec.NodeSelector = map[string]string{"kubernetes.io/os": "linux"} },
			"control plane set false": func(p *corev1.Pod) {
				p.Spec.NodeSelector = map[string]string{"node-role.kubernetes.io/control-plane": "false"}
			},
		} {
			if err := admin.Create(ctx, pod(opt)); !refused(err) {
				t.Errorf("%s: want the pin refusal, got %v", name, err)
			}
		}
	})

	t.Run("a dry run gets the same answer, so a readiness check can rely on it", func(t *testing.T) {
		if err := admin.Create(ctx, pod(), crclient.DryRunAll); !refused(err) {
			t.Fatalf("unpinned dry run: want the pin refusal, got %v", err)
		}
		if err := admin.Create(ctx, pod(onServers), crclient.DryRunAll); err != nil {
			t.Fatalf("pinned dry run: %v", err)
		}
	})

	t.Run("an encrypted share manager on the servers is created", func(t *testing.T) {
		if err := admin.Create(ctx, pod(onServers, func(p *corev1.Pod) { p.Spec.NodeSelector["kubernetes.io/os"] = "linux" })); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("other pods are not matched", func(t *testing.T) {
		for name, opt := range map[string]podOption{
			"a plain share manager":   func(p *corev1.Pod) { p.Spec.Containers[0].Env = p.Spec.Containers[0].Env[1:] },
			"a container without env": func(p *corev1.Pod) { p.Spec.Containers[0].Env = nil },
			"ENCRYPTED from a reference": func(p *corev1.Pod) {
				p.Spec.Containers[0].Env[0] = corev1.EnvVar{Name: "ENCRYPTED", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.name"}}}
			},
			"a pod without the share-manager label": func(p *corev1.Pod) { p.Labels = nil },
			"a pod in another namespace":            func(p *corev1.Pod) { p.Namespace = "apps" },
		} {
			if err := admin.Create(ctx, pod(opt)); err != nil {
				t.Errorf("%s: %v", name, err)
			}
		}
	})

	t.Run("a share manager created before the policy can still be updated", func(t *testing.T) {
		early.Labels["kipper.run/probe"] = "1"
		if err := admin.Update(ctx, early); err != nil {
			t.Fatal(err)
		}
	})
}
