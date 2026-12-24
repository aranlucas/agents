package gateway

import (
	"cmp"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/aranlucas/agents/internal/agents/grocery"
	"github.com/aranlucas/agents/internal/auth"
	"github.com/aranlucas/agents/internal/auth/authtest"
	"github.com/aranlucas/agents/internal/config"
)

// verifyScript is $VERIFY_DIR/model.json: what the scripted model does next.
type verifyScript struct {
	Text  string `json:"text"`
	Calls []struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	} `json:"calls"`
	Status int `json:"status"`
}

// verifyModel answers Chat Completions and Responses requests with the script's
// tool calls, one per step since the newest user message, and then its text.
func verifyModel(w http.ResponseWriter, r *http.Request, path string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var script verifyScript
	if err := json.Unmarshal(raw, &script); err != nil {
		return err
	}
	type item struct {
		Role string `json:"role"`
		Type string `json:"type"`
	}
	var request struct {
		Model    string `json:"model"`
		Messages []item `json:"messages"`
		Input    []item `json:"input"`
	}
	if err := json.UnmarshalRead(r.Body, &request); err != nil {
		return err
	}
	step := 0
	for _, entry := range append(request.Messages, request.Input...) {
		switch {
		case entry.Role == "user":
			step = 0
		case entry.Role == "tool" || entry.Type == "function_call_output":
			step++
		}
	}
	slog.Info("model request", "path", r.URL.Path, "model", request.Model, "step", step)
	if script.Status != 0 {
		http.Error(w, "scripted model failure", script.Status)
		return nil
	}
	id := "call-" + strconv.Itoa(step)
	text := map[string]any{"role": "assistant", "content": cmp.Or(script.Text, "Done.")}
	finish := "stop"
	output := map[string]any{"type": "message", "id": "m", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": text["content"]}}}
	if step < len(script.Calls) {
		call := script.Calls[step]
		arguments, err := json.Marshal(call.Arguments)
		if err != nil {
			return err
		}
		finish = "tool_calls"
		text = map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": id, "type": "function", "function": map[string]any{"name": call.Name, "arguments": string(arguments)}}}}
		output = map[string]any{"type": "function_call", "call_id": id, "name": call.Name, "arguments": string(arguments)}
	}
	event := map[string]any{"id": "chat", "model": "scripted", "choices": []any{map[string]any{"index": 0, "delta": text, "finish_reason": finish}}}
	if r.URL.Path == "/v1/responses" {
		event = map[string]any{"type": "response.completed", "response": map[string]any{"id": "r", "status": "completed", "output": []any{output}}}
	}
	payload, err := json.Marshal(event)
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	_, err = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	return err
}

// TestVerifyServe keeps the production composition running for the verify skill
// (.agents/skills/verify). The binary cannot do this: it pins the shared auth's
// issuer, so no local token passes. Only the signing keys and the model are fake.
func TestVerifyServe(t *testing.T) {
	address, dir := os.Getenv("VERIFY_SERVE"), os.Getenv("VERIFY_DIR")
	if address == "" || dir == "" {
		t.Skip("set VERIFY_SERVE and VERIFY_DIR to serve")
	}
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := verifyModel(w, r, filepath.Join(dir, "model.json")); err != nil {
			slog.Error("scripted model", "error", err)
			http.Error(w, err.Error(), http.StatusInternalServerError)
		}
	}))
	t.Cleanup(model.Close)
	issuer := authtest.NewServer(t)
	keys, err := auth.NewKeySet(issuer.JWKSURL(), issuer.Client())
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"APP_ENV": "development", "MODEL_BASE_URL": model.URL + "/v1",
		"GROQ_API_KEY": "dummy-groq", "ZEROROUTER_API_KEY": "dummy-zerorouter",
		"DATABASE_PATH": filepath.Join(dir, "agents.db"), "AUTH_AUDIENCE": authtest.Audience,
	}
	cfg, err := config.Load(func(key string) string { return env[key] })
	if err != nil {
		t.Fatal(err)
	}
	// Config accepts only https; the Kroger toolset also allows loopback http.
	cfg.Integrations.KrogerMCPURL = cmp.Or(os.Getenv("VERIFY_KROGER_MCP_URL"), cfg.Integrations.KrogerMCPURL)
	for name, change := range map[string]map[string]any{
		"alice": {}, "bob": {},
		"alice-kroger": {"sub": "alice", "aud": grocery.KrogerEndpoint(cfg.Integrations.KrogerMCPURL), "scope": KrogerScope},
		"expired":      {"exp": time.Now().Add(-time.Hour).Unix()},
		"no-scope":     {"scope": "openid"},
	} {
		claims := authtest.Claims(name, time.Now())
		claims["iss"], claims["exp"] = cfg.Auth.Issuer, time.Now().Add(8*time.Hour).Unix()
		maps.Copy(claims, change)
		if err := os.WriteFile(filepath.Join(dir, name+".token"), []byte(issuer.Sign(t, claims)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	startup := newStartupTimer()
	handler, closeGateway, err := compose(t.Context(), cfg, keys, &startup)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(closeGateway)
	listener, err := new(net.ListenConfig).Listen(t.Context(), "tcp", address)
	if err != nil {
		t.Fatal(err)
	}
	server := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	stop, cancel := signal.NotifyContext(t.Context(), syscall.SIGINT, syscall.SIGTERM)
	defer cancel()
	go func() {
		<-stop.Done()
		_ = server.Close()
	}()
	if err := server.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
		t.Fatal(err)
	}
}
