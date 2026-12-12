package order

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"time"

	domain "github.com/gulmix/orders/internal/models/order"
)

type cursorPayload struct {
	CreatedAt  time.Time `json:"c"`
	ID         string    `json:"i"`
	CustomerID string    `json:"u,omitempty"`
}

func encodeCursor(createdAt time.Time, id, customerID string) string {
	b, _ := json.Marshal(cursorPayload{
		CreatedAt:  createdAt.UTC(),
		ID:         id,
		CustomerID: customerID,
	})
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(raw, expectedCustomerID string) (time.Time, string, error) {
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil || len(data) == 0 {
		return time.Time{}, "", domain.ErrInvalidCursor
	}

	var p cursorPayload
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return time.Time{}, "", domain.ErrInvalidCursor
	}

	if p.CreatedAt.IsZero() || p.ID == "" {
		return time.Time{}, "", domain.ErrInvalidCursor
	}
	if p.CustomerID != expectedCustomerID {
		return time.Time{}, "", domain.ErrInvalidCursor
	}

	return p.CreatedAt.UTC(), p.ID, nil
}
