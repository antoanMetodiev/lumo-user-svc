// Command server is the Go rewrite of lumo-user-svc (originally Spring
// Boot). Endpoint paths, params, status codes, and stored data all mirror
// the Java service exactly — see each internal/ package for the per-package
// notes on where behavior was intentionally preserved (including a couple
// of the original's own quirks) vs. where a Java-only implementation detail
// was replaced with a plain, equivalent statement.
package main

import (
	"context"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"lumo-user-svc/internal/admin"
	"lumo-user-svc/internal/aiassistant"
	"lumo-user-svc/internal/clerkwebhook"
	"lumo-user-svc/internal/config"
	"lumo-user-svc/internal/cors"
	"lumo-user-svc/internal/dbx"
	"lumo-user-svc/internal/errtrack"
	"lumo-user-svc/internal/friends"
	"lumo-user-svc/internal/gatewayauth"
	"lumo-user-svc/internal/heartbeat"
	"lumo-user-svc/internal/lastviewed"
	"lumo-user-svc/internal/likes"
	"lumo-user-svc/internal/metrics"
	"lumo-user-svc/internal/playlists"
	"lumo-user-svc/internal/reqlog"
	"lumo-user-svc/internal/users"
	"lumo-user-svc/internal/watching"
	"lumo-user-svc/internal/watchlist"
	"lumo-user-svc/internal/watchprogress"
)

// userScopedPaths mirrors SecurityConfig.USER_SCOPED_PATHS exactly — plus
// "/admin" (the site owner's users dashboard, internal/admin — my-app
// checks the admin before calling it) and
// "/watching", a new-feature addition with no Java original (see friends'
// own package doc comment for the precedent) and "/watch-progress".
var userScopedPaths = []string{"/user/me", "/watchlist", "/last-viewed", "/friends", "/likes", "/playlists", "/watching", "/watch-progress", "/ai-assistant", "/admin"}

// internalPaths mirrors SecurityConfig.INTERNAL_PATHS exactly.
var internalPaths = []string{"/internal"}

func main() {
	cfg := config.Load()
	defer errtrack.Init("lumo-user-svc")()

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	pool, err := dbx.Dial(ctx, cfg.DatabaseURL, cfg.DBUsername, cfg.DBPassword)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer pool.Close()

	dbx.StartKeepAlivePing(ctx, pool, log.Printf)

	shutdownMetrics, err := metrics.Start(ctx, cfg.GrafanaEnabled, cfg.GrafanaEndpoint, cfg.GrafanaAuth)
	if err != nil {
		log.Printf("metrics exporter did not start: %v", err)
		shutdownMetrics = func(context.Context) error { return nil }
	}
	defer shutdownMetrics(context.Background())

	usersRepo := users.NewRepository(pool)
	if err := usersRepo.WidenTextColumns(ctx); err != nil {
		log.Printf("users: widening text columns failed (long Clerk image URLs will still fail): %v", err)
	}
	usersSvc := users.NewService(usersRepo)

	watchlistRepo := watchlist.NewRepository(pool)
	watchlistSvc := watchlist.NewService(watchlistRepo)

	lastViewedRepo := lastviewed.NewRepository(pool)
	lastViewedSvc := lastviewed.NewService(lastViewedRepo)

	friendsRepo := friends.NewRepository(pool)
	friendsNotifier := friends.NewNotifyClient(cfg.GatewayURL, cfg.InternalSecret)
	friendsSvc := friends.NewService(friendsRepo, usersRepo, friendsNotifier)

	likesRepo := likes.NewRepository(pool)
	likesSvc := likes.NewService(likesRepo, friendsRepo)

	playlistsRepo := playlists.NewRepository(pool)
	playlistsSvc := playlists.NewService(playlistsRepo, friendsRepo)

	watchingSvc := watching.NewService(friendsRepo, usersRepo, friendsNotifier)
	go watchingSvc.StartSweeper(ctx)

	watchProgressRepo := watchprogress.NewRepository(pool)
	// Its table is new; without it only its own routes fail.
	if err := watchProgressRepo.EnsureSchema(ctx); err != nil {
		log.Printf("watch_progress table not ready: %v", err)
	}

	aiAssistantRepo := aiassistant.NewRepository(pool)
	aiAssistantSvc := aiassistant.NewService(aiAssistantRepo)

	paymentsSync := clerkwebhook.NewPaymentsSync(cfg.GatewayURL, cfg.InternalSecret)
	clerkWebhookSvc := clerkwebhook.NewService(usersRepo, paymentsSync)

	mux := http.NewServeMux()
	users.NewHandlers(usersSvc).Register(mux)
	watchlist.NewHandlers(watchlistSvc).Register(mux)
	lastviewed.NewHandlers(lastViewedSvc).Register(mux)
	likes.NewHandlers(likesSvc).Register(mux)
	friends.NewHandlers(friendsSvc).Register(mux)
	playlists.NewHandlers(playlistsSvc).Register(mux)
	watching.NewHandlers(watchingSvc).Register(mux)
	watchprogress.NewHandlers(watchProgressRepo).Register(mux)
	aiassistant.NewHandlers(aiAssistantSvc).Register(mux)
	clerkwebhook.NewHandlers(cfg.ClerkWebhookSecret, clerkWebhookSvc).Register(mux)
	heartbeat.Register(mux)
	admin.New(pool).Register(mux)

	// db-keepalive is separate from StartKeepAlivePing's twice-daily
	// in-process ticker above: that ticker only fires while this instance is
	// already running, so it can't stop the DB from idling out while Render
	// itself has the service asleep. This is a public, unauthenticated route
	// (outside userScopedPaths/internalPaths) meant to be hit by an external
	// cron so the request itself both wakes the instance and touches the DB.
	mux.HandleFunc("GET /db-keepalive", func(w http.ResponseWriter, r *http.Request) {
		pingCtx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
		defer cancel()
		var one int
		if err := pool.QueryRow(pingCtx, "SELECT 1").Scan(&one); err != nil {
			log.Printf("db-keepalive: query failed: %v", err)
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})

	// management.endpoints.web.exposure.include=health — Render's own health
	// check and any uptime monitor hit this.
	mux.HandleFunc("GET /actuator/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"UP"}`))
	})
	// Plain, non-legacy-named alias of the endpoint above -- this is what
	// lumo-api-gateway's heartbeat.StartFleetHealthPing pings on its own
	// 2-minute schedule to keep every downstream service warm on Render's
	// free tier, independent of an end user ever hitting this service.
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"UP"}`))
	})

	handler := reqlog.Middleware(
		cors.Middleware(
			gatewayauth.Middleware(cfg.InternalSecret, userScopedPaths, internalPaths)(mux),
		),
	)

	server := &http.Server{
		Addr:         ":" + cfg.Port,
		Handler:      errtrack.Middleware(handler),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 60 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	go func() {
		log.Printf("lumo-user-svc (Go) listening on :%s", cfg.Port)
		if err := server.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server error: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("graceful shutdown failed: %v", err)
	}
}
