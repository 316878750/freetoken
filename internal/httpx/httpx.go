// Package httpx contains small JSON and request helpers shared by the public
// and console HTTP surfaces.
package httpx

import (
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
)

// ErrorBody is the OpenAI-style error envelope used across the API.
type ErrorBody struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail is the inner error object.
type ErrorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// WriteJSON writes v as JSON with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// WriteError writes an OpenAI-style error response.
func WriteError(w http.ResponseWriter, status int, code, message string) {
	WriteJSON(w, status, ErrorBody{Error: ErrorDetail{Message: message, Type: code, Code: code}})
}

// DecodeJSON decodes a JSON request body with a size limit. It returns a
// user-facing message when the body is too large or malformed.
func DecodeJSON(w http.ResponseWriter, r *http.Request, dst any, maxBytes int64) (int, string, error) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return http.StatusRequestEntityTooLarge, "request body too large", err
		}
		if errors.Is(err, io.EOF) {
			return http.StatusBadRequest, "request body is empty", err
		}
		return http.StatusBadRequest, "request body is not valid JSON", err
	}
	return 0, "", nil
}

// ClientIP returns the caller address. X-Forwarded-For is only honored when
// the deployment explicitly opts in via trustProxy.
func ClientIP(r *http.Request, trustProxy bool) string {
	if trustProxy {
		if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
			if first := strings.TrimSpace(strings.Split(xff, ",")[0]); first != "" {
				if ip := net.ParseIP(first); ip != nil {
					return ip.String()
				}
			}
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}
