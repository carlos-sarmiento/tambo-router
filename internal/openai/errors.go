package openai

import (
	"encoding/json"
	"net/http"
)

type ErrorResponse struct {
	Error ErrorObject `json:"error"`
}

type ErrorObject struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code"`
	Param   string `json:"param,omitempty"`
}

// UpstreamInfo names the model whose backend failed. Container names and
// backend URLs are internal and are logged, never sent to clients.
type UpstreamInfo struct {
	Model string `json:"model"`
}

type UpstreamErrorResponse struct {
	Error    ErrorObject  `json:"error"`
	Upstream UpstreamInfo `json:"upstream"`
}

func WriteError(w http.ResponseWriter, status int, typ, code, message, param string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(ErrorResponse{Error: ErrorObject{Message: message, Type: typ, Code: code, Param: param}})
}

// WriteUpstreamError reports a backend failure. reason must be a short,
// client-safe phrase such as "connection failed"; the underlying error,
// container and URL belong in the server log.
func WriteUpstreamError(w http.ResponseWriter, status int, model, reason string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(UpstreamErrorResponse{
		Error: ErrorObject{
			Message: "Upstream backend for model " + model + " is unavailable: " + reason,
			Type:    "upstream_unavailable",
			Code:    "upstream_unavailable",
			Param:   "model",
		},
		Upstream: UpstreamInfo{Model: model},
	})
}
