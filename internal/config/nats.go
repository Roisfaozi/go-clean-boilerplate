package config

import (
	"fmt"
	"strings"
	"time"

	"github.com/nats-io/nats.go"
	"github.com/sirupsen/logrus"
)

const (
	defaultNATSConnectTimeoutDuration = 5 * time.Second
	defaultNATSReconnectWaitDuration  = 2 * time.Second
)

// NewNATSConnection establishes a NATS connection with reconnect callbacks and optional auth.
func NewNATSConnection(cfg *AppConfig, log *logrus.Logger) (*nats.Conn, error) {
	url := defaultNATSURL
	name := defaultNATSName
	connectTimeout := defaultNATSConnectTimeoutDuration
	maxReconnects := defaultNATSMaxReconnects
	reconnectWait := defaultNATSReconnectWaitDuration
	var token, username, password string

	if cfg != nil {
		if trimmed := strings.TrimSpace(cfg.NATS.URL); trimmed != "" {
			url = trimmed
		}
		if trimmed := strings.TrimSpace(cfg.NATS.Name); trimmed != "" {
			name = trimmed
		}
		if cfg.NATS.ConnectTimeout > 0 {
			connectTimeout = cfg.NATS.ConnectTimeout
		}
		if cfg.NATS.MaxReconnects != 0 {
			maxReconnects = cfg.NATS.MaxReconnects
		}
		if cfg.NATS.ReconnectWait > 0 {
			reconnectWait = cfg.NATS.ReconnectWait
		}
		token = cfg.NATS.Token
		username = cfg.NATS.Username
		password = cfg.NATS.Password
	}

	opts := []nats.Option{
		nats.Name(name),
		nats.Timeout(connectTimeout),
		nats.MaxReconnects(maxReconnects),
		nats.ReconnectWait(reconnectWait),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			if log != nil {
				if err != nil {
					log.WithError(err).Warn("NATS disconnected")
				} else {
					log.Warn("NATS disconnected")
				}
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			if log != nil {
				log.Infof("NATS reconnected to %s", nc.ConnectedUrl())
			}
		}),
		nats.ClosedHandler(func(nc *nats.Conn) {
			if log != nil {
				if err := nc.LastError(); err != nil {
					log.WithError(err).Warn("NATS connection closed")
				} else {
					log.Info("NATS connection closed")
				}
			}
		}),
	}

	if token != "" {
		opts = append(opts, nats.Token(token))
	} else if username != "" {
		opts = append(opts, nats.UserInfo(username, password))
	}

	nc, err := nats.Connect(url, opts...)
	if err != nil {
		if log != nil {
			log.Errorf("Failed to connect to NATS (%s): %v", url, err)
		}
		return nil, fmt.Errorf("failed to connect to nats: %w", err)
	}

	if nc.Status() != nats.CONNECTED {
		nc.Close()
		return nil, fmt.Errorf("failed to connect to nats: unexpected status %v", nc.Status())
	}

	if log != nil {
		log.Infof("NATS connection established: %s", nc.ConnectedUrl())
	}

	return nc, nil
}
