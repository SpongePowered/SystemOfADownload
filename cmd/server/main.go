package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/httplog/v3"
	"github.com/go-slog/otelslog"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/spongepowered/systemofadownload/internal/logging"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.temporal.io/sdk/client"
	"go.uber.org/fx"

	"github.com/spongepowered/systemofadownload/api"
	"github.com/spongepowered/systemofadownload/internal/app"
	"github.com/spongepowered/systemofadownload/internal/dbpool"
	"github.com/spongepowered/systemofadownload/internal/domain"
	"github.com/spongepowered/systemofadownload/internal/httpapi"
	"github.com/spongepowered/systemofadownload/internal/otelsetup"
	"github.com/spongepowered/systemofadownload/internal/repository"
)

type Config struct {
	Port             string
	DatabaseURL      string
	TemporalHostPort string
	AdminTokens      []string
	SyncTokens       []string
	IssueRepos       domain.IssueRepoAllowlist
}

func NewConfig() *Config {
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}

	dbURL := os.Getenv("DATABASE_URL")
	if dbURL == "" {
		dbURL = "postgres://postgres:password@localhost:5432/postgres?sslmode=disable" //nolint:gosec // development default
	}

	temporalHost := os.Getenv("TEMPORAL_HOST_PORT")
	if temporalHost == "" {
		temporalHost = "localhost:7233"
	}

	adminTokens := splitTokens(os.Getenv("ADMIN_API_TOKEN"))
	syncTokens := splitTokens(os.Getenv("SYNC_API_TOKEN"))

	issueRepos, issueReposSource, err := domain.ParseIssueRepoAllowlist(os.Getenv("ISSUE_REFERENCE_REPOS"))
	if err != nil {
		slog.Error("ISSUE_REFERENCE_REPOS is malformed; issue references are not returned", "error", err)
	}
	slog.Info("issue reference repositories", //nolint:gosec // operator-set, grammar-validated values logged as structured attributes
		"source", issueReposSource, "repositories", issueRepos.Entries())

	return &Config{
		Port:             port,
		DatabaseURL:      dbURL,
		TemporalHostPort: temporalHost,
		AdminTokens:      adminTokens,
		SyncTokens:       syncTokens,
		IssueRepos:       issueRepos,
	}
}

func splitTokens(raw string) []string {
	if raw == "" {
		return nil
	}
	var out []string
	for _, t := range strings.Split(raw, ",") {
		if t = strings.TrimSpace(t); t != "" {
			out = append(out, t)
		}
	}
	return out
}

func NewTemporalClient(lc fx.Lifecycle, cfg *Config) (client.Client, error) {
	c, err := client.Dial(client.Options{
		HostPort: cfg.TemporalHostPort,
	})
	if err != nil {
		return nil, fmt.Errorf("creating temporal client: %w", err)
	}

	lc.Append(fx.Hook{
		OnStop: func(ctx context.Context) error {
			c.Close()
			return nil
		},
	})
	return c, nil
}

// EnsureGitHubAuthorResolutionSchedule creates the singleton schedule at
// startup. Like createDualVersionSyncSchedules, failures are logged rather
// than fatal — the API server must not crashloop over a background schedule,
// and the next restart can retry.
func EnsureGitHubAuthorResolutionSchedule(
	lc fx.Lifecycle,
	schedules client.ScheduleClient,
) {
	ensureSchedule(lc, schedules, "GitHub author resolution", httpapi.NewGitHubAuthorResolutionScheduleOptions())
}

// EnsureGitHubIssueReferenceSchedule creates the singleton issue reference
// schedule at startup, with the same non-fatal failure handling as
// EnsureGitHubAuthorResolutionSchedule.
func EnsureGitHubIssueReferenceSchedule(
	lc fx.Lifecycle,
	schedules client.ScheduleClient,
) {
	ensureSchedule(lc, schedules, "GitHub issue reference", httpapi.NewGitHubIssueReferenceScheduleOptions())
}

func ensureSchedule(
	lc fx.Lifecycle,
	schedules client.ScheduleClient,
	name string,
	options client.ScheduleOptions, //nolint:gocritic // matches ScheduleClient.Create, which takes it by value
) {
	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			// Only the action's workflow ID is brought up to date on an
			// existing schedule: spec changes in code do not reach it.
			change, err := httpapi.EnsureSchedule(ctx, schedules, options)
			if err != nil {
				slog.ErrorContext(ctx, "failed to ensure "+name+" schedule", "error", err)
				return nil
			}
			slog.InfoContext(ctx, "ensured "+name+" schedule", "scheduleID", options.ID, "change", change)
			return nil
		},
	})
}

// EnsureVersionSyncSchedules brings every registered artifact's sync schedules
// up to date after startup. It runs in the background so that neither a slow
// Temporal nor a long artifact list can hold up, or fail, server start.
func EnsureVersionSyncSchedules(
	lc fx.Lifecycle,
	service *app.Service,
	schedules client.ScheduleClient,
) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			go func() {
				defer cancel()
				httpapi.EnsureVersionSyncSchedules(ctx, service, schedules)
			}()
			return nil
		},
		OnStop: func(context.Context) error {
			cancel()
			return nil
		},
	})
}

func NewDBPool(lc fx.Lifecycle, cfg *Config) (*pgxpool.Pool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	pool, err := dbpool.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, err
	}

	lc.Append(fx.Hook{
		OnStop: func(ctx context.Context) error {
			pool.Close()
			return nil
		},
	})

	return pool, nil
}

func NewHTTPServer(lc fx.Lifecycle, cfg *Config, handler http.Handler, s fx.Shutdowner) *http.Server {
	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	lc.Append(fx.Hook{
		OnStart: func(ctx context.Context) error {
			slog.InfoContext(ctx, "starting HTTP server", "addr", ":"+cfg.Port)
			go func() {
				if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Error("server failed", "error", err)
					_ = s.Shutdown()
				}
			}()
			return nil
		},
		OnStop: func(ctx context.Context) error {
			slog.InfoContext(ctx, "shutting down HTTP server")
			return srv.Shutdown(ctx)
		},
	})

	return srv
}

func NewOTel(lc fx.Lifecycle, logs *logging.Result) *otelsetup.Result {
	result, err := otelsetup.Setup(context.Background(), "soad-server")
	if err != nil {
		slog.Error("failed to initialize OpenTelemetry", "error", err)
		return &otelsetup.Result{
			Shutdown:       func(context.Context) error { return nil },
			MetricsHandler: http.NotFoundHandler(),
		}
	}

	// Layer OTel trace/span IDs on top of the logging handler.
	slog.SetDefault(slog.New(otelslog.NewHandler(logs.Handler)))

	lc.Append(fx.Hook{
		OnStop: func(ctx context.Context) error {
			slog.InfoContext(ctx, "shutting down OpenTelemetry")
			_ = logs.Closer.Close()
			return result.Shutdown(ctx)
		},
	})
	return result
}

func NewMux(h *httpapi.Handler, cfg *Config, otel *otelsetup.Result) http.Handler {
	middlewares := []api.StrictMiddlewareFunc{
		httpapi.AdminAuthMiddleware(httpapi.NewTokenSet(cfg.AdminTokens, cfg.SyncTokens)),
	}
	apiHandler := api.NewStrictHandler(h, middlewares)
	mux := http.NewServeMux()

	logger := slog.New(slog.NewJSONHandler(os.Stderr, nil)).
		With(slog.String("service", "soad-server"))

	handler := otelhttp.NewHandler(api.HandlerFromMux(apiHandler, mux), "soad-server")
	loggedHandler := logging.ProxyHeaders(os.Getenv("SOAD_TRUSTED_PROXIES"))(httplog.RequestLogger(logger, &httplog.Options{
		Level:             slog.LevelInfo,
		Schema:            httplog.SchemaOTEL,
		RecoverPanics:     true,
		LogRequestHeaders: []string{"User-Agent", "Referer"},
	})(handler))

	// Outer mux: /healthz and /metrics bypass tracing and request logging
	// to keep probe/scrape traffic off the observability pipelines.
	outer := http.NewServeMux()
	outer.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprintln(w, "OK")
	})
	outer.Handle("/metrics", otel.MetricsHandler)
	outer.Handle("/", loggedHandler)

	return outer
}

func main() {
	logs, err := logging.Setup()
	if err != nil {
		slog.Error("failed to initialize logging", "error", err)
		os.Exit(1)
	}

	fx.New(
		fx.WithLogger(logging.FxLogger),
		fx.StartTimeout(60*time.Second),
		fx.Supply(logs),
		fx.Provide(
			NewConfig,
			NewOTel,
			NewDBPool,
			NewTemporalClient,
			repository.NewRepository,
			func(c client.Client) httpapi.WorkflowStarter {
				return c
			},
			func(c client.Client) client.ScheduleClient {
				return c.ScheduleClient()
			},
			app.NewService,
			func(cfg *Config, service *app.Service, workflows httpapi.WorkflowStarter, schedules client.ScheduleClient) *httpapi.Handler {
				return httpapi.NewHandler(service, workflows, schedules).WithIssueRepos(cfg.IssueRepos)
			},
			NewMux,
			NewHTTPServer,
		),
		fx.Invoke(
			func(*http.Server) {},
			EnsureGitHubAuthorResolutionSchedule,
			EnsureGitHubIssueReferenceSchedule,
			EnsureVersionSyncSchedules,
		),
	).Run()
}
