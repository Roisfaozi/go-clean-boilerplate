package config

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Roisfaozi/go-clean-boilerplate/internal/middleware"
	"github.com/Roisfaozi/go-clean-boilerplate/pkg/sse"
	ws2 "github.com/Roisfaozi/go-clean-boilerplate/pkg/ws"
	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
	"go.uber.org/fx/fxtest"
	"golang.org/x/time/rate"
)

func TestCoreFxModuleGraphValid(t *testing.T) {
	err := fx.ValidateApp(fx.Supply(&AppConfig{}), CoreFxModule)
	require.NoError(t, err)
}

func TestCoreFxModuleMissingAppConfigFails(t *testing.T) {
	err := fx.ValidateApp(CoreFxModule)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "*config.AppConfig")
}

func TestLifecycleHookStartupAndShutdownOrder(t *testing.T) {
	var events []string

	app := fxtest.New(t,
		fx.Invoke(func(lc fx.Lifecycle) {
			registerLifecycleHooks(lc, lifecycleHooks{
				StartHTTP: func(context.Context) error {
					events = append(events, "http:start")
					return nil
				},
				StopHTTP: func(context.Context) error {
					events = append(events, "http:stop")
					return nil
				},
				StartScheduler: func() {
					events = append(events, "scheduler:start")
				},
				StopScheduler: func() {
					events = append(events, "scheduler:stop")
				},
				StartProcessor: func() {
					events = append(events, "processor:start")
				},
				StopProcessor: func() {
					events = append(events, "processor:stop")
				},
				StartBroadcaster: func() {
					events = append(events, "broadcaster:start")
				},
				StopBroadcaster: func() {
					events = append(events, "broadcaster:stop")
				},
				StartWS: func() {
					events = append(events, "ws:start")
				},
				StopWS: func() {
					events = append(events, "ws:stop")
				},
				StopSSE: func() {
					events = append(events, "sse:stop")
				},
				CloseNATS: func() error {
					events = append(events, "nats:close")
					return nil
				},
				CloseRedis: func() error {
					events = append(events, "redis:close")
					return nil
				},
				CloseDB: func() error {
					events = append(events, "db:close")
					return nil
				},
				ShutdownTracer: func(context.Context) error {
					events = append(events, "tracer:shutdown")
					return nil
				},
			})
		}),
	)

	app.RequireStart()
	require.Equal(t, []string{
		"ws:start",
		"broadcaster:start",
		"processor:start",
		"scheduler:start",
		"http:start",
	}, events)

	app.RequireStop()
	require.Equal(t, []string{
		"ws:start",
		"broadcaster:start",
		"processor:start",
		"scheduler:start",
		"http:start",
		"http:stop",
		"scheduler:stop",
		"processor:stop",
		"broadcaster:stop",
		"ws:stop",
		"sse:stop",
		"nats:close",
		"redis:close",
		"db:close",
		"tracer:shutdown",
	}, events)
}

type stubTaskProcessor struct {
	startedCh chan struct{}
	onStop    func()
}

func (s *stubTaskProcessor) Start() error {
	if s.startedCh != nil {
		close(s.startedCh)
	}
	return nil
}

func (s *stubTaskProcessor) Shutdown() {
	if s.onStop != nil {
		s.onStop()
	}
}

func TestRegisterAppLifecycleWithStubApplication(t *testing.T) {
	logger := logrus.New()
	startedCh := make(chan struct{})
	var stopOrder []string

	wsManager := ws2.NewWebSocketManager(NewDefaultWebSocketConfig().ToPkgConfig(), logger, nil, nil)
	sseManager := sse.NewManager()

	application := &Application{
		Log: logger,
		TaskProcessor: &stubTaskProcessor{
			startedCh: startedCh,
			onStop: func() {
				stopOrder = append(stopOrder, "processor:stop")
			},
		},
		BroadcasterCancel: func() {
			stopOrder = append(stopOrder, "broadcaster:stop")
		},
		TracerShutdown: func(context.Context) error {
			stopOrder = append(stopOrder, "tracer:shutdown")
			return nil
		},
		wsManager:  wsManager,
		sseManager: sseManager,
	}

	fxApp := fxtest.New(t,
		fx.Supply(application, logger),
		fx.Invoke(RegisterAppLifecycle),
	)

	fxApp.RequireStart()
	<-startedCh
	fxApp.RequireStop()

	require.Equal(t, []string{
		"processor:stop",
		"broadcaster:stop",
		"tracer:shutdown",
	}, stopOrder)
}

func TestRegisterAppLifecycle_SyncBindSuccess(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	application := &Application{
		Server: &http.Server{
			Addr:    "127.0.0.1:0",
			Handler: http.NewServeMux(),
		},
		Log: logger,
	}

	fxApp := fxtest.New(t,
		fx.Supply(application, logger),
		fx.Invoke(RegisterAppLifecycle),
	)

	fxApp.RequireStart()
	fxApp.RequireStop()
}

func TestRegisterAppLifecycle_SyncBindErrorFailsStartImmediately(t *testing.T) {
	occupiedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer func() { _ = occupiedLn.Close() }()

	logger := logrus.New()
	logger.SetOutput(io.Discard)

	var processorStopped atomic.Bool
	application := &Application{
		Server: &http.Server{
			Addr:    occupiedLn.Addr().String(),
			Handler: http.NewServeMux(),
		},
		Log: logger,
		TaskProcessor: &stubTaskProcessor{
			onStop: func() {
				processorStopped.Store(true)
			},
		},
	}

	fxApp := fx.New(
		fx.NopLogger,
		fx.Supply(application, logger),
		fx.Invoke(RegisterAppLifecycle),
	)

	startCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	err = fxApp.Start(startCtx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to bind HTTP listener")
	assert.True(t, processorStopped.Load(), "earlier lifecycle hooks must be rolled back when HTTP bind fails")
}

type failingAcceptListener struct {
	addr net.Addr
	err  error
}

func (f *failingAcceptListener) Accept() (net.Conn, error) {
	return nil, f.err
}

func (f *failingAcceptListener) Close() error {
	return nil
}

func (f *failingAcceptListener) Addr() net.Addr {
	return f.addr
}

type spyShutdowner struct {
	calledCh chan struct{}
	opts     []fx.ShutdownOption
}

func (s *spyShutdowner) Shutdown(opts ...fx.ShutdownOption) error {
	s.opts = append(s.opts, opts...)
	select {
	case s.calledCh <- struct{}{}:
	default:
	}
	return nil
}

func TestRegisterAppLifecycle_UnexpectedServeExitTriggersShutdown(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	spy := &spyShutdowner{calledCh: make(chan struct{}, 1)}
	application := &Application{
		Server: &http.Server{
			Addr:    "127.0.0.1:0",
			Handler: http.NewServeMux(),
		},
		Log: logger,
	}

	fxApp := fxtest.New(t,
		fx.Invoke(func(lc fx.Lifecycle) {
			registerAppLifecycleWithListener(lc, spy, application, logger, func(context.Context, string) (net.Listener, error) {
				return &failingAcceptListener{
					addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 12345},
					err:  errors.New("simulated listener accept failure"),
				}, nil
			})
		}),
	)

	fxApp.RequireStart()

	select {
	case <-spy.calledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("expected fx.Shutdowner.Shutdown to be called after unexpected Serve exit")
	}

	fxApp.RequireStop()
}

func TestRegisterAppLifecycle_MemoryRateLimiterStartAndStop(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	memLimiter := middleware.NewIPRateLimiter(rate.Limit(5), 10)
	application := &Application{
		Log:               logger,
		memoryRateLimiter: memLimiter,
	}

	fxApp := fxtest.New(t,
		fx.Supply(application, logger),
		fx.Invoke(RegisterAppLifecycle),
	)

	fxApp.RequireStart()
	fxApp.RequireStop()

	// Stopping again after Fx OnStop must remain idempotent.
	require.NotPanics(t, func() {
		memLimiter.Stop()
	})
}

func TestProvideScheduler_HonorsConfigToggle(t *testing.T) {
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	t.Run("returns nil when disabled", func(t *testing.T) {
		cfg := &AppConfig{Worker: WorkerConfig{SchedulerEnabled: false}}
		scheduler := provideScheduler(cfg, nil, logger)
		assert.Nil(t, scheduler)
	})

	t.Run("returns registered scheduler when enabled", func(t *testing.T) {
		cfg := &AppConfig{Worker: WorkerConfig{SchedulerEnabled: true}}
		scheduler := provideScheduler(cfg, nil, logger)
		require.NotNil(t, scheduler)
	})
}
