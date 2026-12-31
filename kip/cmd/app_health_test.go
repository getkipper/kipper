package cmd

import (
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/getkipper/kipper/kip/internal/deployer"
)

func healthFlagsFrom(t *testing.T, args ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "x", RunE: func(*cobra.Command, []string) error { return nil }}
	addHealthFlags(cmd)
	require.NoError(t, cmd.ParseFlags(args))
	return cmd
}

func TestReadHealthFlags(t *testing.T) {
	t.Run("none given", func(t *testing.T) {
		edit, err := readHealthFlags(healthFlagsFrom(t))
		require.NoError(t, err)
		assert.False(t, edit.Any())
	})
	t.Run("every flag", func(t *testing.T) {
		edit, err := readHealthFlags(healthFlagsFrom(t, "--health", "http", "--health-path", "/ready", "--health-port", "8081",
			"--health-startup-timeout", "600", "--health-timeout", "3"))
		require.NoError(t, err)
		assert.Equal(t, "http", edit.Type)
		assert.Equal(t, "/ready", *edit.Path)
		assert.Equal(t, int32(8081), *edit.Port)
		assert.Equal(t, int32(600), *edit.StartupTimeoutSeconds)
		assert.Equal(t, int32(3), *edit.TimeoutSeconds)
	})
	t.Run("only what was given is set", func(t *testing.T) {
		edit, err := readHealthFlags(healthFlagsFrom(t, "--health-startup-timeout", "900"))
		require.NoError(t, err)
		assert.Empty(t, edit.Type)
		assert.Nil(t, edit.Path)
		assert.Nil(t, edit.Port)
		assert.Equal(t, int32(900), *edit.StartupTimeoutSeconds)
	})
	t.Run("the liveness path stands on its own", func(t *testing.T) {
		edit, err := readHealthFlags(healthFlagsFrom(t, "--health", "auto", "--liveness-path", "/livez"))
		require.NoError(t, err)
		assert.Equal(t, "/livez", *edit.LivenessPath)

		edit, err = readHealthFlags(healthFlagsFrom(t, "--liveness-path", ""))
		require.NoError(t, err)
		assert.True(t, edit.Any(), "an empty path turns the check off")
		assert.Empty(t, *edit.LivenessPath)
	})
	t.Run("an unknown type", func(t *testing.T) {
		_, err := readHealthFlags(healthFlagsFrom(t, "--health", "grpc"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "http, tcp, none or auto")
	})
	t.Run("auto with settings", func(t *testing.T) {
		_, err := readHealthFlags(healthFlagsFrom(t, "--health", "auto", "--health-port", "8081"))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "--health auto")
	})
}

func TestAppUpdateAndDeployTakeTheHealthFlags(t *testing.T) {
	for _, cmd := range []*cobra.Command{appUpdateCmd, appDeployCmd} {
		for _, name := range []string{"health", "health-path", "health-port", "health-startup-timeout", "health-timeout", "liveness-path"} {
			assert.NotNil(t, cmd.Flags().Lookup(name), "%s --%s", cmd.Name(), name)
		}
	}
}

func TestDescribeHealthEdit(t *testing.T) {
	set, off := "/livez", ""
	for _, tt := range []struct {
		edit deployer.HealthEdit
		want []string
	}{
		{deployer.HealthEdit{Type: "tcp"}, []string{"Health check settings updated"}},
		{deployer.HealthEdit{LivenessPath: &off}, []string{"Liveness check removed"}},
		{deployer.HealthEdit{LivenessPath: &set}, []string{"Liveness check set to /livez: Kipper restarts the container after about a minute of failed checks"}},
		{deployer.HealthEdit{Type: "auto", LivenessPath: &off}, []string{"Health check set to automatic: Kipper uses connection checks on running pods", "Liveness check removed"}},
	} {
		assert.Equal(t, tt.want, describeHealthEdit(tt.edit))
	}
}

func TestDroppedStartupTimeoutNote(t *testing.T) {
	assert.Empty(t, droppedStartupTimeoutNote(0))
	note := droppedStartupTimeoutNote(600)
	assert.Contains(t, note, "600-second startup timeout")
	assert.Contains(t, note, "300 seconds")
}
