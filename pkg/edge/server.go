package edge

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/sipeed/picoclaw/pkg/bus"
)

// Server is the Edge API HTTP server.
// It exposes endpoints for health checks, operator messages,
// and command reception from the upstream Fleet Manager.
type Server struct {
	config Config
	bus    *bus.MessageBus
	mux    *http.ServeMux
	start  time.Time
}

// NewServer creates a new Edge API Server.
func NewServer(cfg Config) *Server {
	return NewServerWithBus(cfg, nil)
}

// NewServerWithBus attaches the HTTP handlers to the gateway's inbound queue.
func NewServerWithBus(cfg Config, inbox *bus.MessageBus) *Server {
	s := &Server{
		config: cfg,
		bus:    inbox,
		mux:    http.NewServeMux(),
		start:  time.Now(),
	}
	s.routes()
	return s
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)
	s.mux.HandleFunc("GET /api/health", s.handleHealthz)
	for _, prefix := range []string{"/api", "/api/v1"} {
		s.mux.HandleFunc("GET "+prefix+"/status", s.protected(s.handleStatus))
		s.mux.HandleFunc("POST "+prefix+"/command", s.protected(s.handleCommand))
		s.mux.HandleFunc("POST "+prefix+"/message", s.protected(s.handleMessage))
	}
}

func (s *Server) protected(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if strings.TrimSpace(s.config.APIToken) == "" {
			http.Error(w, "edge API token not configured", 503)
			return
		}
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+s.config.APIToken)) != 1 {
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", 401)
			return
		}
		next(w, r)
	}
}

// Start begins listening on the configured port.
func (s *Server) Start() error {
	host := s.config.Host
	if host == "" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, fmt.Sprint(s.config.Port))
	log.Printf("[edge] API server listening on %s (node: %s)", addr, s.config.NodeID)
	srv := &http.Server{Addr: addr, Handler: s.mux, ReadTimeout: 10 * time.Second, WriteTimeout: 15 * time.Second, IdleTimeout: 60 * time.Second}
	return srv.ListenAndServe()
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"status":  "ok",
		"agent":   "picclaw",
		"node_id": s.config.NodeID,
		"uptime":  time.Since(s.start).String(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"node_id":   s.config.NodeID,
		"node_name": s.config.NodeName,
		"status":    "running",
		"uptime":    time.Since(s.start).String(),
		"cloud":     s.config.Cloud.Endpoint,
	})
}

const (
	CommandChannel = "edge-command"
	MessageChannel = "edge-message"
	resultPath     = "/fleet/command-result"
)

type command struct {
	ID      string `json:"command_id"`
	Type    string `json:"type"`
	Payload struct {
		Action string `json:"action"`
		Params struct {
			Interval int `json:"interval"`
		} `json:"params"`
	} `json:"payload"`
	Priority string `json:"priority,omitempty"`
	Timeout  int    `json:"timeout_seconds,omitempty"`
	Callback string `json:"callback_url,omitempty"`
	deadline time.Time
}

func (c command) supported() bool {
	n := c.Payload.Params.Interval
	return c.Type == "exec" && c.Payload.Action == "increase_monitoring_frequency" && n >= 1 && n <= 86400
}

func decode(w http.ResponseWriter, r *http.Request, dst any) bool {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	return d.Decode(dst) == nil && d.Decode(new(any)) == io.EOF
}

func (s *Server) handleCommand(w http.ResponseWriter, r *http.Request) {
	var c command
	if !decode(w, r, &c) || strings.TrimSpace(c.ID) == "" || c.Timeout < 0 || c.Timeout > 86400 {
		http.Error(w, "invalid command or missing command_id", 400)
		return
	}
	if c.Callback != "" && (s.config.Cloud.Endpoint == "" || c.Callback != strings.TrimRight(s.config.Cloud.Endpoint, "/")+resultPath) {
		http.Error(w, "callback must match the configured Fleet result endpoint", 400)
		return
	}
	if !c.supported() {
		http.Error(w, "unsupported command or interval", 422)
		return
	}
	if c.Timeout == 0 {
		c.Timeout = 60
	}
	content, err := json.Marshal(c)
	if err != nil {
		http.Error(w, "invalid command", 400)
		return
	}
	msg := bus.InboundMessage{
		Channel: CommandChannel, SenderID: "fleet", ChatID: c.ID,
		SessionKey: "edge:command:" + c.ID, Content: string(content),
		Metadata: map[string]string{"command_id": c.ID, "priority": c.Priority, "received": time.Now().UTC().Format(time.RFC3339Nano)},
	}
	s.admit(w, r, msg, map[string]string{"status": "accepted", "command_id": c.ID, "command": c.Type})
}

var chatID = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,96}$`)

func (s *Server) handleMessage(w http.ResponseWriter, r *http.Request) {
	var m struct {
		Content string `json:"content"`
		Chat    string `json:"chat_id"`
	}
	if !decode(w, r, &m) || strings.TrimSpace(m.Content) == "" {
		http.Error(w, "missing content or invalid JSON", 400)
		return
	}
	if m.Chat == "" {
		m.Chat = "fleet"
	}
	if !chatID.MatchString(m.Chat) {
		http.Error(w, "invalid chat_id", 400)
		return
	}
	msg := bus.InboundMessage{
		Channel: MessageChannel, SenderID: "fleet", ChatID: m.Chat,
		Content: m.Content, SessionKey: "edge:message:" + m.Chat,
	}
	s.admit(w, r, msg, map[string]string{"status": "accepted"})
}

func (s *Server) admit(w http.ResponseWriter, r *http.Request, m bus.InboundMessage, ack map[string]string) {
	if r.Context().Err() != nil {
		http.Error(w, "request cancelled", 408)
		return
	}
	if s.bus == nil || !s.bus.TryPublishInbound(m) {
		w.Header().Set("Retry-After", "1")
		http.Error(w, "queue unavailable", 503)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_ = json.NewEncoder(w).Encode(ack)
}
