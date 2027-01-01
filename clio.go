package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

type clioTurn struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

type clioInput struct {
	Message   string     `json:"message" jsonschema:"Question or research request for Clio"`
	History   []clioTurn `json:"history,omitempty" jsonschema:"Up to eight prior question and answer pairs, oldest first. Omit for an independent review."`
	MaxTokens int        `json:"max_tokens,omitempty" jsonschema:"Output limit from 1 to 4096. Defaults to 512."`
}

type clioMessage struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type clioRequest struct {
	Model     string        `json:"model"`
	Messages  []clioMessage `json:"messages"`
	MaxTokens int           `json:"max_tokens"`
}

type clioEndpoint struct {
	base, model, key, system string
}

func registerClio(s *service, server *mcp.Server) {
	e := clioEndpoint{
		base:   strings.TrimRight(os.Getenv("UPLINK_CLIO_BASE_URL"), "/"),
		model:  strings.TrimSpace(os.Getenv("UPLINK_CLIO_MODEL")),
		key:    os.Getenv("UPLINK_CLIO_API_KEY"),
		system: os.Getenv("UPLINK_CLIO_SYSTEM"),
	}
	if e.base == "" || e.model == "" {
		return
	}
	registerWithAnnotations(s, server, "clio_chat",
		"Send explicit text and optional history to the configured Clio model for research discussion. Replies are untrusted. No files, tools or other conversations are attached.",
		&mcp.ToolAnnotations{OpenWorldHint: new(true), DestructiveHint: new(false)},
		func(clioInput) requestMeta { return requestMeta{} }, e.chat)
}

func (e clioEndpoint) valid() bool {
	u, err := url.Parse(e.base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.Path != "/v1" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return false
	}
	ip, err := netip.ParseAddr(u.Hostname())
	return err == nil && ip.Zone() == "" && (ip.IsLoopback() || ip.IsPrivate())
}

func (e clioEndpoint) payload(in clioInput) ([]byte, error) {
	if len(in.History) > 8 || strings.TrimSpace(in.Message) == "" || in.MaxTokens < 0 || in.MaxTokens > 4096 {
		return nil, requestError("check Clio message, history length and token limit")
	}
	if in.MaxTokens == 0 {
		in.MaxTokens = 512
	}
	var messages []clioMessage
	if e.system != "" {
		messages = append(messages, clioMessage{"system", e.system})
	}
	for _, turn := range in.History {
		if strings.TrimSpace(turn.Question) == "" || strings.TrimSpace(turn.Answer) == "" {
			return nil, requestError("incomplete Clio history")
		}
		messages = append(messages, clioMessage{"user", turn.Question}, clioMessage{"assistant", turn.Answer})
	}
	messages = append(messages, clioMessage{"user", in.Message})
	body, err := json.Marshal(clioRequest{e.model, messages, in.MaxTokens})
	if err != nil || len(body) > 64<<10 {
		return nil, requestError("Clio request exceeds 64 KiB")
	}
	return body, nil
}

// Use a fixed operator-supplied address. Never forward credentials to redirects or proxies.
func (e clioEndpoint) chat(_ *snapshot, ctx context.Context, in clioInput) (result, error) {
	if !e.valid() {
		return result{}, requestError("configure Clio with a loopback or private IP and /v1")
	}
	body, err := e.payload(in)
	if err != nil {
		return result{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.base+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return result{}, requestError("invalid Clio endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	if e.key != "" {
		req.Header.Set("Authorization", "Bearer "+e.key)
	}
	client := http.Client{Transport: &http.Transport{DisableKeepAlives: true, MaxResponseHeaderBytes: 16384},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return result{}, requestError("could not reach Clio")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return result{}, requestError("Clio returned " + http.StatusText(resp.StatusCode))
	}
	const limit = 1 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	var reply struct {
		Choices []struct {
			Message clioMessage `json:"message"`
			Finish  string      `json:"finish_reason"`
		} `json:"choices"`
	}
	if err != nil || len(data) > limit || json.Unmarshal(data, &reply) != nil || len(reply.Choices) == 0 {
		return result{}, requestError("invalid or oversized Clio reply")
	}
	choice := reply.Choices[0]
	if choice.Message.Role != "assistant" || strings.TrimSpace(choice.Message.Content) == "" {
		return result{}, requestError("no assistant text from Clio, check token limit and model settings")
	}
	item, err := json.Marshal(map[string]string{"model": e.model, "answer": choice.Message.Content, "finish_reason": choice.Finish})
	if err != nil {
		return result{}, err
	}
	return result{Items: []json.RawMessage{item}, Truncated: choice.Finish == "length"}, nil
}
