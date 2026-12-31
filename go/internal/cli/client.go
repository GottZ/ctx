package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/GottZ/ctx/internal/clientkey"
)

// maxResponseSize is the maximum number of bytes read from API responses (10 MB).
const maxResponseSize = 10 * 1024 * 1024

// keyNames are the words the refusal of a keyed request uses for the CLI
// (clientkey.Refusal).
var keyNames = clientkey.Names{Client: "the ctx CLI", BaseURL: "CTX_BASE_URL"}

// Client is the HTTP client for the context store API.
type Client struct {
	BaseURL    string
	Key        string
	HTTPClient *http.Client

	// maxResponse caps Post/Do/Get. It is a per-client PARAMETER, not an
	// inherited constant: the statusline reads at most 1 MB on a 500 ms
	// budget, the main client 10 MB (design/03 §5.6). Zero means "the 10 MB
	// default", so a bare &Client{…} literal keeps reading responses instead
	// of silently returning empty bodies.
	maxResponse int64
}

// newHTTPClient builds the transport half of a ctx-owned client. The three
// timeouts stay DIFFERENT on purpose (design/03 §5.6): 120 s carries LLM answer
// times, 5 s is the init probe budget, 500 ms is the statusline's per-prompt
// budget. Transport stays nil = http.DefaultTransport, which is what all four
// hand-written constructions used — so proxy resolution (ProxyFromEnvironment)
// and HTTP/2 negotiation are unchanged. The key is not part of it: Client.send
// attaches it per keyed request (clientkey.Transport).
//
// The response cap is NOT a field of http.Client: it belongs to whoever reads
// the body. Client carries it (maxResponse), and postIngest — which streams its
// own decode off c.HTTPClient (ingest.go) — keeps reading uncapped as before.
func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
	}
}

// NewClient creates a new API client from config.
func NewClient(cfg Config) *Client {
	return NewClientWithTimeout(cfg, 120*time.Second, maxResponseSize)
}

// NewClientWithTimeout creates an API client with an explicit call budget and
// an explicit read cap. The statusline uses it for its 500 ms / 1 MB pair; the
// cap travels with the client so moving a call onto Client cannot silently
// widen it (design/03 §5.6, third point).
func NewClientWithTimeout(cfg Config, timeout time.Duration, maxResponse int64) *Client {
	return &Client{
		BaseURL:     cfg.BaseURL,
		Key:         cfg.Key,
		HTTPClient:  newHTTPClient(timeout),
		maxResponse: maxResponse,
	}
}

// withTimeout returns a copy of c with call budget d (0 = none) and
// everything else unchanged: read cap, key, base URL and transport. c itself
// keeps its budget.
func (c *Client) withTimeout(d time.Duration) *Client {
	cp := *c
	hc := *c.HTTPClient
	hc.Timeout = d
	cp.HTTPClient = &hc
	return &cp
}

// send is how every keyed request of a Client leaves the CLI (#413): the
// request gets the key from clientkey.Transport only on the origin of
// BaseURL, and goes out through c.HTTPClient — its budget, its own transport —
// with every redirect hop held to the same origin, carrying the key only
// there. The rule is applied per call rather than at construction, so a Client
// assembled as a literal holds it too.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	kt, err := clientkey.New(c.BaseURL, c.Key, nil, keyNames)
	if err != nil {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, fmt.Errorf("CTX_BASE_URL is not a usable URL: %w", err)
	}
	return kt.Do(c.HTTPClient, req)
}

// readLimit is the byte cap this client applies to a response body.
func (c *Client) readLimit() int64 {
	if c.maxResponse <= 0 {
		return maxResponseSize
	}
	return c.maxResponse
}

// Post sends a POST request to BaseURL/endpoint with JSON body.
// BaseURL points to the API root, endpoint is e.g. "query", "store".
func (c *Client) Post(endpoint string, body any) ([]byte, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal body: %w", err)
	}

	url := strings.TrimSuffix(c.BaseURL, "/") + "/api/" + endpoint
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.send(req)
	if err != nil {
		return nil, fmt.Errorf("request to %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, c.readLimit()))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errReadResponse, err)
	}

	return respBody, nil
}

// errReadResponse marks a call that ended while its answer was read: the
// server had answered with its status and headers before (Post).
var errReadResponse = errors.New("read response")

// Do sends a request with an arbitrary method to BaseURL/path (path starts
// with "/api/…"). body may be nil. Unlike Post (endpoint-POST only), Do
// serves the REST-shaped settings/secrets surface (GET/PUT/DELETE on
// path-addressed resources). Returns body and status code — the caller
// parses the envelope (success:false ⇒ stderr + exit 1, never a silent 0).
func (c *Client) Do(method, path string, body any) ([]byte, int, error) {
	var rdr io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, 0, fmt.Errorf("marshal body: %w", err)
		}
		rdr = bytes.NewReader(data)
	}

	url := strings.TrimSuffix(c.BaseURL, "/") + path
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		return nil, 0, fmt.Errorf("create request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := c.send(req)
	if err != nil {
		return nil, 0, fmt.Errorf("request to %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, c.readLimit()))
	if err != nil {
		return nil, resp.StatusCode, fmt.Errorf("read response: %w", err)
	}
	return respBody, resp.StatusCode, nil
}

// Stream sends a POST with a JSON body to BaseURL/path and hands back the
// answer's body unread, for an answer that is read line by line and has no
// size the read cap could name. The body has no budget: an answer of any
// length ends when its server ends it, or when ctx does. The wait for the
// answer's status has one, the budget of c's other calls, so a server that
// accepts the connection and never answers does not hold the command. The
// caller closes the body. A status other than 200 is an error that carries
// the server's text.
func (c *Client) Stream(ctx context.Context, path string, body any) (io.ReadCloser, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("marshal body: %w", err)
	}
	url := strings.TrimSuffix(c.BaseURL, "/") + path
	ctx, cancel := context.WithCancelCause(ctx)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(data))
	if err != nil {
		cancel(nil)
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	// The budget ends the wait for the status and nothing after it: the
	// timer is stopped once the status is there.
	var wait *time.Timer
	if budget := c.HTTPClient.Timeout; budget > 0 {
		wait = time.AfterFunc(budget, func() {
			cancel(fmt.Errorf("no answer within %s", budget))
		})
	}
	resp, err := c.withTimeout(0).send(req)
	if wait != nil && !wait.Stop() && err == nil {
		// The budget ran out as the status arrived: the body is cut.
		_ = resp.Body.Close()
		err = context.Cause(ctx)
	}
	if err != nil {
		if cause := context.Cause(ctx); cause != nil && !errors.Is(cause, context.Canceled) {
			err = cause
		}
		cancel(nil)
		return nil, fmt.Errorf("request to %s: %w", url, err)
	}
	stream := &streamBody{ReadCloser: resp.Body, cancel: cancel}
	if resp.StatusCode != http.StatusOK {
		resp.Body = stream
		defer func() { _ = resp.Body.Close() }()
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
		var envelope struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(text, &envelope) == nil && envelope.Error != "" {
			return nil, fmt.Errorf("%s (HTTP %d)", envelope.Error, resp.StatusCode)
		}
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(text)))
	}
	return stream, nil
}

// streamBody is the body of a Stream answer, which gives up its request's
// context when it is closed.
type streamBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (b *streamBody) Close() error {
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}

// Get sends a GET request to the given path URL.
func (c *Client) Get(path string) ([]byte, error) {
	url := path
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	resp, err := c.send(req)
	if err != nil {
		return nil, fmt.Errorf("request to %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := io.ReadAll(io.LimitReader(resp.Body, c.readLimit()))
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}

	return respBody, nil
}
