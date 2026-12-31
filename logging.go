package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	charmlog "charm.land/log/v2"
)

func newRequestLogger(w io.Writer) *charmlog.Logger {
	logger := charmlog.NewWithOptions(w, charmlog.Options{
		ReportTimestamp: true,
		TimeFormat:      "15:04:05",
		Prefix:          "✦ uplink",
		Level:           charmlog.InfoLevel,
	})
	logger.SetStyles(cuteLogStyles())

	return logger
}

func cuteLogStyles() *charmlog.Styles {
	styles := charmlog.DefaultStyles()
	styles.Timestamp = lipgloss.NewStyle().Foreground(lipgloss.Color("#94A3B8")).Faint(true)
	styles.Prefix = lipgloss.NewStyle().Foreground(lipgloss.Color("#F472B6")).Bold(true)
	styles.Message = lipgloss.NewStyle().Bold(true)
	styles.Key = lipgloss.NewStyle().Foreground(lipgloss.Color("#C084FC"))
	styles.Separator = lipgloss.NewStyle().Foreground(lipgloss.Color("#F9A8D4")).Faint(true)

	styles.Levels = map[charmlog.Level]lipgloss.Style{
		charmlog.DebugLevel: lipgloss.NewStyle().
			SetString("✧ DBG ").
			Bold(true).
			Padding(0, 1).
			Foreground(lipgloss.Color("#1E1B2E")).
			Background(lipgloss.Color("#C4B5FD")),
		charmlog.InfoLevel: lipgloss.NewStyle().
			SetString("✿ INFO").
			Bold(true).
			Padding(0, 1).
			Foreground(lipgloss.Color("#1E1B2E")).
			Background(lipgloss.Color("#86EFAC")),
		charmlog.WarnLevel: lipgloss.NewStyle().
			SetString("✦ WARN").
			Bold(true).
			Padding(0, 1).
			Foreground(lipgloss.Color("#1E1B2E")).
			Background(lipgloss.Color("#FDE68A")),
		charmlog.ErrorLevel: lipgloss.NewStyle().
			SetString("✕ ERR ").
			Bold(true).
			Padding(0, 1).
			Foreground(lipgloss.Color("#1E1B2E")).
			Background(lipgloss.Color("#FDA4AF")),
		charmlog.FatalLevel: lipgloss.NewStyle().
			SetString("✕ FTL ").
			Bold(true).
			Padding(0, 1).
			Foreground(lipgloss.Color("#FFF1F2")).
			Background(lipgloss.Color("#F43F5E")),
	}

	styles.Values = map[string]lipgloss.Style{
		"tool":     lipgloss.NewStyle().Foreground(lipgloss.Color("#F472B6")).Bold(true),
		"method":   lipgloss.NewStyle().Foreground(lipgloss.Color("#7DD3FC")).Bold(true),
		"rpc":      lipgloss.NewStyle().Foreground(lipgloss.Color("#C4B5FD")).Bold(true),
		"project":  lipgloss.NewStyle().Foreground(lipgloss.Color("#6EE7B7")).Bold(true),
		"path":     lipgloss.NewStyle().Foreground(lipgloss.Color("#FDBA74")),
		"status":   lipgloss.NewStyle().Foreground(lipgloss.Color("#38BDF8")).Bold(true),
		"outcome":  lipgloss.NewStyle().Foreground(lipgloss.Color("#6EE7B7")).Bold(true),
		"duration": lipgloss.NewStyle().Foreground(lipgloss.Color("#A5B4FC")),
		"reason":   lipgloss.NewStyle().Foreground(lipgloss.Color("#FB7185")).Bold(true),
		"url":      lipgloss.NewStyle().Foreground(lipgloss.Color("#7DD3FC")).Underline(true),
		"auth":     lipgloss.NewStyle().Foreground(lipgloss.Color("#F9A8D4")).Bold(true),
		"projects": lipgloss.NewStyle().Foreground(lipgloss.Color("#6EE7B7")).Bold(true),
	}

	return styles
}

type statusRecorder struct {
	http.ResponseWriter

	status      int
	wroteHeader bool
}

func (r *statusRecorder) WriteHeader(code int) {
	if !r.wroteHeader {
		r.status = code
		r.wroteHeader = true
	}

	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	if !r.wroteHeader {
		r.status = http.StatusOK
		r.wroteHeader = true
	}

	return r.ResponseWriter.Write(b)
}

func (r *statusRecorder) Flush() {
	if flusher, ok := r.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (r *statusRecorder) Unwrap() http.ResponseWriter {
	return r.ResponseWriter
}

func formatLogDuration(d time.Duration) string {
	switch {
	case d < time.Millisecond:
		return d.Round(time.Microsecond).String()
	case d < time.Second:
		return d.Round(100 * time.Microsecond).String()
	default:
		return d.Round(time.Millisecond).String()
	}
}

func boundedLogValue(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}

	return clipUTF8(s, maxLen) + "..."
}

func isSafeLogToken(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}

	for i := range len(s) {
		b := s[i]
		isAlpha := (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z')
		isDigit := b >= '0' && b <= '9'
		isPunct := b == '/' || b == '_' || b == '.' || b == '-'
		if !isAlpha && !isDigit && !isPunct {
			return false
		}
	}

	return true
}

func extractRPCMethod(payload []byte) string {
	var envelope struct {
		Method string `json:"method"`
	}

	if err := json.Unmarshal(payload, &envelope); err != nil {
		return ""
	}

	if !isSafeLogToken(envelope.Method) {
		return ""
	}

	return envelope.Method
}

func sanitizeToolName(name string) string {
	if !isSafeLogToken(name) {
		return "[invalid]"
	}

	return name
}

func (s *service) logHTTPRequest(method, path string, status int, rpcMethod, reason string, d time.Duration) {
	if s.logger == nil {
		return
	}

	fields := []any{
		"method", method,
		"path", boundedLogValue(path, 256),
		"status", status,
	}

	if rpcMethod != "" {
		fields = append(fields, "rpc", rpcMethod)
	}

	if reason != "" {
		fields = append(fields, "reason", reason)
	}

	fields = append(fields, "duration", formatLogDuration(d))

	level := charmlog.InfoLevel
	switch {
	case status >= http.StatusInternalServerError:
		level = charmlog.ErrorLevel
	case status >= http.StatusBadRequest:
		level = charmlog.WarnLevel
	}

	s.logger.Log(level, "http", fields...)
}

func (s *service) logToolRequest(tool, project, path, outcome string, d time.Duration) {
	if s.logger == nil {
		return
	}

	fields := []any{"tool", tool}
	if project != "" {
		fields = append(fields, "project", project)
	}

	if path != "" {
		fields = append(fields, "path", path)
	}

	fields = append(fields, "outcome", outcome, "duration", formatLogDuration(d))

	level := charmlog.WarnLevel
	switch outcome {
	case "ok", "truncated":
		level = charmlog.InfoLevel
	case "audit_error":
		level = charmlog.ErrorLevel
	}

	s.logger.Log(level, "tool", fields...)
}

func (s *service) logMCPRequest(method string, err error, d time.Duration) {
	if s.logger == nil {
		return
	}

	outcome := "ok"
	level := charmlog.InfoLevel
	if err != nil {
		outcome = "error"
		level = charmlog.WarnLevel
	}

	s.logger.Log(level, "mcp",
		"rpc", boundedLogValue(method, 64),
		"outcome", outcome,
		"duration", formatLogDuration(d),
	)
}

func (s *service) mcpLoggingMiddleware() mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			start := time.Now()
			res, err := next(ctx, method, req)
			if method == "tools/call" {
				if err != nil {
					toolName := "[unknown]"
					if callReq, ok := req.(*mcp.CallToolRequest); ok && callReq != nil && callReq.Params != nil {
						toolName = sanitizeToolName(callReq.Params.Name)
					}

					s.logToolRequest(toolName, "", "", "invalid", time.Since(start))
				}

				return res, err
			}

			s.logMCPRequest(method, err, time.Since(start))

			return res, err
		}
	}
}
