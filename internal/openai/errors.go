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

type UpstreamInfo struct {
	Model     string `json:"model"`
	Container string `json:"container,omitempty"`
	URL       string `json:"url,omitempty"`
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

func WriteUpstreamError(w http.ResponseWriter, status int, model, container, upstreamURL, detail string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(UpstreamErrorResponse{
		Error: ErrorObject{
			Message: "Upstream backend for model " + model + " is unavailable: " + detail,
			Type:    "upstream_unavailable",
			Code:    "upstream_unavailable",
			Param:   "model",
		},
		Upstream: UpstreamInfo{Model: model, Container: container, URL: upstreamURL},
	})
}
