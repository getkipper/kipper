package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	kipperv1 "github.com/getkipper/kipper/console-api/api/v1alpha1"
	"github.com/getkipper/kipper/controller/pkg/secretname"
)

// Another project can hold the hostname a service UI would use, so the link
// appears only when the expected UI Ingress lists that host in its first rule.
func TestServiceInfo_LinksOnlyToAPublishedUI(t *testing.T) {
	ingress := func(host string) *networkingv1.Ingress {
		return &networkingv1.Ingress{
			ObjectMeta: metav1.ObjectMeta{Name: "mail-ui", Namespace: "shop-test"},
			Spec:       networkingv1.IngressSpec{Rules: []networkingv1.IngressRule{{Host: host}}},
		}
	}
	for name, tc := range map[string]struct {
		ingresses []runtime.Object
		want      string
	}{
		"published":  {[]runtime.Object{ingress("mail-shop-test.example.com")}, "https://mail-shop-test.example.com"},
		"refused":    {nil, ""},
		"other host": {[]runtime.Object{ingress("mail-shop-test.example.net")}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &kipperv1.Service{
				ObjectMeta: metav1.ObjectMeta{Name: "mail", Namespace: "shop-test"},
				Spec:       kipperv1.ServiceSpec{Type: "mailhog"},
			}
			credentials := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: secretname.ServiceCredentials("mail"), Namespace: "shop-test",
			}}
			s := &Services{
				Client:   fake.NewClientset(append(tc.ingresses, credentials)...),
				CRClient: crfake.NewClientBuilder().WithScheme(testScheme()).WithObjects(svc).Build(),
				Domain:   "example.com",
			}
			rctx := chi.NewRouteContext()
			rctx.URLParams.Add("name", "mail")
			req := httptest.NewRequest(http.MethodGet, "/api/v1/services/mail?namespace=shop-test", nil)
			req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
			rec := httptest.NewRecorder()

			s.Info(rec, req)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			var got serviceInfoResponse
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
			assert.Equal(t, tc.want, got.UIURL)
		})
	}
}
