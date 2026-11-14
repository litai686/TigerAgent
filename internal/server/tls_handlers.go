package server

import (
	"encoding/json"
	"net/http"

	"github.com/tigerAgent/tigerAgent/internal/proto"
)

// handleGetTLSInfo returns the transport-security facts a client needs before
// it can trust or debug a connection.
//
//	@Summary		Get TLS transport info
//	@Tags			system
//	@Produce		json
//	@Success		200	{object}	proto.TLSInfo
//	@Router			/v1/tls/info [get]
func (c *controllerV1) handleGetTLSInfo(w http.ResponseWriter, _ *http.Request) {
	info := proto.TLSInfo{
		TLSRequired: c.server.TLSEnabled(),
		Protocol:    "plaintext",
		Auth:        c.server.AuthMode(),
	}
	if c.server.TLSEnabled() {
		info.Fingerprint = c.server.TLSFingerprint()
		info.ServerName = ServerSNI
		info.Protocol = "tls1.3"
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(info)
}
