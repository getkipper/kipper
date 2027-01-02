package platform

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// DexNetworkPolicyName identifies the policy that keeps other pods away from Dex.
	DexNetworkPolicyName = "dex-sign-in-only"

	dexNamespace     = "dex"
	dexContainerPort = 5556
)

// DexNetworkPolicyObject allows ingress to Dex on TCP port 5556 from
// console-api and the configured ingress controller (Traefik by default).
// Direct access from other pods could bypass sign-in rate limits.
func DexNetworkPolicyObject(peer IngressPeer) *networkingv1.NetworkPolicy {
	peer = peer.orDefault()
	proto := corev1.ProtocolTCP
	return &networkingv1.NetworkPolicy{
		TypeMeta:   metav1.TypeMeta{APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy"},
		ObjectMeta: metav1.ObjectMeta{Name: DexNetworkPolicyName, Namespace: dexNamespace},
		Spec: networkingv1.NetworkPolicySpec{
			PodSelector: metav1.LabelSelector{MatchLabels: map[string]string{"app": "dex"}},
			PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
			Ingress: []networkingv1.NetworkPolicyIngressRule{{
				Ports: []networkingv1.NetworkPolicyPort{{
					Protocol: &proto,
					Port:     &intstr.IntOrString{Type: intstr.Int, IntVal: dexContainerPort},
				}},
				From: []networkingv1.NetworkPolicyPeer{
					pinnedPeer(peer.Namespace, peer.LabelKey, peer.LabelValue),
					pinnedPeer("kipper-system", "app", "console-api"),
				},
			}},
		},
	}
}
