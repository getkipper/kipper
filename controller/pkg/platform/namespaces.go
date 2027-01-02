package platform

import "github.com/getkipper/kipper/controller/pkg/backupscope"

// systemNamespaces includes Kubernetes namespaces and names reserved for Kipper and its tools.
var systemNamespaces = map[string]bool{
	backupscope.DrillNamespace: true,
	"cert-manager":             true,
	"dex":                      true,
	"keda":                     true,
	"kipper-ai":                true,
	"kipper-builds":            true,
	"kipper-system":            true,
	"kube-node-lease":          true,
	"kube-public":              true,
	"kube-system":              true,
	"longhorn-system":          true,
	"monitoring":               true,
	"traefik":                  true,
	"velero":                   true,
}

// IsSystemNamespace reports whether the exact name is reserved for the platform,
// even if the namespace is absent or a project already owns it. Shell access
// or credentials in these namespaces can expose every project in the cluster.
func IsSystemNamespace(namespace string) bool { return systemNamespaces[namespace] }
