// Copyright (c) Microsoft. All rights reserved.

package aguiprovider

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"net/netip"
	"strings"

	aguiEvents "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/events"
	aguiTypes "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/core/types"
	aguiSSE "github.com/ag-ui-protocol/ag-ui/sdks/community/go/pkg/encoding/sse"
	"github.com/microsoft/agent-framework-go/agent"
	"github.com/microsoft/agent-framework-go/internal/telemetry"
)

// HandlerConfig contains configuration for [NewJSONHTTPHandler].
type HandlerConfig struct {
	// Logger receives handler diagnostics. When nil, logs are discarded.
	Logger *slog.Logger

	// DisableLocalhostProtection disables automatic DNS rebinding protection.
	// By default, requests arriving via a localhost address (127.0.0.1, [::1])
	// that have a non-localhost Host header are rejected with 403 Forbidden.
	// This protects against DNS rebinding attacks regardless of whether the
	// server is listening on localhost specifically or on 0.0.0.0.
	//
	// Only disable this if you understand the security implications.
	DisableLocalhostProtection bool
}

// NewJSONHTTPHandler returns an [http.Handler] that exposes hostedAgent over
// the AG-UI protocol. The handler accepts AG-UI POSTs requests with
// Content-Type application/json and streams responses as AG-UI events over
// Server-Sent Events (SSE).
//
// On loopback connections, Host must be localhost or a loopback IP by default.
// See [HandlerConfig.DisableLocalhostProtection] for reverse proxies.
//
// Loopback is not authentication. For external access, authenticate callers,
// authorize agent and tool use, and allow only trusted hosts. The handler sets
// no CORS headers. For cross-origin browser access, configure
// [http.CrossOriginProtection] and CORS for the specific origins you trust.
//
// It panics if hostedAgent is nil.
func NewJSONHTTPHandler(hostedAgent *agent.Agent, cfg HandlerConfig) http.Handler {
	if hostedAgent == nil {
		panic("agent is required")
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	writer := aguiSSE.NewSSEWriter().WithLogger(cfg.Logger)

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		telemetry.MarkUsed(telemetry.FeatureHostingAGUI)
		if !cfg.DisableLocalhostProtection {
			local, _ := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
			if local != nil && isLoopbackHost(local.String()) && !isLoopbackHost(r.Host) {
				http.Error(w, "loopback connection requires a loopback Host", http.StatusForbidden)
				return
			}
		}
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		// Ensure the request has the correct Content-Type for JSON.
		// Ignore the error from ParseMediaType, since we only care if it's "application/json".
		if mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mediaType != "application/json" {
			http.Error(w, "Content-Type must be application/json", http.StatusUnsupportedMediaType)
			return
		}

		input, err := decodeInput(r)
		if err != nil {
			http.Error(w, "invalid input", http.StatusBadRequest)
			return
		}

		threadID := input.ThreadID
		if threadID == "" {
			threadID = aguiEvents.GenerateThreadID()
		}
		runID := input.RunID
		if runID == "" {
			runID = aguiEvents.GenerateRunID()
		}

		messagesIn, err := toAgentMessages(input.Messages)
		if err != nil {
			http.Error(w, "invalid messages", http.StatusBadRequest)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache,no-store")
		w.Header().Set("Pragma", "no-cache")

		var runOptions []agent.Option
		for _, t := range toDeclarationTools(input.Tools) {
			runOptions = append(runOptions, agent.WithTool(t))
		}
		updates := hostedAgent.Run(r.Context(), messagesIn, runOptions...)
		updatesSeq := iter.Seq2[*agent.ResponseUpdate, error](updates)
		events := updatesToAGUIEvents(r.Context(), updatesSeq, threadID, runID, toClientToolNames(input.Tools))

		if err := streamEvents(r.Context(), w, writer, events); err != nil {
			// Response has already started as SSE, so we cannot switch to http.Error here.
			cfg.Logger.ErrorContext(r.Context(), "agui stream failed", "error", err)
		}
	})
}

func isLoopbackHost(authority string) bool {
	host, _, err := net.SplitHostPort(authority)
	if err != nil {
		host = strings.Trim(authority, "[]")
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}

func baseMediaType(value string) string {
	mediaType, _, err := mime.ParseMediaType(value)
	if err != nil {
		return ""
	}
	return mediaType
}

func decodeInput(r *http.Request) (*aguiTypes.RunAgentInput, error) {
	if r == nil || r.Body == nil {
		return nil, errors.New("request body is required")
	}
	defer func() { _ = r.Body.Close() }()

	var input aguiTypes.RunAgentInput
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&input); err != nil {
		return nil, err
	}
	return &input, nil
}

func streamEvents(
	ctx context.Context,
	w http.ResponseWriter,
	writer *aguiSSE.SSEWriter,
	events iter.Seq2[aguiEvents.Event, error],
) error {
	for evt, err := range events {
		if err != nil {
			// updatesToAGUIEvents yields a proper RUN_ERROR terminal event
			// (carrying the runID) alongside the error on every failure path.
			// Prefer emitting that so consumers see a standard RUN_ERROR frame;
			// WriteErrorEvent would instead write a non-standard CUSTOM event
			// with no runID that the AG-UI client accumulator silently drops.
			var writeErr error
			if evt != nil {
				writeErr = writer.WriteEvent(ctx, w, evt)
			} else {
				writeErr = writer.WriteErrorEvent(ctx, w, err, "")
			}
			// Return the original agent error, but also surface any failure to
			// deliver the terminal frame (e.g. client disconnect/broken pipe)
			// so stream delivery failures are not silently dropped. This mirrors
			// the non-error path below, which returns WriteEvent errors.
			return errors.Join(err, writeErr)
		}
		if evt == nil {
			continue
		}
		if writeErr := writer.WriteEvent(ctx, w, evt); writeErr != nil {
			return writeErr
		}
	}
	return nil
}
