// Package review is the client of klaus-gateway's team-review endpoint
// (giantswarm/klaus-gateway#273, PRD D6): POST /reviews posts an ask with an
// Approve button into a team's Slack channel, POST /notices a message without
// buttons. The gateway admits this pod's projected ServiceAccount token
// (audience klaus-gateway) through a TokenReview; the file is read per call
// because the kubelet rotates it.
//
// An ask or notice that carries an IdempotencyKey is sent with the
// Idempotency-Key header (draft-ietf-httpapi-idempotency-key-header): the
// gateway posts it once however often it is sent, so the client sends it again
// after a lost answer, and a caller that posts it again on its next run reuses
// the key.
package review

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// channelID is the shape the gateway accepts: a Slack channel ID, not a name.
var channelID = regexp.MustCompile(`^[CDG][A-Z0-9]{5,}$`)

// DefaultAudience is the projected token's audience the gateway admits by default.
const DefaultAudience = "klaus-gateway"

// ErrNotConfigured says the gateway client is off (no URL).
var ErrNotConfigured = errors.New("team-review endpoint not configured (REVIEWS_URL)")

// Config configures the client.
type Config struct {
	// BaseURL is the gateway's in-cluster URL (http://klaus-gateway.<ns>.svc:<port>).
	BaseURL string
	// TokenFile is the projected ServiceAccount token, read per request.
	TokenFile string
	// Audience is the projected token's audience, the gateway's
	// reviews.audience: the kubelet mints the token for it, get_info reports it.
	Audience string
	// DebugChannel, when set, is the Slack channel ID that receives every
	// ask and notice instead of the team's channel, the text naming that
	// channel — a test round without disturbing the teams. Empty delivers to
	// the channel the team's channel file names.
	DebugChannel string
	// HTTPClient defaults to a 15 s client.
	HTTPClient *http.Client
}

// Client posts asks and notices.
type Client struct {
	cfg  Config
	http *http.Client
	// debug is the debug channel's ID, empty without one.
	debug string
}

// New returns a client, or nil when BaseURL is empty (the endpoint is off);
// a debug channel that is not a Slack channel ID is an error.
func New(cfg Config) (*Client, error) {
	if cfg.BaseURL == "" {
		return nil, nil
	}
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	if cfg.DebugChannel != "" && !channelID.MatchString(cfg.DebugChannel) {
		return nil, fmt.Errorf("debug channel %q is not a Slack channel ID (C…): the gateway takes channel IDs", cfg.DebugChannel)
	}
	return &Client{cfg: cfg, http: hc, debug: cfg.DebugChannel}, nil
}

// DebugChannel is the debug channel as configured, empty without one.
func (c *Client) DebugChannel() string {
	if c == nil {
		return ""
	}
	return c.cfg.DebugChannel
}

// URL is the gateway's base URL, empty when the endpoint is off.
func (c *Client) URL() string {
	if c == nil {
		return ""
	}
	return c.cfg.BaseURL
}

// Audience is the projected token's audience, empty when the endpoint is off.
func (c *Client) Audience() string {
	if c == nil {
		return ""
	}
	return c.cfg.Audience
}

// sendAttempts bounds how often a request with an Idempotency-Key is sent, and
// retryWaitMax the wait between two sends.
const (
	sendAttempts = 3
	retryWaitMax = 5 * time.Second
)

// NewIdempotencyKey is the Idempotency-Key of one action, named by parts that
// are the same every time the action is posted (what it is about and why):
// the SHA-256 of the parts, hex encoded, within the gateway's 128 bytes.
func NewIdempotencyKey(parts ...string) string {
	sum := sha256.Sum256([]byte(strings.Join(parts, "\x00")))
	return hex.EncodeToString(sum[:])
}

// Approve is the tool the Approve button calls as the clicking member.
type Approve struct {
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments,omitempty"`
}

// Ask is one review request.
type Ask struct {
	Team    string  `json:"team"`
	Channel string  `json:"channel"`
	Text    string  `json:"text"`
	Link    string  `json:"link,omitempty"`
	Approve Approve `json:"approve"`
	// ChannelName is Channel's name, for the text of a redirected ask.
	ChannelName string `json:"-"`
	// IdempotencyKey, when set, makes the ask safe to send again
	// (NewIdempotencyKey).
	IdempotencyKey string `json:"-"`
}

// Notice is a message without buttons.
type Notice struct {
	Team    string `json:"team"`
	Channel string `json:"channel"`
	Text    string `json:"text"`
	Link    string `json:"link,omitempty"`
	// ChannelName is Channel's name, for the text of a redirected notice.
	ChannelName string `json:"-"`
	// IdempotencyKey, when set, makes the notice safe to send again
	// (NewIdempotencyKey).
	IdempotencyKey string `json:"-"`
}

// Posted is the gateway's 201 answer.
type Posted struct {
	ID      string `json:"id,omitempty"`
	Channel string `json:"channel"`
	TS      string `json:"ts"`
}

// Review posts an ask.
func (c *Client) Review(ctx context.Context, a Ask) (*Posted, error) {
	a.Channel, a.Text = c.route(a.Channel, a.ChannelName, a.Text)
	return c.post(ctx, "/reviews", a, a.IdempotencyKey)
}

// Notify posts a notice.
func (c *Client) Notify(ctx context.Context, n Notice) (*Posted, error) {
	n.Channel, n.Text = c.route(n.Channel, n.ChannelName, n.Text)
	return c.post(ctx, "/notices", n, n.IdempotencyKey)
}

// route is where a message goes and what it says: the channel and text as
// given, or — with a debug channel — that channel and the text closing with
// the team's channel, "(for #team-x)", so a reader tells the redirect from a
// misconfiguration.
func (c *Client) route(channel, name, text string) (string, string) {
	if c == nil || c.debug == "" {
		return channel, text
	}
	return c.debug, text + " (for #" + name + ")"
}

// post sends body to path once, or, with a key, up to sendAttempts times
// while the answer is lost or the gateway says to come back: a request still
// running under the key (409) or a store that did not answer (503).
func (c *Client) post(ctx context.Context, path string, body any, key string) (*Posted, error) {
	if c == nil {
		return nil, ErrNotConfigured
	}
	tok, err := os.ReadFile(c.cfg.TokenFile) // #nosec G304 -- operator-provided path (the projected token)
	if err != nil {
		return nil, fmt.Errorf("team-review: read the ServiceAccount token: %w", err)
	}
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	attempts := 1
	if key != "" {
		attempts = sendAttempts
	}
	for attempt := 1; ; attempt++ {
		p, wait, err := c.send(ctx, path, b, strings.TrimSpace(string(tok)), key)
		if err == nil || wait < 0 || attempt == attempts {
			return p, err
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(wait):
		}
	}
}

// send makes one request. wait is how long to wait before sending it again,
// negative when sending it again cannot change the answer.
func (c *Client) send(ctx context.Context, path string, b []byte, token, key string) (*Posted, time.Duration, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(c.cfg.BaseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, -1, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	if key != "" {
		req.Header.Set("Idempotency-Key", strconv.Quote(key))
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, time.Second, fmt.Errorf("team-review: POST %s: %w", path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusCreated {
		err := fmt.Errorf("team-review: POST %s answered %d: %s", path, resp.StatusCode, strings.TrimSpace(string(data)))
		switch resp.StatusCode {
		case http.StatusConflict, http.StatusServiceUnavailable:
			return nil, retryAfter(resp.Header.Get("Retry-After")), err
		default:
			return nil, -1, err
		}
	}
	var p Posted
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, -1, fmt.Errorf("team-review: decode answer: %w", err)
	}
	return &p, 0, nil
}

// retryAfter reads a Retry-After of delay-seconds (RFC 9110 section 10.2.3),
// one second when there is none, at most retryWaitMax.
func retryAfter(v string) time.Duration {
	secs, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil || secs < 1 {
		return time.Second
	}
	return min(time.Duration(secs)*time.Second, retryWaitMax)
}
