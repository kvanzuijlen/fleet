package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/kvanzuijlen/fleet/internal/config"
	"github.com/kvanzuijlen/fleet/internal/daemon"
	"github.com/kvanzuijlen/fleet/internal/version"
)

// NewHTTPHandler returns an http.Handler implementing MCP Streamable HTTP (POST /mcp)
// backed by the same tool registry, profile scoping, and a shared transport manager as the stdio MCP server.
// Clients may pass an optional `X-Fleet-Profile` header or `?profile=<name>` query parameter.
func NewHTTPHandler(cfg *config.Config, opts Options) (http.Handler, error) {
	if opts.TransportManager == nil {
		opts.TransportManager = daemon.NewTransportManager(cfg)
	}
	if _, err := NewServerWithOptions(cfg, opts, bytes.NewReader(nil), io.Discard); err != nil {
		return nil, err
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name":            "fleet",
				"version":         version.Version,
				"transport":       "streamable-http",
				"protocolVersion": protocolVersion,
			})
			return
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
			return
		case http.MethodPost:
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}

		body, err := io.ReadAll(io.LimitReader(r.Body, 8*1024*1024))
		if err != nil {
			http.Error(w, "read body: "+err.Error(), http.StatusBadRequest)
			return
		}
		var msg rpcMessage
		if err := json.Unmarshal(bytes.TrimSpace(body), &msg); err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(rpcMessage{
				JSONRPC: "2.0",
				Error:   &rpcError{Code: -32700, Message: "parse error: " + err.Error()},
			})
			return
		}

		reqOpts := opts
		if hdrProfile := strings.TrimSpace(r.Header.Get("X-Fleet-Profile")); hdrProfile != "" && reqOpts.Profile == "" {
			reqOpts.Profile = hdrProfile
		} else if qProfile := strings.TrimSpace(r.URL.Query().Get("profile")); qProfile != "" && reqOpts.Profile == "" {
			reqOpts.Profile = qProfile
		}

		activeCfg := cfg
		if reqOpts.ConfigPath != "" {
			if fresh, loadErr := config.Load(reqOpts.ConfigPath); loadErr == nil {
				activeCfg = fresh
			}
		}

		var outBuf bytes.Buffer
		srv, err := NewServerWithOptions(activeCfg, reqOpts, bytes.NewReader(nil), &outBuf)
		if err != nil {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(rpcMessage{
				JSONRPC: "2.0",
				ID:      msg.ID,
				Error:   &rpcError{Code: -32602, Message: err.Error()},
			})
			return
		}

		srv.handleIncoming(r.Context(), msg)

		// Notifications (no id) produce no JSON-RPC body -> return 202 Accepted.
		respBytes := bytes.TrimSpace(outBuf.Bytes())
		if len(respBytes) == 0 {
			w.WriteHeader(http.StatusAccepted)
			return
		}

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(append(respBytes, '\n'))
	}), nil
}
