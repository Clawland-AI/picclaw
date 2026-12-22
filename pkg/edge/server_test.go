package edge

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
)

const example = `{"command_id":"cmd-42","type":"exec","priority":"high","payload":{"action":"increase_monitoring_frequency","params":{"interval":30}},"timeout_seconds":60,"callback_url":"https://fleet.example/fleet/command-result"}`

func request(s *Server, path, body, token string) *httptest.ResponseRecorder {
	method := "POST"
	if body == "" {
		method = "GET"
	}
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	if token != "" {
		r.Header.Set("Authorization", "Bearer "+token)
	}
	w := httptest.NewRecorder()
	s.mux.ServeHTTP(w, r)
	return w
}

func TestAdmission(t *testing.T) {
	b := bus.NewMessageBus()
	cfg := Config{APIToken: "inbound", Cloud: CloudConfig{Endpoint: "https://fleet.example", Token: "outbound"}}
	s := NewServerWithBus(cfg, b)
	for _, tc := range []struct {
		path, body, token string
		want              int
	}{
		{"/healthz", "", "", 200}, {"/api/health", "", "", 200},
		{"/api/status", "", "", 401}, {"/api/v1/status", "", "inbound", 200},
		{"/api/command", example, "outbound", 401}, {"/api/v1/command", example, "", 401},
		{"/api/message", `{"content":"test"}`, "", 401},
		{"/api/command", example + example, "inbound", 400},
		{"/api/command", strings.Replace(example, "fleet.example", "other.example", 1), "inbound", 400},
		{"/api/command", strings.Replace(example, "30", "0", 1), "inbound", 422},
		{"/api/message", `{"content":" "}`, "inbound", 400},
		{"/api/message", `{"content":"test","chat_id":"a/b"}`, "inbound", 400},
	} {
		if got := request(s, tc.path, tc.body, tc.token).Code; got != tc.want {
			t.Fatalf("%s got %d, want %d", tc.path, got, tc.want)
		}
	}
	if request(NewServerWithBus(Config{}, b), "/api/status", "", "inbound").Code != 503 || request(NewServer(cfg), "/api/command", example, "inbound").Code != 503 {
		t.Fatal("missing configuration")
	}
	w := request(s, "/api/v1/message", `{"content":"hello","chat_id":"a"}`, "inbound")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	m, ok := b.ConsumeInbound(ctx)
	if w.Code != 202 || !ok || m.Channel != MessageChannel || m.Content != "hello" {
		t.Fatal(w.Code, m)
	}
	if w := request(s, "/api/message", "{", "inbound"); w.Code != 400 {
		t.Fatal("malformed JSON accepted")
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	rec := httptest.NewRecorder()
	s.admit(rec, httptest.NewRequestWithContext(cancelled, "POST", "/api/message", nil), bus.InboundMessage{}, nil)
	if rec.Code != 408 {
		t.Fatal("cancelled request admitted")
	}
	for i := 0; i < 100; i++ {
		if !b.TryPublishInbound(bus.InboundMessage{Content: "fill"}) {
			t.Fatal("unexpected earlier delivery")
		}
	}
	for path, body := range map[string]string{"/api/message": `{"content":"hello"}`, "/api/command": example} {
		if w := request(s, path, body, "inbound"); w.Code != 503 || w.Header().Get("Retry-After") == "" {
			t.Fatal(path, w)
		}
	}
	for i := 0; i < 100; i++ {
		if m, ok := b.ConsumeInbound(ctx); !ok || m.Content != "fill" {
			t.Fatal("bad drain")
		}
	}
	for i := 0; i < 100; i++ {
		if !b.TryPublishInbound(bus.InboundMessage{}) {
			t.Fatal("late delivery")
		}
	}
	b.Close()
	if b.TryPublishInbound(bus.InboundMessage{}) {
		t.Fatal("closed queue")
	}
}

type fixtureTransport func(*http.Request) (*http.Response, error)

func (f fixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCommandResult(t *testing.T) {
	cfg := Config{NodeID: "test-node", APIToken: "inbound", Cloud: CloudConfig{Endpoint: "https://fleet.example", Token: "outbound"}}
	b := bus.NewMessageBus()
	w := request(NewServerWithBus(cfg, b), "/api/command", example, "inbound")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	m, ok := b.ConsumeInbound(ctx)
	if !ok || w.Code != 202 || !strings.Contains(w.Body.String(), "cmd-42") || m.Metadata["command_id"] != "cmd-42" || !strings.Contains(m.Content, `"interval":30`) {
		t.Fatal(w, m)
	}
	r := NewReporter(cfg)
	defer r.Stop()
	type report struct {
		path, token string
		data        map[string]any
	}
	calls := make(chan report, 12)
	r.client.Transport = fixtureTransport(func(req *http.Request) (*http.Response, error) {
		var v map[string]any
		if err := json.NewDecoder(req.Body).Decode(&v); err != nil {
			return nil, err
		}
		calls <- report{req.URL.Path, req.Header.Get("Authorization"), v}
		return &http.Response{StatusCode: 200, Body: http.NoBody}, nil
	})
	go r.StartHeartbeat()
	next := func(path string) map[string]any {
		select {
		case got := <-calls:
			if got.path != path || got.token != "Bearer outbound" {
				t.Fatal(got)
			}
			return got.data
		case <-ctx.Done():
			t.Fatal("missing " + path)
			return nil
		}
	}
	next("/fleet/register")
	for _, status := range []string{"completed", "timeout"} {
		if status == "timeout" {
			m.Metadata["received"] = time.Now().Add(-time.Hour).Format(time.RFC3339Nano)
		}
		if err := r.QueueCommand(m); err != nil {
			t.Fatal(err)
		}
		got := next(resultPath)
		if got["command_id"] != "cmd-42" || got["node_id"] != "test-node" || got["status"] != status || (got["result"] != nil) != (status == "completed") {
			t.Fatal(got)
		}
		if ev := next("/fleet/events"); ev["type"] != "command_result" {
			t.Fatal(ev)
		}
	}
}
