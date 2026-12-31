package handlers

import (
	"bufio"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestAFailedSMTPTestDoesNotQuoteTheMailServer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		_, _ = conn.Write([]byte("220 mail.example.com ESMTP\r\n"))
		for lines := bufio.NewScanner(conn); lines.Scan(); {
			_, _ = conn.Write([]byte("550 <ops@example.com> is unknown\r\n"))
		}
	}()
	config, err := json.Marshal(smtpConfig{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, From: "kipper@example.com"}) //nolint:gosec // G117: the test config has no password
	require.NoError(t, err)
	client := fake.NewClientset(&corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: smtpSecretName, Namespace: smtpSecretNamespace},
		Data:       map[string][]byte{"config": config},
	})
	w := httptest.NewRecorder()
	(&SMTP{Client: client}).Test(w, httptest.NewRequest(http.MethodPost, "/api/v1/settings/smtp/test", strings.NewReader(`{"to":"ops@example.com"}`)))
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.Contains(t, w.Body.String(), "550")
	assert.NotContains(t, w.Body.String(), "ops@example.com")
}
