package response

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
)

// WriteJSON encodes data as JSON into http.ResponseWriter with the given status code.
func WriteJSON(w http.ResponseWriter, statusCode int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(data)
}

// WriteSuccess writes a standard successful response.
func WriteSuccess(w http.ResponseWriter, statusCode int, data any) {
	WriteJSON(w, statusCode, WebResponseSuccess[any]{
		Data: data,
	})
}

// WriteSuccessWithPaging writes a standard successful response with paging metadata.
func WriteSuccessWithPaging(w http.ResponseWriter, data any, paging *PageMetadata) {
	WriteJSON(w, http.StatusOK, WebResponseSuccess[any]{
		Data:   data,
		Paging: paging,
	})
}

func publicErrorCode(statusCode int) string {
	switch statusCode {
	case http.StatusBadRequest:
		return "BAD_REQUEST"
	case http.StatusUnauthorized:
		return "UNAUTHORIZED"
	case http.StatusForbidden:
		return "FORBIDDEN"
	case http.StatusNotFound:
		return "NOT_FOUND"
	case http.StatusConflict:
		return "CONFLICT"
	case http.StatusRequestTimeout:
		return "REQUEST_TIMEOUT"
	case http.StatusRequestEntityTooLarge:
		return "PAYLOAD_TOO_LARGE"
	case http.StatusUnprocessableEntity:
		return "VALIDATION_ERROR"
	case http.StatusTooManyRequests:
		return "TOO_MANY_REQUESTS"
	case http.StatusServiceUnavailable:
		return "SERVICE_UNAVAILABLE"
	case http.StatusInternalServerError:
		return "INTERNAL_SERVER_ERROR"
	default:
		if statusCode >= http.StatusInternalServerError {
			return "INTERNAL_SERVER_ERROR"
		}
		return "CLIENT_ERROR"
	}
}

// WriteError writes a standard error response, sanitizing 5xx errors so raw internal details are never exposed.
func WriteError(w http.ResponseWriter, statusCode int, err error, msg string) {
	requestID := ""
	if w != nil {
		requestID = w.Header().Get("X-Request-ID")
	}

	errorMsg := ""
	safeMsg := msg
	if statusCode >= http.StatusInternalServerError {
		statusText := strings.ToLower(http.StatusText(statusCode))
		if statusText == "" {
			statusText = "internal server error"
		}
		errorMsg = statusText
		if safeMsg == "" || (err != nil && safeMsg == err.Error()) {
			safeMsg = "An internal error occurred"
		}
	} else if err != nil {
		errorMsg = err.Error()
	}

	WriteJSON(w, statusCode, WebResponseError[any]{
		Error:     errorMsg,
		Message:   safeMsg,
		Code:      publicErrorCode(statusCode),
		RequestID: requestID,
	})
}

// WriteHTTPError maps domain exception sentinel errors to HTTP status codes.
func WriteHTTPError(w http.ResponseWriter, err error, message string) {
	var maxBytesErr *http.MaxBytesError
	switch {
	case errors.As(err, &maxBytesErr):
		WriteError(w, http.StatusRequestEntityTooLarge, errors.New("request body too large"), message)
	case errors.Is(err, exception.ErrBadRequest):
		WriteError(w, http.StatusBadRequest, err, message)
	case errors.Is(err, exception.ErrUnauthorized):
		WriteError(w, http.StatusUnauthorized, err, message)
	case errors.Is(err, exception.ErrForbidden):
		WriteError(w, http.StatusForbidden, err, message)
	case errors.Is(err, exception.ErrNotFound):
		WriteError(w, http.StatusNotFound, err, message)
	case errors.Is(err, exception.ErrConflict):
		WriteError(w, http.StatusConflict, err, message)
	case errors.Is(err, exception.ErrValidationError), errors.Is(err, exception.ErrUnprocessableEntity):
		WriteError(w, http.StatusUnprocessableEntity, err, message)
	case errors.Is(err, exception.ErrTooManyRequests):
		WriteError(w, http.StatusTooManyRequests, err, message)
	default:
		WriteError(w, http.StatusInternalServerError, err, message)
	}
}

// DecodeJSON decodes request JSON body into target struct, enforcing max size and no trailing tokens.
func DecodeJSON(r *http.Request, target any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = 1 << 20 // 1MB default
	}
	if r.Body == nil {
		return io.EOF
	}
	r.Body = http.MaxBytesReader(nil, r.Body, maxBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(target); err != nil {
		return err
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return errors.New("extra data after JSON payload")
	}
	return nil
}

// ReadBody reads full body bytes up to maxBytes.
func ReadBody(r *http.Request, maxBytes int64) ([]byte, error) {
	if maxBytes <= 0 {
		maxBytes = 1 << 20
	}
	return io.ReadAll(io.LimitReader(r.Body, maxBytes))
}
