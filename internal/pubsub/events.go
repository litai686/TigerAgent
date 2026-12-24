package pubsub

import (
	"context"
	"encoding/json"
)

const (
	CreatedEvent EventType = "created"
	UpdatedEvent EventType = "updated"
	DeletedEvent EventType = "deleted"
)

type PayloadType = string

const (
	PayloadTypeMCPEvent               PayloadType = "mcp_event"
	PayloadTypePermissionRequest      PayloadType = "permission_request"
	PayloadTypePermissionNotification PayloadType = "permission_notification"
	PayloadTypeMessage                PayloadType = "message"
	PayloadTypeSession                PayloadType = "session"
	PayloadTypeFile                   PayloadType = "file"
	PayloadTypeAgentEvent             PayloadType = "agent_event"
	PayloadTypeConfigChanged          PayloadType = "config_changed"
	PayloadTypeSkillsEvent            PayloadType = "skills_event"
	PayloadTypeRunComplete            PayloadType = "run_complete"
)

type Payload struct {
	Type    PayloadType     `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type Subscriber[T any] interface {
	Subscribe(context.Context) <-chan Event[T]
}

type (
	EventType string

	Event[T any] struct {
		Type    EventType `json:"type"`
		Payload T         `json:"payload"`
	}

	Publisher[T any] interface {
		Publish(EventType, T)
		PublishMustDeliver(context.Context, EventType, T)
	}
)
