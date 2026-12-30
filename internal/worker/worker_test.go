package worker

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestWorkerConfig(t *testing.T) {
	cfg := WorkerConfig{
		SMTP: SMTPConfig{
			Host:       "smtp.example.com",
			Port:       587,
			Username:   "user@example.com",
			Password:   "secret",
			FromSender: "Test Sender",
			FromEmail:  "test@example.com",
		},
	}

	assert.Equal(t, "smtp.example.com", cfg.SMTP.Host)
	assert.Equal(t, 587, cfg.SMTP.Port)
	assert.Equal(t, "user@example.com", cfg.SMTP.Username)
	assert.Equal(t, "secret", cfg.SMTP.Password)
	assert.Equal(t, "Test Sender", cfg.SMTP.FromSender)
	assert.Equal(t, "test@example.com", cfg.SMTP.FromEmail)
}

func TestSMTPConfig_Defaults(t *testing.T) {
	cfg := SMTPConfig{}

	assert.Empty(t, cfg.Host)
	assert.Zero(t, cfg.Port)
	assert.Empty(t, cfg.Username)
	assert.Empty(t, cfg.Password)
	assert.Empty(t, cfg.FromSender)
	assert.Empty(t, cfg.FromEmail)
}
