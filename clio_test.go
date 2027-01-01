package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func TestClioChat(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer privatekey" {
			t.Error("unexpected request")
		}
		var q clioRequest
		if json.NewDecoder(r.Body).Decode(&q) != nil || q.Model != "qwen" || q.MaxTokens != 300 || len(q.Messages) != 4 ||
			q.Messages[0] != (clioMessage{"system", "research"}) || q.Messages[1] != (clioMessage{"user", "previous"}) ||
			q.Messages[2] != (clioMessage{"assistant", "first answer"}) || q.Messages[3] != (clioMessage{"user", "privateprompt"}) {
			t.Error("unexpected conversation")
		}
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"privateanswer","reasoning_content":"internal"},"finish_reason":"length"}]}`))
	}))
	defer stub.Close()
	t.Setenv("UPLINK_CLIO_BASE_URL", stub.URL+"/v1/")
	t.Setenv("UPLINK_CLIO_MODEL", "qwen")
	t.Setenv("UPLINK_CLIO_SYSTEM", "research")
	t.Setenv("UPLINK_CLIO_API_KEY", "privatekey")
	name, c, _ := fixture(t)
	client := memoryClient(t, startTestService(t, c, name))
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, tool := range list.Tools {
		names[tool.Name] = true
		if tool.Name == "clio_chat" {
			a := tool.Annotations
			if a == nil || a.ReadOnlyHint || a.IdempotentHint || a.OpenWorldHint == nil || !*a.OpenWorldHint {
				t.Fatal("unexpected Clio tool annotations")
			}
		}
	}
	for _, name := range []string{"apply_patch", "run_task", "get_task_result", "clio_chat"} {
		if !names[name] {
			t.Fatalf("missing tool %s", name)
		}
	}
	out, failed := call(t, client, "clio_chat", map[string]any{"message": "privateprompt", "max_tokens": 300, "history": []clioTurn{{"previous", "first answer"}}})
	if failed {
		t.Fatal(out)
	}
	expect(t, out, []string{"privateanswer", `"truncated":true`}, []string{"internal", "privatekey"})
	audit, err := os.ReadFile(auditFilename(c, name))
	if err != nil {
		t.Fatal(err)
	}
	expect(t, string(audit), []string{"clio_chat"}, []string{"privatekey", "privateprompt", "privateanswer", "previous"})
}

func TestClioOff(t *testing.T) {
	t.Setenv("UPLINK_CLIO_BASE_URL", "")
	name, c, _ := fixture(t)
	client := memoryClient(t, startTestService(t, c, name))
	list, err := client.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range list.Tools {
		if tool.Name == "clio_chat" {
			t.Fatal("chat enabled without opt-in")
		}
	}
}

func TestClioLimits(t *testing.T) {
	for _, base := range []string{"http://example.com/v1", "http://8.8.8.8/v1", "http://user@127.0.0.1/v1", "http://127.0.0.1/v1?key=bad", "file:///v1"} {
		if (clioEndpoint{base: base}).valid() {
			t.Errorf("accepted %s", base)
		}
	}
	e := clioEndpoint{model: "m"}
	for _, in := range []clioInput{{Message: " "}, {Message: "q", MaxTokens: 4097}, {Message: "q", History: make([]clioTurn, 9)}, {Message: strings.Repeat("x", 65536)}} {
		if _, err := e.payload(in); err == nil {
			t.Error("accepted invalid input")
		}
	}
	raw, err := e.payload(clioInput{Message: "new question"})
	var q clioRequest
	if err != nil || json.Unmarshal(raw, &q) != nil || len(q.Messages) != 1 || q.MaxTokens != 512 {
		t.Error("fresh chat defaults")
	}
}

func TestClioErrors(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirected":
			t.Error("followed redirect")
		default:
			if r.Header.Get("Authorization") == "Bearer redirect" {
				http.Redirect(w, r, "/redirected", http.StatusFound)
				return
			}
			http.Error(w, "secret diagnostic", http.StatusUnauthorized)
		}
	}))
	defer stub.Close()
	for _, key := range []string{"redirect", "bad"} {
		e := clioEndpoint{base: stub.URL + "/v1", model: "m", key: key}
		if _, err := e.chat(nil, t.Context(), clioInput{Message: "hi"}); err == nil || strings.Contains(err.Error(), "secret") {
			t.Error("error not sanitised")
		}
	}
}
