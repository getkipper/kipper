package handlers

import (
	"context"
	"fmt"

	"k8s.io/client-go/kubernetes"

	"github.com/getkipper/kipper/console-api/mail"
)

// EmailService sends emails via SMTP using configuration stored in a K8s Secret.
type EmailService struct {
	Client kubernetes.Interface
}

// Send reads the cluster's SMTP settings for each message. It returns an error
// if the settings are missing, malformed or unreadable, or if the SMTP exchange
// fails.
func (e *EmailService) Send(ctx context.Context, to, subject, htmlBody string) error {
	cfg, err := readSMTPConfig(ctx, e.Client)
	if err != nil {
		return err
	}
	if cfg == nil || cfg.Host == "" {
		return fmt.Errorf("SMTP not configured")
	}
	return mail.Send(ctx, mailConfig(cfg), to, subject, htmlBody)
}

// Configured reports whether the stored SMTP settings contain a readable,
// nonempty host.
func (e *EmailService) Configured(ctx context.Context) bool {
	cfg := loadSMTPConfig(ctx, e.Client)
	return cfg != nil && cfg.Host != ""
}

// mailConfig converts the stored console SMTP settings to the transport shape.
func mailConfig(cfg *smtpConfig) mail.Config {
	return mail.Config{
		Host:     cfg.Host,
		Port:     cfg.Port,
		Username: cfg.Username,
		Password: cfg.Password,
		From:     cfg.From,
		TLS:      cfg.TLS,
	}
}
