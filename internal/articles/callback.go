package articles

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Callback policy follows Health Activity Relay. An operator may allow
// additional address ranges, including addresses used by an egress proxy.
var blockedCallbackRanges = []netip.Prefix{
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
}

var publicCallbackV6 = netip.MustParsePrefix("2000::/3")

var (
	callbackHostPattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?$`)
	errCallbackDNS      = errors.New("callback DNS lookup failed")
	errCallbackAddress  = errors.New("callback resolved to an unapproved address")
)

type EventConfig struct {
	Enabled bool
	host    string
	cidrs   []netip.Prefix
}

func EventsFromEnv(env func(string) string) (EventConfig, error) {
	var cfg EventConfig
	if raw := strings.TrimSpace(env("MCP_EVENTS_ENABLED")); raw != "" {
		v, err := strconv.ParseBool(raw)
		if err != nil {
			return cfg, errors.New("MCP_EVENTS_ENABLED must be a boolean")
		}
		cfg.Enabled = v
	}
	cfg.host = strings.TrimSpace(env("MCP_EVENTS_CALLBACK_HOST"))
	if cfg.host != "" && !validCallbackHost(cfg.host) {
		return cfg, errors.New("MCP_EVENTS_CALLBACK_HOST must be an exact HTTPS callback hostname")
	}
	cfg.Enabled = cfg.Enabled || cfg.host != ""
	if raw := strings.TrimSpace(env("MCP_EVENTS_ALLOWED_CIDRS")); raw != "" {
		for _, field := range strings.Split(raw, ",") {
			prefix, err := netip.ParsePrefix(strings.TrimSpace(field))
			if err != nil {
				return cfg, errors.New("MCP_EVENTS_ALLOWED_CIDRS must contain comma-separated CIDRs")
			}
			if prefix.Addr().Is4In6() {
				if prefix.Bits() < 96 {
					return cfg, errors.New("MCP_EVENTS_ALLOWED_CIDRS contains an ambiguous mapped IPv4 prefix")
				}
				prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
			}
			cfg.cidrs = append(cfg.cidrs, prefix.Masked())
		}
	}
	return cfg, nil
}

func validCallbackHost(host string) bool {
	if len(host) > 253 || !strings.Contains(host, ".") || !callbackHostPattern.MatchString(host) || net.ParseIP(host) != nil {
		return false
	}
	for part := range strings.SplitSeq(host, ".") {
		if len(part) == 0 || len(part) > 63 || part[0] == '-' || part[len(part)-1] == '-' {
			return false
		}
	}
	return true
}

func (e *Events) allowedCallback(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && len(raw) <= 2048 && u.Scheme == "https" && u.User == nil &&
		u.Host == u.Hostname() && validCallbackHost(u.Hostname()) && u.Path != "" &&
		!strings.Contains(raw, "#") && (e.host == "" || strings.EqualFold(u.Hostname(), e.host))
}

func allowedCallbackIP(ip netip.Addr, allowed []netip.Prefix) bool {
	ip = ip.Unmap()
	if slices.ContainsFunc(allowed, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return true
	}
	return ip.IsGlobalUnicast() && !ip.IsPrivate() && (ip.Is4() || publicCallbackV6.Contains(ip)) &&
		!slices.ContainsFunc(blockedCallbackRanges, func(p netip.Prefix) bool { return p.Contains(ip) })
}

func callbackDial(lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error), allowed []netip.Prefix) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, errCallbackAddress
		}
		ips, err := lookup(ctx, "ip", host)
		if err != nil || len(ips) == 0 {
			return nil, errCallbackDNS
		}
		for _, ip := range ips {
			if !allowedCallbackIP(ip, allowed) {
				return nil, errCallbackAddress
			}
		}
		// Dial the vetted address directly. TLS still verifies the URL hostname.
		var dialErr error
		for _, ip := range ips {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			dialErr = err
		}
		return nil, dialErr
	}
}

func webhookClient(allowed []netip.Prefix) *http.Client {
	dialer := &net.Dialer{Timeout: 5 * time.Second}
	return &http.Client{
		Transport: &http.Transport{
			DialContext:            callbackDial(net.DefaultResolver.LookupNetIP, dialer.DialContext, allowed),
			TLSHandshakeTimeout:    5 * time.Second,
			IdleConnTimeout:        30 * time.Second,
			MaxResponseHeaderBytes: 64 << 10,
		},
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func (e *Events) verifyCallback(ctx context.Context, sub subscription) bool {
	challenge := rand.Text()
	body, _ := json.Marshal(map[string]string{"type": "verification", "challenge": challenge})
	res, outcome := e.post(ctx, sub, "msg_verification_"+rand.Text(), body)
	var status int
	if res != nil {
		status = res.StatusCode
		defer res.Body.Close()
		if status >= 200 && status < 300 {
			var ack struct{ Challenge string }
			data, err := io.ReadAll(io.LimitReader(res.Body, 4097))
			if err == nil && len(data) <= 4096 && json.Unmarshal(data, &ack) == nil &&
				hmac.Equal([]byte(challenge), []byte(ack.Challenge)) {
				e.logger.Info("article callback verification", "http_status", status, "outcome", "verified")
				return true
			}
			outcome = "invalid_challenge_ack"
		}
	}
	e.logger.ErrorContext(ctx, "article callback verification failed", "http_status", status, "outcome", outcome)
	return false
}

func (e *Events) post(ctx context.Context, sub subscription, messageID string, body []byte) (*http.Response, string) {
	if !e.allowedCallback(sub.endpoint) {
		return nil, "callback_not_allowed"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, sub.endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, "invalid_request"
	}
	stamp := strconv.FormatInt(time.Now().Unix(), 10)
	mac := hmac.New(sha256.New, sub.secret)
	_, _ = io.WriteString(mac, messageID+"."+stamp+".")
	_, _ = mac.Write(body)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Webhook-Id", messageID)
	req.Header.Set("Webhook-Timestamp", stamp)
	req.Header.Set("Webhook-Signature", "v1,"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	req.Header.Set("X-MCP-Subscription-Id", sub.id)
	res, err := e.client.Do(req)
	switch {
	case errors.Is(err, errCallbackAddress):
		return nil, "address_rejected"
	case errors.Is(err, errCallbackDNS):
		return nil, "dns_error"
	case errors.Is(err, context.DeadlineExceeded):
		return nil, "timeout"
	case err != nil:
		return nil, "transport_error"
	default:
		return res, "http_response"
	}
}
