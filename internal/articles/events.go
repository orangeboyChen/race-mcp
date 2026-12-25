package articles

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const articleCreated = "article.created"

type Events struct {
	store     *Store
	binding   string
	host      string
	client    *http.Client
	logger    *slog.Logger
	accounts  []string
	retention time.Duration
}

func NewEvents(cfg EventConfig, feed Config, store *Store, bearerKey string, logger *slog.Logger) *Events {
	if !cfg.Enabled || store == nil || bearerKey == "" {
		return nil
	}
	key := sha256.Sum256([]byte(bearerKey))
	return &Events{
		store: store, binding: hex.EncodeToString(key[:]), host: cfg.host, client: webhookClient(cfg.cidrs), logger: logger,
		accounts: feed.Accounts, retention: feed.Retention,
	}
}

type subscription struct {
	id, endpoint string
	secret       []byte
}

type eventParams struct {
	Meta      map[string]json.RawMessage `json:"_meta"`
	Name      string
	Arguments map[string]json.RawMessage
	Delivery  struct{ Mode, URL, Secret string }
	TTL       *int64 `json:"ttlMs"`
	MaxAge    *int64 `json:"maxAgeMs"` // Accepted for protocol compatibility. No replay.
	Cursor    *string
}

var articleEventDefinition = json.RawMessage(`{"events":[{
	"name":"article.created",
	"description":"A new WeChat article published after subscription has readable text or article images. Pass article_id as id to list_recent_articles.",
	"delivery":["webhook"],
	"inputSchema":{"type":"object","additionalProperties":false},
	"payloadSchema":{"type":"object","properties":{
		"article_id":{"type":"string"},"account":{"type":"string"},"publisher":{"type":"string"},"publisher_id":{"type":"string"},
		"title":{"type":"string"},"published_at":{"type":"string","format":"date-time"},
		"source_url":{"type":"string"},"body_status":{"enum":["available","image_only"]}
	},"required":["article_id","account","publisher","publisher_id","title","published_at","source_url"],"additionalProperties":false}
}]}`)

type eventResponse struct {
	header http.Header
	bytes.Buffer
	status int
}

func (w *eventResponse) Header() http.Header    { return w.header }
func (w *eventResponse) WriteHeader(status int) { w.status = status }

// Wrap adapts the Relay event RPCs. The caller must apply the existing bearer
// middleware outside this wrapper. The SDK still handles discovery and tools.
func (e *Events) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token := auth.TokenInfoFromContext(r.Context())
		if r.Method != http.MethodPost || r.Header.Get("Origin") != "" || token == nil || token.UserID != "api-key" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil {
			http.Error(w, "invalid MCP request body", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		var rpc struct {
			JSONRPC    string
			Method     string
			ID, Params json.RawMessage
		}
		if json.Unmarshal(body, &rpc) != nil || rpc.JSONRPC != "2.0" || len(rpc.ID) == 0 || string(rpc.ID) == "null" {
			next.ServeHTTP(w, r)
			return
		}
		switch rpc.Method {
		case "initialize", "server/discover":
			addEventCapability(w, r, next, rpc.Method == "server/discover")
		case "events/list", "events/subscribe", "events/unsubscribe":
			media, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if media != "application/json" {
				http.Error(w, "expected application/json", http.StatusUnsupportedMediaType)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
			defer cancel()
			result, code, message := e.request(ctx, rpc.Method, rpc.Params)
			reply := map[string]any{"jsonrpc": "2.0", "id": rpc.ID}
			if code == 0 {
				reply["result"] = result
			} else {
				failure := map[string]any{"code": code, "message": message}
				if code == -32015 {
					failure["data"] = map[string]string{"reason": "challenge_failed"}
				}
				reply["error"] = failure
			}
			e.logger.Info("MCP article event negotiation", "method", rpc.Method, "rpc_code", code)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(reply)
		default:
			next.ServeHTTP(w, r)
		}
	})
}

func addEventCapability(w http.ResponseWriter, r *http.Request, next http.Handler, private bool) {
	response := &eventResponse{header: make(http.Header), status: http.StatusOK}
	next.ServeHTTP(response, r)
	raw := response.Bytes()
	var envelope, result, caps map[string]json.RawMessage
	if response.status == http.StatusOK && json.Unmarshal(raw, &envelope) == nil &&
		json.Unmarshal(envelope["result"], &result) == nil &&
		json.Unmarshal(result["capabilities"], &caps) == nil && caps != nil {
		caps["events"] = json.RawMessage("{}")
		result["capabilities"], _ = json.Marshal(caps)
		if private {
			result["cacheScope"] = json.RawMessage(`"private"`)
		}
		envelope["result"], _ = json.Marshal(result)
		raw, _ = json.Marshal(envelope)
		response.header.Del("Content-Length")
	}
	for key, values := range response.header {
		w.Header()[key] = values
	}
	w.WriteHeader(response.status)
	_, _ = w.Write(raw)
}

func (e *Events) request(ctx context.Context, method string, raw json.RawMessage) (any, int, string) {
	if method == "events/list" {
		return articleEventDefinition, 0, ""
	}
	var p eventParams
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	unsubscribe := method == "events/unsubscribe"
	if decoder.Decode(&p) != nil || p.Name != articleCreated ||
		(p.Delivery.Mode != "webhook" && !(unsubscribe && p.Delivery.Mode == "")) ||
		len(p.Arguments) != 0 || p.Cursor != nil || !e.allowedCallback(p.Delivery.URL) {
		return nil, -32602, "Invalid article event parameters or callback"
	}

	sum := sha256.Sum256([]byte(e.binding + "\x00" + articleCreated + "\x00" + p.Delivery.URL))
	sub := subscription{id: "sub_" + hex.EncodeToString(sum[:]), endpoint: p.Delivery.URL}
	if unsubscribe {
		err := e.store.db.WithContext(ctx).Where(&subscriptionRecord{ID: sub.id, Binding: e.binding}).Delete(&subscriptionRecord{}).Error
		if err != nil {
			return nil, -32603, "Subscription storage unavailable"
		}
		return struct{}{}, 0, ""
	}
	if !strings.HasPrefix(p.Delivery.Secret, "whsec_") || (p.TTL != nil && *p.TTL <= 0) {
		return nil, -32602, "Invalid signing secret or subscription lifetime"
	}
	secret, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(p.Delivery.Secret, "whsec_"))
	if err != nil || len(secret) < 24 || len(secret) > 64 {
		return nil, -32602, "Invalid signing secret or subscription lifetime"
	}
	sub.secret = secret
	var existing subscriptionRecord
	err = e.store.db.WithContext(ctx).Select("secret").Where(&subscriptionRecord{ID: sub.id, Binding: e.binding}).
		Where(clause.Gt{Column: "expires_at", Value: gorm.Expr("CURRENT_TIMESTAMP")}).Take(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return nil, -32603, "Subscription storage unavailable"
	}
	if (err != nil || !hmac.Equal(secret, existing.Secret)) && !e.verifyCallback(ctx, sub) {
		return nil, -32015, "Callback verification failed"
	}
	ttl := 24 * time.Hour
	if p.TTL != nil && *p.TTL < ttl.Milliseconds() {
		ttl = time.Duration(*p.TTL) * time.Millisecond
	}
	expires, err := e.store.refreshSubscription(ctx, e.binding, sub, ttl)
	if err != nil {
		return nil, -32603, "Subscription storage unavailable"
	}
	return map[string]any{"id": sub.id, "refreshBefore": expires.UTC(), "cursor": nil, "truncated": false}, 0, ""
}

func (e *Events) Run(ctx context.Context) {
	tick := time.NewTicker(5 * time.Second)
	defer tick.Stop()
	var nextPrune time.Time
	for ctx.Err() == nil {
		workCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
		if time.Now().After(nextPrune) {
			if err := e.prune(workCtx); err == nil {
				nextPrune = time.Now().Add(time.Hour)
			} else if ctx.Err() == nil {
				e.logger.ErrorContext(ctx, "article event cleanup will retry", "reason", databaseFailure(err))
				nextPrune = time.Now().Add(time.Minute)
			}
		}
		worked, err := e.deliver(workCtx)
		cancel()
		if err != nil && ctx.Err() == nil {
			e.logger.ErrorContext(ctx, "article delivery queue will retry", "reason", databaseFailure(err))
		}
		if worked && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
		case <-tick.C:
		}
	}
}

func (e *Events) prune(ctx context.Context) error { return e.store.pruneDeliveries(ctx) }

func (e *Events) deliver(ctx context.Context) (bool, error) {
	var worked bool
	err := e.store.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		now, err := databaseNow(tx)
		if err != nil {
			return err
		}
		item, err := nextDelivery(tx, e.binding, e.accounts, e.retention, now)
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		worked = true
		sub := subscription{id: item.Subscription.ID, endpoint: item.Subscription.CallbackURL, secret: item.Subscription.Secret}
		body, err := json.Marshal(map[string]any{
			"eventId": item.EventID, "name": articleCreated, "timestamp": item.OccurredAt.UTC(), "data": item.Payload, "cursor": nil,
		})
		if err != nil {
			return err
		}
		response, outcome := e.post(ctx, sub, item.EventID, body)
		var status int
		if response != nil {
			status = response.StatusCode
			response.Body.Close()
		}
		level := slog.LevelInfo
		if status != http.StatusGone && (status < 200 || status >= 300) && ctx.Err() == nil {
			level = slog.LevelError
		}
		e.logger.Log(ctx, level, "article callback delivery", "article_id", item.ArticleID,
			"http_status", status, "outcome", outcome, "attempt", item.Attempts+1)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if status == http.StatusGone {
			return tx.Delete(&item.Subscription).Error
		}
		retry := (status == 0 && outcome != "callback_not_allowed" && outcome != "address_rejected") ||
			status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500
		if !retry || item.Attempts >= 5 {
			return tx.Delete(&item).Error
		}
		return tx.Model(&item).UpdateColumns(map[string]any{
			"attempts": item.Attempts + 1, "next_attempt": now.Add(time.Minute << item.Attempts),
		}).Error
	})
	return worked, err
}
