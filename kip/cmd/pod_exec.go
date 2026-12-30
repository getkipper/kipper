package cmd

import (
	"context"
	"fmt"
	"io"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/getkipper/kipper/kip/internal/k8s"
)

// podExecFunc runs a command in a container, streaming stdin, stdout and stderr.
type podExecFunc func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error

// drillPodExec checks the restored pod's UID before each command because
// another drill can reuse the pod name for a different backup.
func drillPodExec(clientset kubernetes.Interface, restConfig *rest.Config, pod *corev1.Pod, container string) podExecFunc {
	return onlyInPod(clientset, pod, podExec(clientset, restConfig, pod.Namespace, pod.Name, container))
}

func onlyInPod(clientset kubernetes.Interface, pod *corev1.Pod, exec podExecFunc) podExecFunc {
	return func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		current, err := clientset.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("reading pod %s: %w", pod.Name, err)
		}
		if current.UID != pod.UID {
			return fmt.Errorf("pod %s in %s was replaced, most likely by another drill or dump restore. Try again when no other drill or dump restore is running", pod.Name, pod.Namespace)
		}
		return exec(ctx, command, stdin, stdout, stderr)
	}
}

// podExec binds command execution to a container. Each call opens a new SPDY
// stream and returns setup or streaming errors. A nil stdin disables input.
func podExec(clientset kubernetes.Interface, restConfig *rest.Config, namespace, pod, container string) podExecFunc {
	return func(ctx context.Context, command []string, stdin io.Reader, stdout, stderr io.Writer) error {
		req := clientset.CoreV1().RESTClient().Post().
			Resource("pods").
			Name(pod).
			Namespace(namespace).
			SubResource("exec").
			VersionedParams(&corev1.PodExecOptions{
				Container: container,
				Command:   command,
				Stdin:     stdin != nil,
				Stdout:    true,
				Stderr:    true,
			}, scheme.ParameterCodec)

		executor, err := k8s.NewSPDYExecutor(restConfig, "POST", req.URL())
		if err != nil {
			return fmt.Errorf("creating executor: %w", err)
		}
		return executor.StreamWithContext(ctx, remotecommand.StreamOptions{
			Stdin:  stdin,
			Stdout: stdout,
			Stderr: stderr,
		})
	}
}
