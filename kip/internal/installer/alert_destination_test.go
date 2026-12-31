package installer

import (
	"encoding/base64"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubKubectlRunner uses a local kubectl script to return one Secret field
// without contacting a cluster.
type stubKubectlRunner struct {
	dir     string
	outputs []string
}

func newStubKubectlRunner(t *testing.T, slack, smtp string, exit string) *stubKubectlRunner {
	t.Helper()
	dir := t.TempDir()
	encode := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	script := "#!/bin/sh\necho 'Warning: a newer kubectl is available' >&2\ncase \"$*\" in\n*kipper-slack*) printf %s '" + encode(slack) + "' ;;\n*kipper-smtp*) printf %s '" + encode(smtp) + "' ;;\nesac\nexit " + exit + "\n"
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755)) //nolint:gosec // the stub has to be executable
	return &stubKubectlRunner{dir: dir}
}

func (r *stubKubectlRunner) Run(command string) (string, error) {
	cmd := exec.Command("sh", "-c", command) //nolint:gosec // the command under test is what this test exists to run
	cmd.Env = []string{"PATH=" + r.dir + ":/usr/bin:/bin"}
	out, err := cmd.CombinedOutput()
	r.outputs = append(r.outputs, string(out))
	return string(out), err
}

func (r *stubKubectlRunner) RunStdin(command string, _ io.Reader) (string, error) {
	return r.Run(command)
}

func TestAlertsHaveNoDestination(t *testing.T) {
	for name, tc := range map[string]struct {
		slack, smtp, exit string
		want              bool
	}{
		"nothing configured":  {"", "", "0", true},
		"Slack":               {"https://hooks.example.com/placeholder", "", "0", false},
		"SMTP":                {"", `{"host":"smtp.example.com","port":587,"password":"placeholder"}`, "0", false},
		"SMTP without a host": {"", `{"host":"","port":587,"password":"placeholder"}`, "0", true},
		"a failed read":       {"", "", "1", false},
	} {
		t.Run(name, func(t *testing.T) {
			runner := newStubKubectlRunner(t, tc.slack, tc.smtp, tc.exit)
			assert.Equal(t, tc.want, AlertsHaveNoDestination(runner))
			for _, out := range runner.outputs {
				assert.NotContains(t, out, "placeholder")
			}
		})
	}
}
