package main

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/orangeboyChen/race-mcp/internal/articles"
	"github.com/orangeboyChen/race-mcp/internal/races"
)

type config struct {
	Listen, BearerToken string
	SourceEnabled       bool
	TTL                 time.Duration
	Articles            articles.Config
	Events              articles.EventConfig
}

func fromEnv(env func(string) string) (config, error) {
	c := config{Listen: strings.TrimSpace(env("LISTEN_ADDR")), BearerToken: strings.TrimSpace(env("MCP_BEARER_TOKEN")), TTL: 30 * time.Minute}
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
	if c.BearerToken == "" {
		return c, errors.New("MCP_BEARER_TOKEN is required")
	}
	var err error
	c.Articles, err = articles.FromEnv(env)
	if err != nil {
		return c, err
	}
	c.Events, err = articles.EventsFromEnv(env)
	if err == nil && c.Events.Enabled && !c.Articles.Enabled() {
		err = errors.New("MCP article events require the article feed")
	}
	return c, err
}

func handler(c config, articleStore *articles.Store, events *articles.Events) (http.Handler, *races.Service) {
	s := &races.Service{TTL: c.TTL}
	if c.SourceEnabled {
		s.Provider = &races.Calendar{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"status":"ok"}`))
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	mcpServer := races.NewMCP(s)
	if articleStore != nil {
		articles.AddTool(mcpServer, articleStore, c.Articles)
	}
	var mcpHandler http.Handler = mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return mcpServer }, &mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})
	if events != nil {
		mcpHandler = events.Wrap(mcpHandler)
	}
	expected := sha256.Sum256([]byte(c.BearerToken))
	verify := func(_ context.Context, token string, r *http.Request) (*auth.TokenInfo, error) {
		actual := sha256.Sum256([]byte(token))
		if c.BearerToken == "" || len(r.Header.Values("Authorization")) != 1 || subtle.ConstantTimeCompare(expected[:], actual[:]) != 1 {
			return nil, auth.ErrInvalidToken
		}
		return &auth.TokenInfo{UserID: "api-key"}, nil
	}
	mux.Handle("/mcp", auth.RequireBearerToken(verify, &auth.RequireBearerTokenOptions{AllowMissingExpiration: true})(mcpHandler))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		mux.ServeHTTP(w, r)
	}), s
}

func run(ctx context.Context, c config) error {
	var articleStore *articles.Store
	if c.Articles.Enabled() {
		startup, cancel := context.WithTimeout(ctx, 15*time.Second)
		store, err := articles.Open(startup, c.Articles.DatabaseURL)
		cancel()
		if err != nil {
			return err
		}
		articleStore = store
		defer store.Close()
	}
	events := articles.NewEvents(c.Events, c.Articles, articleStore, c.BearerToken, slog.Default())
	h, _ := handler(c, articleStore, events)
	listener, err := net.Listen("tcp", c.Listen)
	if err != nil {
		return errors.New("could not listen on configured address")
	}
	defer listener.Close()
	server := &http.Server{Addr: c.Listen, Handler: h, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 45 * time.Second, IdleTimeout: 60 * time.Second, MaxHeaderBytes: 32 << 10}
	if articleStore != nil {
		workerCtx, cancel := context.WithCancel(ctx)
		var workers sync.WaitGroup
		collector := articles.NewCollector(c.Articles, articleStore, slog.Default(), events)
		workers.Go(func() { collector.Run(workerCtx) })
		if events != nil {
			workers.Go(func() { events.Run(workerCtx) })
		}
		defer func() {
			cancel()
			workers.Wait()
		}()
	}
	slog.Info("race-mcp listening", "address", c.Listen, "source_enabled", c.SourceEnabled, "articles_enabled", articleStore != nil)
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
	// Wait for in-flight handlers after the listener closes.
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
