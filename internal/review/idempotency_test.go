package review

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
)

// sent is one request the scripted gateway took.
type sent struct {
	key  string
	body string
}

// scriptedGateway answers the statuses of script in order, 201 once it runs
// out, and records each request's Idempotency-Key and body.
func scriptedGateway(t *testing.T, script ...int) (*Client, func() []sent) {
	t.Helper()
	var mu sync.Mutex
	var got []sent
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		n := len(got)
		got = append(got, sent{key: r.Header.Get("Idempotency-Key"), body: string(b)})
		mu.Unlock()
		status := http.StatusCreated
		if n < len(script) {
			status = script[n]
		}
		if status == http.StatusConflict {
			w.Header().Set("Retry-After", "1")
		}
		w.WriteHeader(status)
		if status == http.StatusCreated {
			_, _ = io.WriteString(w, `{"id":"`+postedID+`","channel":"`+teamChannelID+`","ts":"1.2"}`)
		}
	}))
	t.Cleanup(srv.Close)
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(token), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{BaseURL: srv.URL, TokenFile: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []sent {
		mu.Lock()
		defer mu.Unlock()
		return append([]sent(nil), got...)
	}
}

// A key goes on the wire as an RFC 9651 String; without one there is no header.
func TestIdempotencyKeyHeader(t *testing.T) {
	c, got := scriptedGateway(t)
	ctx := context.Background()
	key := NewIdempotencyKey("release", "giantswarm/x", "v1.0.0")
	if _, err := c.Notify(ctx, Notice{Team: teamChannel, Channel: teamChannelID, Text: hello, IdempotencyKey: key}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Notify(ctx, Notice{Team: teamChannel, Channel: teamChannelID, Text: hello}); err != nil {
		t.Fatal(err)
	}
	if s := got(); len(s) != 2 || s[0].key != strconv.Quote(key) || s[1].key != "" {
		t.Errorf("sent: %+v", s)
	}
}

// With a key, a request still running at the gateway (409) or a store that
// did not answer (503) is sent again, the same key and body each time, until
// it is answered.
func TestWithAKeyTheRequestIsSentAgain(t *testing.T) {
	c, got := scriptedGateway(t, http.StatusConflict, http.StatusServiceUnavailable)
	key := NewIdempotencyKey("pull-request-opened", "https://example.invalid/pr/1", "ask")
	p, err := c.Review(context.Background(), Ask{Team: teamChannel, Channel: teamChannelID, Text: hello, Approve: Approve{Tool: approveTool}, IdempotencyKey: key})
	if err != nil || p.ID != postedID {
		t.Fatalf("Review: %+v %v", p, err)
	}
	s := got()
	if len(s) != 3 {
		t.Fatalf("sent %d times, want 3", len(s))
	}
	for _, r := range s[1:] {
		if r != s[0] {
			t.Errorf("a retry changed the request: %+v vs %+v", r, s[0])
		}
	}
}

// Without a key nothing is sent twice, and with one an answer that sending
// again cannot change (a refused post, another request under the key) is not.
func TestNoRetryWhereItCannotHelp(t *testing.T) {
	for name, tc := range map[string]struct {
		key    string
		status int
	}{
		"409 without a key": {"", http.StatusConflict},
		"502 with a key":    {NewIdempotencyKey("a"), http.StatusBadGateway},
		"422 with a key":    {NewIdempotencyKey("a"), http.StatusUnprocessableEntity},
		"400 with a key":    {NewIdempotencyKey("a"), http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			c, got := scriptedGateway(t, tc.status)
			if _, err := c.Notify(context.Background(), Notice{Team: teamChannel, Channel: teamChannelID, Text: hello, IdempotencyKey: tc.key}); err == nil {
				t.Fatal("no error")
			}
			if n := len(got()); n != 1 {
				t.Errorf("sent %d times, want 1", n)
			}
		})
	}
}

// A key names its action: the same parts give the same key, other parts
// another, and every key fits the gateway's 128 bytes.
func TestNewIdempotencyKey(t *testing.T) {
	a := NewIdempotencyKey("completion", "giantswarm/x", "https://run/1", hello)
	if a != NewIdempotencyKey("completion", "giantswarm/x", "https://run/1", hello) {
		t.Error("not stable")
	}
	if a == NewIdempotencyKey("completion", "giantswarm/x", "https://run/2", hello) || a == NewIdempotencyKey("completion", "giantswarm/x", "https://run/1"+hello) {
		t.Error("two actions share a key")
	}
	if len(a) != 64 {
		t.Errorf("len %d", len(a))
	}
}
