package tasks

import (
	"encoding/json"
	"fmt"
)

const (
	TypeWebhookTrigger = "webhook:trigger"
)

type WebhookTriggerPayload struct {
	WebhookID string `json:"webhook_id"`
	URL       string `json:"url"`
	Secret    string `json:"secret"`
	EventType string `json:"event_type"`
	Payload   string `json:"payload"` // JSON string
	EventID   string `json:"event_id,omitempty"`
}

func NewWebhookTriggerTask(payload WebhookTriggerPayload) (*Task, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	return NewTask(TypeWebhookTrigger, data), nil
}
