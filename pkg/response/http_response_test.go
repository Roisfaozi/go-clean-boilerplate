package response_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Roisfaozi/go-clean-boilerplate/pkg/exception"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/response"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteSuccess(t *testing.T) {
	w := httptest.NewRecorder()
	response.WriteSuccess(w, http.StatusOK, map[string]string{"foo": "bar"})

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"data":{"foo":"bar"}`)
}

func TestWriteError_Sanitizes5xxAndIncludesRequestID(t *testing.T) {
	t.Run("500 never leaks raw error text", func(t *testing.T) {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", "req-500-abc")
		rawErr := errors.New("mysql: Error 1045 (28000): Access denied for user 'root'@'10.0.0.5'")

		response.WriteError(w, http.StatusInternalServerError, rawErr, "failed to load record")

		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.NotContains(t, w.Body.String(), "Access denied")
		assert.NotContains(t, w.Body.String(), "10.0.0.5")

		var body response.WebResponseError[any]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "internal server error", body.Error)
		assert.Equal(t, "failed to load record", body.Message)
		assert.Equal(t, "INTERNAL_SERVER_ERROR", body.Code)
		assert.Equal(t, "req-500-abc", body.RequestID)
	})

	t.Run("500 sanitizes message if caller accidentally passes err.Error()", func(t *testing.T) {
		w := httptest.NewRecorder()
		rawErr := errors.New("dial tcp 10.0.0.9:6379: connection refused")

		response.WriteError(w, http.StatusServiceUnavailable, rawErr, rawErr.Error())

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.NotContains(t, w.Body.String(), "10.0.0.9")

		var body response.WebResponseError[any]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "service unavailable", body.Error)
		assert.Equal(t, "An internal error occurred", body.Message)
		assert.Equal(t, "SERVICE_UNAVAILABLE", body.Code)
	})

	t.Run("4xx preserves domain error and includes public code and request_id", func(t *testing.T) {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", "req-400-xyz")

		response.WriteError(w, http.StatusBadRequest, exception.ErrBadRequest, "invalid input")

		assert.Equal(t, http.StatusBadRequest, w.Code)
		var body response.WebResponseError[any]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, exception.ErrBadRequest.Error(), body.Error)
		assert.Equal(t, "invalid input", body.Message)
		assert.Equal(t, "BAD_REQUEST", body.Code)
		assert.Equal(t, "req-400-xyz", body.RequestID)
	})
}

func TestWriteHTTPError(t *testing.T) {
	tests := []struct {
		err        error
		wantStatus int
		wantCode   string
		wantLeak   bool
	}{
		{exception.ErrBadRequest, http.StatusBadRequest, "BAD_REQUEST", true},
		{exception.ErrUnauthorized, http.StatusUnauthorized, "UNAUTHORIZED", true},
		{exception.ErrForbidden, http.StatusForbidden, "FORBIDDEN", true},
		{exception.ErrNotFound, http.StatusNotFound, "NOT_FOUND", true},
		{exception.ErrConflict, http.StatusConflict, "CONFLICT", true},
		{exception.ErrValidationError, http.StatusUnprocessableEntity, "VALIDATION_ERROR", true},
		{exception.ErrTooManyRequests, http.StatusTooManyRequests, "TOO_MANY_REQUESTS", true},
		{errors.New("secret-db-internal-detail"), http.StatusInternalServerError, "INTERNAL_SERVER_ERROR", false},
	}

	for _, tt := range tests {
		w := httptest.NewRecorder()
		w.Header().Set("X-Request-ID", "req-map-1")
		response.WriteHTTPError(w, tt.err, "error msg")
		assert.Equal(t, tt.wantStatus, w.Code)
		assert.Contains(t, w.Body.String(), `"message":"error msg"`)

		var body response.WebResponseError[any]
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, tt.wantCode, body.Code)
		assert.Equal(t, "req-map-1", body.RequestID)
		if !tt.wantLeak {
			assert.NotContains(t, w.Body.String(), "secret-db-internal-detail")
			assert.Equal(t, "internal server error", body.Error)
		}
	}
}

func TestDecodeJSON(t *testing.T) {
	type Body struct {
		Name string `json:"name"`
	}

	// Valid with trailing whitespace
	req := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString("{\"name\":\"test\"}\n  "))
	var b Body
	err := response.DecodeJSON(req, &b, 1024)
	require.NoError(t, err)
	assert.Equal(t, "test", b.Name)

	// Two consecutive JSON objects
	reqExtra := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"name":"test"}{"name":"extra"}`))
	var bExtra Body
	err = response.DecodeJSON(reqExtra, &bExtra, 1024)
	assert.Error(t, err)

	// Trailing garbage
	reqGarbage := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"name":"test"} trailing`))
	var bGarbage Body
	err = response.DecodeJSON(reqGarbage, &bGarbage, 1024)
	assert.Error(t, err)

	// Trailing null token
	reqNull := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"name":"test"} null`))
	var bNull Body
	err = response.DecodeJSON(reqNull, &bNull, 1024)
	assert.Error(t, err)

	// Oversized body
	reqLarge := httptest.NewRequest(http.MethodPost, "/", bytes.NewBufferString(`{"name":"this payload exceeds max bytes"}`))
	var bLarge Body
	err = response.DecodeJSON(reqLarge, &bLarge, 10)
	var maxBytesErr *http.MaxBytesError
	assert.ErrorAs(t, err, &maxBytesErr)
}
