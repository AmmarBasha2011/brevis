package ingestcall_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"brevis.sh/brevis/internal/infrastructure/ingestcall"
)

func TestTheGatewayListIsReadByGateway(t *testing.T) {
	c, err := ingestcall.New("edge=http://gateway:8080, other=https://gw.internal/base\n", "k")
	if err != nil {
		t.Fatal(err)
	}
	if !c.Configured("edge") || !c.Configured("other") || c.Configured("ghost") {
		t.Error("the list was not read by gateway")
	}
	if (*ingestcall.Client)(nil).Configured("edge") {
		t.Error("no client reaches a gateway")
	}
	for name, list := range map[string]string{
		"no name":             "=http://gateway:8080",
		"no address":          "edge",
		"not http":            "edge=ftp://gateway",
		"a credential inside": "edge=http://user:pass@gateway:8080",
		"listed twice":        "edge=http://a:1,edge=http://b:1",
	} {
		if _, err := ingestcall.New(list, "k"); err == nil || strings.Contains(err.Error(), "pass") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func events(raw ...string) []json.RawMessage {
	out := make([]json.RawMessage, len(raw))
	for i, r := range raw {
		out[i] = json.RawMessage(r)
	}
	return out
}

// THE BODY IS THE STREAM'S FORMAT: one object, an array, or a line each.
func TestTheBodyIsWrittenInTheStreamsFormat(t *testing.T) {
	two := events(`{"id": 1, "note": "a\nb"}`, `{"id":2}`)
	for format, want := range map[string]struct{ body, kind string }{
		"array":  {`[{"id":1,"note":"a\nb"},{"id":2}]`, "application/json"},
		"ndjson": {`{"id":1,"note":"a\nb"}` + "\n" + `{"id":2}` + "\n", "application/x-ndjson"},
	} {
		body, kind, err := ingestcall.Body(format, two)
		if err != nil || string(body) != want.body || kind != want.kind {
			t.Errorf("%s: %s (%s), %v", format, body, kind, err)
		}
	}
	if body, kind, err := ingestcall.Body("json", two[1:]); err != nil || string(body) != `{"id":2}` || kind != "application/json" {
		t.Errorf("json: %s (%s), %v", body, kind, err)
	}
	if _, _, err := ingestcall.Body("json", two); err == nil {
		t.Error("a json stream took two events in one request")
	}
	if _, _, err := ingestcall.Body("csv", two); err == nil {
		t.Error("an unknown format was written")
	}
}

// A send goes to the stream's path with the key, and the gateway's answer
// comes back as it gave it: the counts of a 202, or its refusal and how long
// to wait.
func TestASendPostsWithTheKeyAndReadsTheAnswer(t *testing.T) {
	var got *http.Request
	var sent string
	status := http.StatusAccepted
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		body, _ := io.ReadAll(r.Body)
		sent = string(body)
		if status != http.StatusAccepted {
			w.Header().Set("Retry-After", "3")
			http.Error(w, "this stream's buffer is full", status)
			return
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"accepted":1,"rejected":[{"index":1,"reason":"no event_id"}],"archived":1}`))
	}))
	defer srv.Close()
	c, err := ingestcall.New("edge="+srv.URL+"/base/", "engine-key")
	if err != nil {
		t.Fatal(err)
	}
	a, err := c.Send(context.Background(), "edge", "/v1/clicks", "array", events(`{"event_id":"a"}`, `{}`))
	if err != nil {
		t.Fatal(err)
	}
	if got.Method != http.MethodPost || got.URL.Path != "/base/v1/clicks" || got.Header.Get("Authorization") != "Bearer engine-key" ||
		sent != `[{"event_id":"a"},{}]` {
		t.Errorf("the gateway got %s %s, %q, %s", got.Method, got.URL.Path, got.Header.Get("Authorization"), sent)
	}
	if a.Status != 202 || a.Accepted != 1 || a.Archived != 1 || !strings.Contains(string(a.Rejected), "no event_id") || a.Error != "" {
		t.Errorf("answer = %+v", a)
	}

	status = http.StatusServiceUnavailable
	a, err = c.Send(context.Background(), "edge", "/v1/clicks", "array", events(`{"event_id":"a"}`))
	if err != nil || a.Status != 503 || a.RetryAfter != 3 || a.Error != "this stream's buffer is full" {
		t.Errorf("a full buffer = %+v, %v", a, err)
	}

	if _, err := c.Send(context.Background(), "ghost", "/v1/clicks", "array", events(`{}`)); !errors.Is(err, ingestcall.ErrNotConfigured) {
		t.Errorf("a gateway with no address: %v", err)
	}
	srv.Close()
	if _, err := c.Send(context.Background(), "edge", "/v1/clicks", "array", events(`{}`)); !errors.Is(err, ingestcall.ErrUnreachable) {
		t.Errorf("a gateway that is down: %v", err)
	}
}

// A redirect is not followed: it would carry the key wherever it pointed.
func TestASendDoesNotFollowARedirect(t *testing.T) {
	var elsewhere bool
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { elsewhere = true }))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c, _ := ingestcall.New("edge="+srv.URL, "engine-key")
	a, err := c.Send(context.Background(), "edge", "/v1/clicks", "json", events(`{}`))
	if err != nil || a.Status != http.StatusTemporaryRedirect || elsewhere {
		t.Errorf("answer %+v, %v; followed: %v", a, err, elsewhere)
	}
}
