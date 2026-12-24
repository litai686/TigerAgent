package server

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/tigerAgent/tigerAgent/internal/backend"
)

type clientLeaseResponse struct {
	ExpiresAt int64 `json:"expires_at"`
}

func (c *controllerV1) handlePutClientLease(w http.ResponseWriter, r *http.Request) {
	clientID := r.PathValue("client_id")
	var req struct {
		TTLSec *int `json:"ttl_sec"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
		c.server.logError(r, "Failed to decode request", "error", err)
		jsonError(w, http.StatusBadRequest, "failed to decode request")
		return
	}
	ttl := backend.DefaultLeaseTTL
	if req.TTLSec != nil {
		ttl = time.Duration(*req.TTLSec) * time.Second
	}
	expiresAt, err := c.backend.AcquireLease(clientID, ttl)
	if err != nil {
		c.handleError(w, r, err)
		return
	}
	jsonEncode(w, clientLeaseResponse{ExpiresAt: expiresAt.Unix()})
}
