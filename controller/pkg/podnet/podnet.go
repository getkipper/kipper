// Package podnet computes IPv4 egress exclusions for tenant workloads, builds,
// and Grafana. Pod CIDRs determine the address family because a node with a
// public IPv6 address can still host IPv4-only pods. Inferring the pod network
// from node addresses previously blocked internet access for all tenant
// workloads and prevented installation of build isolation on such clusters.
package podnet

import (
	"fmt"
	"net"
)

// RFC 1918 ranges cover the default pod and service networks (10.42.0.0/16
// and 10.43.0.0/16), keeping other tenants' pods and internal services out
// of the public rule. The link-local range protects cloud instance credentials
// at the metadata endpoint. The remaining range covers CGNAT.
// Bare-metal nodes often have public IPs, so EgressExcepts also excludes
// individual node addresses to protect the kubelet and API server.
var internalExcepts = []string{
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
	"169.254.0.0/16",
	"100.64.0.0/10",
}

// Node supplies the pod CIDRs and node addresses used by [EgressExcepts].
// Include only InternalIP and ExternalIP values in Addresses.
type Node struct {
	Name      string
	PodCIDRs  []string
	Addresses []string
}

// EgressExcepts returns a new slice of CIDRs to exclude from a public IPv4
// ipBlock. After the fixed internal ranges, it lists each node's pod CIDRs
// followed by its IPv4 addresses as /32s, preserving input order. It skips
// node addresses that fail [IsIPv4Address].
//
// An IPv4 ipBlock cannot describe IPv6 traffic. EgressExcepts returns nil
// and an error if the node list is empty, a node reports no pod CIDRs, or
// any pod CIDR fails to parse as IPv4. On error, callers must deny public
// egress or stop installation to avoid allowing unrestricted access.
func EgressExcepts(nodes []Node) ([]string, error) {
	if len(nodes) == 0 {
		return nil, fmt.Errorf("no nodes reported, so the pod address family is unknown")
	}
	excepts := append([]string(nil), internalExcepts...)
	for _, n := range nodes {
		if len(n.PodCIDRs) == 0 {
			return nil, fmt.Errorf("node %s has not published a pod CIDR, so its pod address family is unknown. Retry when the node is Ready", n.Name)
		}
		for _, cidr := range n.PodCIDRs {
			if !isIPv4CIDR(cidr) {
				return nil, fmt.Errorf("node %s does not report an IPv4 pod network (%q). An IPv4 ipBlock cannot limit all traffic from its pods", n.Name, cidr)
			}
			excepts = append(excepts, cidr)
		}
		for _, addr := range n.Addresses {
			// The pod CIDR check above lets us ignore a node's own IPv6 addresses.
			if !IsIPv4Address(addr) {
				continue
			}
			excepts = append(excepts, addr+"/32")
		}
	}
	return excepts, nil
}

// isIPv4CIDR requires a valid CIDR because malformed input leaves the
// pod network's address family unknown.
func isIPv4CIDR(s string) bool {
	ip, _, err := net.ParseCIDR(s)
	return err == nil && ip.To4() != nil
}

// IsIPv4Address reports whether s parses as an IPv4 address, including
// an IPv4-mapped IPv6 address.
func IsIPv4Address(s string) bool {
	ip := net.ParseIP(s)
	return ip != nil && ip.To4() != nil
}
