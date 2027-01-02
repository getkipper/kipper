// Package dextest runs Dex against a test Kubernetes API server.
package dextest

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// Server exposes the issuer URL and captured output of a running Dex instance.
type Server struct {
	Issuer string
	Logs   *bytes.Buffer
}

// Start runs KIPPER_TEST_DEX against the supplied API server and stops it at
// test cleanup. The config callback builds the Dex configuration from the
// issuer, listen address, and kubeconfig path. An unset KIPPER_TEST_DEX skips
// local tests and fails CI. Startup must succeed within 30 seconds.
func Start(t *testing.T, cfg *rest.Config, config func(issuer, listen, kubeconfig string) string) *Server {
	t.Helper()
	binary := os.Getenv("KIPPER_TEST_DEX")
	if binary == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("KIPPER_TEST_DEX is not set. The CI job must copy the binary out of the pinned Dex image")
		}
		t.Skip("KIPPER_TEST_DEX is not set. Point it to the Dex version kip installs")
	}

	clientset, err := kubernetes.NewForConfig(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := clientset.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "dex"}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}

	// Dex appends paths to the server address, and the API server answers a
	// double slash with 404.
	apiServer := strings.TrimSuffix(cfg.Host, "/")

	dir := t.TempDir()
	kubeconfig := filepath.Join(dir, "kubeconfig")
	if err := clientcmd.WriteToFile(clientcmdapi.Config{
		Clusters:       map[string]*clientcmdapi.Cluster{"test": {Server: apiServer, CertificateAuthorityData: cfg.CAData}},
		AuthInfos:      map[string]*clientcmdapi.AuthInfo{"test": {ClientCertificateData: cfg.CertData, ClientKeyData: cfg.KeyData}},
		Contexts:       map[string]*clientcmdapi.Context{"test": {Cluster: "test", AuthInfo: "test", Namespace: "dex"}},
		CurrentContext: "test",
	}, kubeconfig); err != nil {
		t.Fatal(err)
	}

	listen := freeAddress(t)
	server := &Server{Issuer: fmt.Sprintf("http://%s/dex", listen), Logs: &bytes.Buffer{}}
	configPath := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(configPath, []byte(config(server.Issuer, listen, kubeconfig)), 0o600); err != nil {
		t.Fatal(err)
	}

	// Retry startup as Kubernetes would if Dex exits before the API server
	// serves its new resource types.
	deadline := time.Now().Add(30 * time.Second)
	for {
		stop, exited := run(t, binary, configPath, server.Logs)
		for running := true; running; {
			if healthy(server.Issuer) {
				t.Cleanup(func() {
					stop()
					if t.Failed() {
						t.Logf("Dex output:\n%s", server.Logs.String())
					}
				})
				return server
			}
			if time.Now().After(deadline) {
				stop()
				t.Fatalf("Dex did not become healthy within 30 seconds:\n%s", server.Logs.String())
			}
			select {
			case <-exited:
				running = false
			case <-time.After(100 * time.Millisecond):
			}
		}
	}
}

// run starts Dex and returns a function that stops it and a channel that
// closes when it has exited.
func run(t *testing.T, binary, configPath string, logs *bytes.Buffer) (stop func(), exited <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(binary, "serve", configPath) //nolint:gosec // the test environment names the binary
	cmd.Env = append(os.Environ(), "DEX_SESSIONS_ENABLED=true")
	cmd.Stdout, cmd.Stderr = logs, logs
	if err := cmd.Start(); err != nil {
		t.Fatalf("starting Dex: %v", err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	return func() { _ = cmd.Process.Kill(); <-done }, done
}

func healthy(issuer string) bool {
	resp, err := http.Get(issuer + "/healthz") //nolint:gosec,noctx // local test server
	if err != nil {
		return false
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.StatusCode == http.StatusOK
}

func freeAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().String()
}
