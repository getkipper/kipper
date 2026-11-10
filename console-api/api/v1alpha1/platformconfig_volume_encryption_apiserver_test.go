package v1alpha1

import (
	"context"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	crclient "sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/getkipper/kipper/console-api/internal/apiservertest"
)

func TestPlatformConfigVolumeEncryptionSchema(t *testing.T) {
	cfg := apiservertest.Start(t)
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c, err := crclient.New(cfg, crclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	create := func(t *testing.T, name, encryption string) *PlatformConfig {
		t.Helper()
		pc := &PlatformConfig{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec:       PlatformConfigSpec{Profile: "nano", VolumeEncryption: encryption},
		}
		if err := c.Create(ctx, pc); err != nil {
			t.Fatalf("creating with volumeEncryption %q: %v", encryption, err)
		}
		return pc
	}
	update := func(pc *PlatformConfig, encryption string) error {
		pc.Spec.VolumeEncryption = encryption
		return c.Update(ctx, pc)
	}

	t.Run("a new cluster records either value or none", func(t *testing.T) {
		create(t, "new-off", "off")
		create(t, "new-on", "on")
		create(t, "new-unset", "")
	})

	t.Run("an unknown value is refused", func(t *testing.T) {
		pc := &PlatformConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "unknown"},
			Spec:       PlatformConfigSpec{Profile: "nano", VolumeEncryption: "maybe"},
		}
		if err := c.Create(ctx, pc); err == nil {
			t.Fatal("volumeEncryption maybe was accepted")
		}
	})

	t.Run("an unset or off cluster can turn it on", func(t *testing.T) {
		if err := update(create(t, "unset-to-on", ""), "on"); err != nil {
			t.Fatalf("enabling volume encryption when unset: %v", err)
		}
		if err := update(create(t, "off-to-on", "off"), "on"); err != nil {
			t.Fatalf("enabling volume encryption when off: %v", err)
		}
	})

	t.Run("on never goes back to off", func(t *testing.T) {
		err := update(create(t, "on-to-off", "on"), "off")
		if err == nil {
			t.Fatal("volume encryption was turned off")
		}
		if !strings.Contains(err.Error(), "spec.volumeEncryption cannot change once it is on") {
			t.Fatalf("the error does not explain why the change was rejected: %v", err)
		}
	})

	t.Run("on is never removed, so it cannot become off in two steps", func(t *testing.T) {
		pc := create(t, "on-to-unset", "on")
		if err := update(pc, ""); err == nil {
			t.Fatal("the recorded volumeEncryption value on was removed")
		}
		pc = &PlatformConfig{}
		if err := c.Get(ctx, types.NamespacedName{Name: "on-to-unset"}, pc); err != nil {
			t.Fatal(err)
		}
		if pc.Spec.VolumeEncryption != "on" {
			t.Fatalf("volumeEncryption is %q after the rejected removal", pc.Spec.VolumeEncryption)
		}
		if err := update(pc, "off"); err == nil {
			t.Fatal("volume encryption was turned off")
		}
	})

	t.Run("removing the whole spec does not drop on", func(t *testing.T) {
		pc := create(t, "on-spec-removed", "on")
		err := c.Patch(ctx, pc, crclient.RawPatch(types.MergePatchType, []byte(`{"spec":null}`)))
		if err == nil {
			t.Fatal("the spec was removed along with its volumeEncryption value on")
		}
	})

	t.Run("other spec changes keep working while it is on", func(t *testing.T) {
		pc := create(t, "on-profile-change", "on")
		pc.Spec.Profile = "small"
		if err := c.Update(ctx, pc); err != nil {
			t.Fatalf("changing the profile: %v", err)
		}
	})
}
