package router

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	apiKeyMocks "github.com/Roisfaozi/go-clean-boilerplate/internal/modules/api_key/test/mocks"
	"github.com/alicebob/miniredis/v2"
	"github.com/jmoiron/sqlx"
	"github.com/nats-io/nats.go"
	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetStdHealthLive(t *testing.T) {
	h := GetStdHealthLive()

	for _, method := range []string{http.MethodGet, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			req := httptest.NewRequest(method, "/api/v1/health/live", nil)
			w := httptest.NewRecorder()
			h(w, req)

			assert.Equal(t, http.StatusOK, w.Code)
			if method == http.MethodGet {
				var body map[string]any
				require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
				assert.Equal(t, "OK", body["status"])
			}
		})
	}
}

func TestGetStdHealthReady(t *testing.T) {
	t.Run("200 when MySQL and Redis are both healthy", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing()
		mockDB.ExpectPing()

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		var body struct {
			Status  string            `json:"status"`
			Details map[string]string `json:"details"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "OK", body.Status)
		assert.Equal(t, "UP", body.Details["mysql"])
		assert.Equal(t, "UP", body.Details["redis"])

		// Verify HEAD (used by wget --spider) also returns 200.
		headReq := httptest.NewRequest(http.MethodHead, "/api/v1/health/ready", nil)
		headW := httptest.NewRecorder()
		h(headW, headReq)
		assert.Equal(t, http.StatusOK, headW.Code)

		require.NoError(t, mockDB.ExpectationsWereMet())
	})

	t.Run("503 when MySQL ping fails", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing().WillReturnError(errors.New("mysql unavailable"))

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		var body struct {
			Status  string            `json:"status"`
			Details map[string]string `json:"details"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "DEGRADED", body.Status)
		assert.Equal(t, "DOWN", body.Details["mysql"])
		assert.Equal(t, "UP", body.Details["redis"])
		require.NoError(t, mockDB.ExpectationsWereMet())
	})

	t.Run("503 when Redis ping fails", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing()

		mr := miniredis.RunT(t)
		addr := mr.Addr()
		mr.Close()

		rdb := redis.NewClient(&redis.Options{Addr: addr})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		var body struct {
			Status  string            `json:"status"`
			Details map[string]string `json:"details"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		assert.Equal(t, "DEGRADED", body.Status)
		assert.Equal(t, "UP", body.Details["mysql"])
		assert.Equal(t, "DOWN", body.Details["redis"])
		require.NoError(t, mockDB.ExpectationsWereMet())
	})

	t.Run("503 when mandatory dependencies are nil", func(t *testing.T) {
		h := GetStdHealthReady(nil, nil)

		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), `"mysql":"DOWN"`)
		assert.Contains(t, w.Body.String(), `"redis":"DOWN"`)
	})

	t.Run("200 when MySQL, Redis, and NATS are healthy", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing()

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb, stubNATSHealth{connected: true})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"nats":"UP"`)
		require.NoError(t, mockDB.ExpectationsWereMet())
	})

	t.Run("503 when NATS is disconnected", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing()

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb, stubNATSHealth{connected: false})
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h(w, req)

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), `"nats":"DOWN"`)
		require.NoError(t, mockDB.ExpectationsWereMet())
	})
}

type stubNATSHealth struct {
	connected bool
}

func (s stubNATSHealth) IsConnected() bool {
	return s.connected
}

func TestGetStdHealth_IncludesNATSWhenProvided(t *testing.T) {
	h := GetStdHealth(nil, nil, stubNATSHealth{connected: false})
	req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
	w := httptest.NewRecorder()
	h(w, req)

	assert.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), `"status":"DEGRADED"`)
	assert.Contains(t, w.Body.String(), `"nats":"DOWN"`)
}

func TestHealth_TypedNilNATSConn(t *testing.T) {
	var nilConn *nats.Conn

	t.Run("GetStdHealthReady returns 503 with nats DOWN", func(t *testing.T) {
		sqlDB, mockDB, err := sqlmock.New(sqlmock.MonitorPingsOption(true))
		require.NoError(t, err)
		defer func() { _ = sqlDB.Close() }()
		mockDB.ExpectPing()

		mr := miniredis.RunT(t)
		rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
		defer func() { _ = rdb.Close() }()

		h := GetStdHealthReady(sqlx.NewDb(sqlDB, "mysql"), rdb, nilConn)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		require.NotPanics(t, func() { h(w, req) })

		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
		assert.Contains(t, w.Body.String(), `"nats":"DOWN"`)
		require.NoError(t, mockDB.ExpectationsWereMet())
	})

	t.Run("GetStdHealth returns 200 OK without panicking", func(t *testing.T) {
		h := GetStdHealth(nil, nil, nilConn)
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		w := httptest.NewRecorder()
		require.NotPanics(t, func() { h(w, req) })

		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"status":"OK"`)
	})
}

func TestSetupStdRouter_HealthEndpointsRegistered(t *testing.T) {
	apiKeyUC := new(apiKeyMocks.MockApiKeyUseCase)
	h, cleanup := buildTestStdRouter(t, StdRouterConfig{}, apiKeyUC)
	defer cleanup()

	t.Run("GET /api/v1/health/live returns 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health/live", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"status":"OK"`)
	})

	t.Run("HEAD /api/v1/health/ready returns 503 when deps are nil", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodHead, "/api/v1/health/ready", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	})

	t.Run("GET /api/v1/health remains backward-compatible 200", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/api/v1/health", nil)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		assert.Equal(t, http.StatusOK, w.Code)
		assert.Contains(t, w.Body.String(), `"status":"OK"`)
	})
}
