// Package ingestcall sends events to a published gateway stream on behalf of
// an MCP tool: the engine as one more producer.
//
// It reaches ONLY the gateways the operator listed (BREVIS_GATEWAY_URLS),
// never an address a manifest carries: a manifest is published by whoever
// holds a publish token, and the engine's key must not follow one to a host
// of their choosing.
package ingestcall

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// timeout bounds one send; the gateway answers once the events are buffered.
const timeout = 15 * time.Second

// maxAnswer bounds what is read of the gateway's answer: a count and a list
// of refusals, or a sentence.
const maxAnswer = 64 << 10

// The three formats a stream declares.
const (
	FormatJSON   = "json"
	FormatArray  = "array"
	FormatNDJSON = "ndjson"
)

var (
	// ErrNotConfigured is a gateway BREVIS_GATEWAY_URLS does not name.
	ErrNotConfigured = errors.New("no address is configured for that gateway")
	ErrUnbuilt       = errors.New("the request could not be built")
	ErrUnreachable   = errors.New("the gateway could not be reached")
	ErrUnreadable    = errors.New("the gateway's answer could not be read")
)

// Client posts to the gateways it has an address for, with one key.
type Client struct {
	urls map[string]*url.URL
	key  string
	http *http.Client
}

// New reads BREVIS_GATEWAY_URLS (`gateway=url` pairs, by comma or line) and
// the key the gateways accept. An empty list is a client that reaches none.
func New(list, key string) (*Client, error) {
	c := &Client{urls: map[string]*url.URL{}, key: key, http: &http.Client{
		Timeout: timeout,
		// A redirect would carry the key to wherever the answer pointed.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
	for i, part := range strings.FieldsFunc(list, func(r rune) bool { return r == ',' || r == '\n' }) {
		gateway, raw, found := strings.Cut(strings.TrimSpace(part), "=")
		gateway = strings.TrimSpace(gateway)
		where := fmt.Sprintf("BREVIS_GATEWAY_URLS, entry %d", i+1)
		if !found || gateway == "" {
			return nil, fmt.Errorf("%s: not gateway=url", where)
		}
		u, err := url.Parse(strings.TrimSpace(raw))
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%s: the address is not an http(s) URL", where)
		}
		if u.User != nil {
			return nil, fmt.Errorf("%s: the address carries a credential; the key goes in BREVIS_GATEWAY_KEY", where)
		}
		if _, twice := c.urls[gateway]; twice {
			return nil, fmt.Errorf("%s: %s is listed twice", where, gateway)
		}
		c.urls[gateway] = u
	}
	return c, nil
}

// Configured says whether the client has an address for the gateway.
func (c *Client) Configured(gateway string) bool {
	if c == nil {
		return false
	}
	_, ok := c.urls[gateway]
	return ok
}

// Answer is what the gateway said. Status is its own: 202 with the counts,
// or a refusal with its sentence in Error.
type Answer struct {
	Status   int
	Accepted int
	// Rejected is the gateway's list of events it refused, as it wrote it.
	Rejected json.RawMessage
	Archived int
	// RetryAfter is the seconds a 503 asked the caller to wait; 0 is none.
	RetryAfter int
	Error      string
}

// Body is the events as a stream of that format reads them: one object, an
// array, or a line each. json takes exactly one event.
func Body(format string, events []json.RawMessage) ([]byte, string, error) {
	switch format {
	case FormatJSON, "":
		if len(events) != 1 {
			return nil, "", fmt.Errorf("a json stream takes one event per request, not %d", len(events))
		}
		return events[0], "application/json", nil
	case FormatArray:
		body, err := json.Marshal(events)
		return body, "application/json", err
	case FormatNDJSON:
		var b bytes.Buffer
		for _, e := range events {
			// An event is one line: compacted, so a newline inside it is
			// only ever inside a string, escaped.
			if err := json.Compact(&b, e); err != nil {
				return nil, "", err
			}
			b.WriteByte('\n')
		}
		return b.Bytes(), "application/x-ndjson", nil
	}
	return nil, "", fmt.Errorf("unknown stream format %q", format)
}

// Send posts the events to the stream at path. A refusal by the gateway is
// an Answer, not an error: the error is for a send that got no answer.
func (c *Client) Send(ctx context.Context, gateway, path, format string, events []json.RawMessage) (Answer, error) {
	base, ok := c.urls[gateway]
	if !ok {
		return Answer{}, ErrNotConfigured
	}
	body, contentType, err := Body(format, events)
	if err != nil {
		return Answer{}, ErrUnbuilt
	}
	u := *base
	u.Path = strings.TrimSuffix(base.Path, "/") + path
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.String(), bytes.NewReader(body))
	if err != nil {
		return Answer{}, ErrUnbuilt
	}
	req.Header.Set("Content-Type", contentType)
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return Answer{}, ErrUnreachable
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxAnswer))
	if err != nil {
		return Answer{}, ErrUnreadable
	}
	a := Answer{Status: resp.StatusCode}
	if resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusOK {
		var counts struct {
			Accepted int             `json:"accepted"`
			Rejected json.RawMessage `json:"rejected"`
			Archived int             `json:"archived"`
		}
		if json.Unmarshal(raw, &counts) != nil {
			return Answer{}, ErrUnreadable
		}
		a.Accepted, a.Rejected, a.Archived = counts.Accepted, counts.Rejected, counts.Archived
		return a, nil
	}
	if n, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && n > 0 {
		a.RetryAfter = n
	}
	// The gateway refuses in a sentence; one line of it is enough.
	a.Error = strings.TrimSpace(string(raw))
	if len(a.Error) > 500 {
		a.Error = a.Error[:500]
	}
	if a.Error == "" {
		a.Error = http.StatusText(resp.StatusCode)
	}
	return a, nil
}
