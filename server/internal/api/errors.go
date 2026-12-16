package api

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
)

// apiError 是可直接写入响应信封的结构化错误。
type apiError struct {
	status int
	detail ErrorDetail
}

func (e *apiError) Error() string { return e.detail.Message }

func newAPIError(status int, typ, code, message string, param string) *apiError {
	return &apiError{status: status, detail: detail(typ, code, message, param)}
}

func invalidRequest(message, param string) *apiError {
	return newAPIError(http.StatusBadRequest, "invalid_request_error", "invalid_request", message, param)
}

func invalidRequestCode(code, message, param string) *apiError {
	return newAPIError(http.StatusBadRequest, "invalid_request_error", code, message, param)
}

func notFound(code, message string) *apiError {
	return newAPIError(http.StatusNotFound, "invalid_request_error", code, message, "")
}

func conflict(code, message string) *apiError {
	return newAPIError(http.StatusConflict, "invalid_request_error", code, message, "")
}

// errorTypeForStatus 对齐 MinerU 的错误类型映射。
func errorTypeForStatus(status int) string {
	switch {
	case status == http.StatusUnauthorized:
		return "authentication_error"
	case status == http.StatusForbidden:
		return "permission_error"
	case status >= 400 && status < 500:
		return "invalid_request_error"
	default:
		return "api_error"
	}
}

// writeAPIError 写错误信封；非 apiError 统一 500 internal_error。
func (s *Server) writeAPIError(w http.ResponseWriter, err error) {
	var ae *apiError
	if !errors.As(err, &ae) {
		status := http.StatusInternalServerError
		ae = newAPIError(status, errorTypeForStatus(status), "internal_error", err.Error(), "")
	}
	if ae.status >= 500 {
		s.log.Error("api error", "status", ae.status, "error", ae.detail.Message)
	}
	writeJSON(w, ae.status, errorEnvelope{Error: ae.detail})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
}

func newLogger() *slog.Logger { return slog.Default() }
