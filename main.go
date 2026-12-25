package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/mcpoauth"
	"github.com/orangeboyChen/race-mcp/internal/mcpsidecar"
	"github.com/orangeboyChen/race-mcp/internal/races"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

type config struct {
	Listen, Origin, Database string
	Auth                     mcpoauth.Config
	Sidecar                  mcpsidecar.Config
	SourceEnabled            bool
	TTL                      time.Duration
}

func fromEnv(env func(string) string) (config, error) {
	c := config{Listen: strings.TrimSpace(env("LISTEN_ADDR")), Origin: strings.TrimSpace(env("MCP_PUBLIC_ORIGIN")), Database: strings.TrimSpace(env("DATABASE_URL")), Auth: mcpoauth.FromEnv(env), TTL: 30 * time.Minute}
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if raw := env("SOURCE_ENABLED"); raw != "" {
		v, e := strconv.ParseBool(raw)
		if e != nil {
			return c, errors.New("SOURCE_ENABLED must be a boolean")
		}
		c.SourceEnabled = v
	}
	if raw := env("CACHE_TTL"); raw != "" {
		v, err := time.ParseDuration(raw)
		if err != nil {
			return c, errors.New("invalid CACHE_TTL")
		}
		c.TTL = v
	}
	if c.TTL < 5*time.Minute {
		return c, errors.New("CACHE_TTL must be at least 5m")
	}
	var err error
	c.Sidecar, err = mcpsidecar.FromEnv(env)
	if err != nil {
		return c, err
	}
	if c.Sidecar.Enabled() {
		if err := c.Sidecar.CheckKey(c.Auth.BearerToken); err != nil {
			return c, err
		}
		if c.Auth.Enabled() {
			return c, errors.New("remove native OAUTH_* settings in sidecar mode")
		}
	} else if err := c.Auth.Validate(c.Origin); err != nil {
		return c, err
	}
	if c.Auth.Enabled() && c.Database == "" {
		return c, errors.New("OAuth requires DATABASE_URL")
	}
	return c, nil
}

func handler(c config, db *gorm.DB) (http.Handler, *races.Service) {
	s := &races.Service{TTL: c.TTL}
	if c.SourceEnabled {
		s.Provider = &races.Calendar{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if db != nil {
			ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
			defer cancel()
			sqlDB, err := db.DB()
			if err != nil || sqlDB.PingContext(ctx) != nil {
				http.Error(w, "database unavailable", 503)
				return
			}
		}
		w.WriteHeader(204)
	})
	mcpServer := races.NewMCP(s)
	mcpHandler := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	if c.Sidecar.Enabled() {
		mux.Handle("/mcp", c.Sidecar.Protect(c.Auth.BearerToken, mcpHandler))
	} else {
		c.Auth.Mount(mux, c.Origin, db, mcpHandler)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	}), s
}

func run(ctx context.Context, c config) error {
	var db *gorm.DB
	if c.Auth.Enabled() {
		var err error
		db, err = gorm.Open(postgres.Open(c.Database), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
		if err != nil {
			return errors.New("could not connect to PostgreSQL")
		}
		sqlDB, err := db.DB()
		if err != nil {
			return errors.New("could not initialize PostgreSQL pool")
		}
		defer sqlDB.Close()
		sqlDB.SetMaxOpenConns(10)
		sqlDB.SetMaxIdleConns(2)
		sqlDB.SetConnMaxLifetime(30 * time.Minute)
		startup, cancel := context.WithTimeout(ctx, 20*time.Second)
		defer cancel()
		if db.WithContext(startup).AutoMigrate(&mcpoauth.Grant{}) != nil {
			return errors.New("could not initialize database schema")
		}
	}
	h, _ := handler(c, db)
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return errors.New("could not listen on configured address")
	}
	defer listener.Close()
	server := &http.Server{Addr: c.Listen, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	slog.Info("race-mcp listening", "address", c.Listen, "source_enabled", c.SourceEnabled, "oauth_enabled", c.Auth.Enabled())
	return serve(ctx, server, listener)
}

func serve(ctx context.Context, server *http.Server, listener net.Listener) error {
	stopped := make(chan struct{})
	shutdownDone := make(chan struct{})
	defer close(stopped)
	go func() {
		defer close(shutdownDone)
		select {
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if server.Shutdown(shutdown) != nil {
				_ = server.Close()
			}
		case <-stopped:
		}
	}()
	if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errors.New("HTTP server failed")
	}
	// Serve returns as soon as the listener closes. Wait for in-flight handlers
	// before run's database cleanup executes.
	<-shutdownDone
	return nil
}

func main() {
	c, err := fromEnv(os.Getenv)
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	if err = run(ctx, c); err != nil {
		slog.Error("server stopped", "error", err)
		os.Exit(1)
	}
}
