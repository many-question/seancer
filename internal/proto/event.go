package proto

import (
	"encoding/json"
	"time"
)

type EventsRequest struct {
	After *int64 // nil reads only the high-water mark, zero reads retained history.
	WaitS int64
	Task  string
}

type PublishEventRequest struct {
	Type       string          `json:"type"`
	Task       string          `json:"task,omitempty"`
	Data       json.RawMessage `json:"data"`
	Extensions Extensions      `json:"-"`
}

type Event struct {
	Seq  int64           `json:"seq"`
	Time time.Time       `json:"time"`
	Type string          `json:"type"`
	Task string          `json:"task,omitempty"`
	Data json.RawMessage `json:"data"`
}

type StateChange struct {
	From State `json:"from"`
	To   State `json:"to"`
}

type EventsResponse struct {
	Items   []Event `json:"items"`
	LastSeq int64   `json:"last_seq"`
	Gap     bool    `json:"gap"`
}
