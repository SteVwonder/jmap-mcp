package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
)

const maxStdioLineBytes = 4 * 1024 * 1024 // 4 MiB

// ToolHandler handles a single MCP tools/call invocation.
// Returning an error produces a tool-level CallToolResult with isError=true.
// Returning an InvalidParamsError produces a JSON-RPC -32602 error.
type ToolHandler func(ctx context.Context, rawArgs json.RawMessage) (*CallToolResult, error)

// InvalidParamsError indicates caller-supplied arguments failed schema/parameter validation.
type InvalidParamsError struct {
	Err error
}

func (e InvalidParamsError) Error() string { return e.Err.Error() }
func (e InvalidParamsError) Unwrap() error { return e.Err }

type registeredTool struct {
	def     Tool
	handler ToolHandler
}

// Server implements a stateless MCP JSON-RPC 2.0 server supporting both stdio
// and Streamable HTTP transports.
type Server struct {
	name         string
	version      string
	instructions string
	logger       *slog.Logger

	mu        sync.RWMutex
	toolOrder []string
	tools     map[string]registeredTool
}

// ServerOptions configures an MCP Server.
type ServerOptions struct {
	Name         string
	Version      string
	Instructions string
	Logger       *slog.Logger
}

// NewServer creates a new MCP Server.
func NewServer(opts ServerOptions) *Server {
	name := opts.Name
	if name == "" {
		name = "jmap-mcp"
	}
	version := opts.Version
	if version == "" {
		version = "dev"
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return &Server{
		name:         name,
		version:      version,
		instructions: opts.Instructions,
		logger:       logger,
		tools:        make(map[string]registeredTool),
	}
}

// RegisterTool registers a named tool and its handler.
func (s *Server) RegisterTool(def Tool, handler ToolHandler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.tools[def.Name]; !exists {
		s.toolOrder = append(s.toolOrder, def.Name)
	}
	s.tools[def.Name] = registeredTool{
		def:     def,
		handler: handler,
	}
}

// HandlePayload processes a single JSON-RPC message or a JSON-RPC batch array.
// It returns the encoded response payload and a boolean indicating whether a
// response should be sent (false when the input contained only notifications).
func (s *Server) HandlePayload(ctx context.Context, payload []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(payload)
	if len(trimmed) == 0 {
		return mustMarshal(errorResponse(json.RawMessage("null"), CodeInvalidRequest, "empty request body")), true
	}

	if trimmed[0] == '[' {
		return s.handleBatch(ctx, trimmed)
	}

	var req RPCRequest
	if err := json.Unmarshal(trimmed, &req); err != nil {
		return mustMarshal(errorResponse(json.RawMessage("null"), CodeParseError, "invalid JSON")), true
	}

	resp, hasResp := s.handleRequest(ctx, req)
	if !hasResp {
		return nil, false
	}
	return mustMarshal(resp), true
}

func (s *Server) handleBatch(ctx context.Context, payload []byte) ([]byte, bool) {
	var rawMsgs []json.RawMessage
	if err := json.Unmarshal(payload, &rawMsgs); err != nil {
		return mustMarshal(errorResponse(json.RawMessage("null"), CodeParseError, "invalid JSON batch")), true
	}
	if len(rawMsgs) == 0 {
		return mustMarshal(errorResponse(json.RawMessage("null"), CodeInvalidRequest, "empty JSON-RPC batch")), true
	}

	responses := make([]RPCResponse, 0, len(rawMsgs))
	for _, raw := range rawMsgs {
		var req RPCRequest
		if err := json.Unmarshal(raw, &req); err != nil {
			responses = append(responses, errorResponse(json.RawMessage("null"), CodeInvalidRequest, "invalid request in batch"))
			continue
		}
		resp, hasResp := s.handleRequest(ctx, req)
		if hasResp {
			responses = append(responses, resp)
		}
	}
	if len(responses) == 0 {
		return nil, false
	}
	return mustMarshal(responses), true
}

func (s *Server) handleRequest(ctx context.Context, req RPCRequest) (RPCResponse, bool) {
	if req.JSONRPC != JSONRPCVersion || strings.TrimSpace(req.Method) == "" {
		if req.IsNotification() {
			return RPCResponse{}, false
		}
		return errorResponse(req.ID, CodeInvalidRequest, "invalid JSON-RPC 2.0 request"), true
	}

	// JSON-RPC notifications (no id) never elicit a response.
	if req.IsNotification() {
		s.logger.Debug("received notification", "method", req.Method)
		return RPCResponse{}, false
	}

	switch req.Method {
	case "initialize":
		return s.handleInitialize(req), true
	case "ping":
		return RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result:  map[string]any{},
		}, true
	case "tools/list":
		return s.handleToolsList(req), true
	case "tools/call":
		return s.handleToolsCall(ctx, req), true
	default:
		return errorResponse(req.ID, CodeMethodNotFound, fmt.Sprintf("method %q not found", req.Method)), true
	}
}

func (s *Server) handleInitialize(req RPCRequest) RPCResponse {
	var params InitializeParams
	if len(req.Params) > 0 {
		if err := json.Unmarshal(req.Params, &params); err != nil {
			return errorResponse(req.ID, CodeInvalidParams, "invalid initialize params")
		}
	}

	version := LatestProtocolVersion
	if _, ok := supportedProtocolVersions[params.ProtocolVersion]; ok {
		version = params.ProtocolVersion
	}

	return RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result: InitializeResult{
			ProtocolVersion: version,
			Capabilities: ServerCapabilities{
				Tools: &ToolsCapability{ListChanged: false},
			},
			ServerInfo: Implementation{
				Name:    s.name,
				Version: s.version,
			},
			Instructions: s.instructions,
		},
	}
}

func (s *Server) handleToolsList(req RPCRequest) RPCResponse {
	s.mu.RLock()
	defs := make([]Tool, 0, len(s.toolOrder))
	for _, name := range s.toolOrder {
		defs = append(defs, s.tools[name].def)
	}
	s.mu.RUnlock()

	return RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result:  ListToolsResult{Tools: defs},
	}
}

func (s *Server) handleToolsCall(ctx context.Context, req RPCRequest) RPCResponse {
	var params CallToolParams
	if len(req.Params) == 0 {
		return errorResponse(req.ID, CodeInvalidParams, "missing tools/call params")
	}
	if err := json.Unmarshal(req.Params, &params); err != nil {
		return errorResponse(req.ID, CodeInvalidParams, "invalid tools/call params")
	}
	if strings.TrimSpace(params.Name) == "" {
		return errorResponse(req.ID, CodeInvalidParams, "tool name is required")
	}

	s.mu.RLock()
	tool, ok := s.tools[params.Name]
	s.mu.RUnlock()
	if !ok {
		return errorResponse(req.ID, CodeInvalidParams, fmt.Sprintf("unknown tool %q", params.Name))
	}

	s.logger.Debug("calling tool", "tool", params.Name)
	result, err := tool.handler(ctx, params.Arguments)
	if err != nil {
		var invalidErr InvalidParamsError
		if errors.As(err, &invalidErr) {
			return errorResponse(req.ID, CodeInvalidParams, invalidErr.Error())
		}
		return RPCResponse{
			JSONRPC: JSONRPCVersion,
			ID:      req.ID,
			Result: CallToolResult{
				IsError: true,
				Content: []ContentBlock{{Type: "text", Text: err.Error()}},
			},
		}
	}

	return RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      req.ID,
		Result:  result,
	}
}

// ServeStdio serves newline-delimited JSON-RPC 2.0 messages over r and w until
// EOF or context cancellation.
func (s *Server) ServeStdio(ctx context.Context, r io.Reader, w io.Writer) error {
	br := bufio.NewReaderSize(r, 64*1024)
	var writeMu sync.Mutex

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}

		line, err := readBoundedLine(br, maxStdioLineBytes)
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(bytes.TrimSpace(line)) > 0 {
					if resp, ok := s.HandlePayload(ctx, line); ok {
						writeMu.Lock()
						_, wErr := writeLine(w, resp)
						writeMu.Unlock()
						if wErr != nil {
							return wErr
						}
					}
				}
				return nil
			}
			return err
		}

		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}

		resp, ok := s.HandlePayload(ctx, line)
		if !ok {
			continue
		}

		writeMu.Lock()
		_, wErr := writeLine(w, resp)
		writeMu.Unlock()
		if wErr != nil {
			return wErr
		}
	}
}

func readBoundedLine(r *bufio.Reader, maxBytes int) ([]byte, error) {
	var buf bytes.Buffer
	for {
		fragment, isPrefix, err := r.ReadLine()
		if len(fragment) > 0 {
			if buf.Len()+len(fragment) > maxBytes {
				return nil, fmt.Errorf("stdio message exceeds maximum size (%d bytes)", maxBytes)
			}
			buf.Write(fragment)
		}
		if err != nil {
			return buf.Bytes(), err
		}
		if !isPrefix {
			return buf.Bytes(), nil
		}
	}
}

func writeLine(w io.Writer, data []byte) (int, error) {
	out := make([]byte, len(data)+1)
	copy(out, data)
	out[len(data)] = '\n'
	return w.Write(out)
}

func errorResponse(id json.RawMessage, code int, msg string) RPCResponse {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	return RPCResponse{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: msg,
		},
	}
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		return []byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32603,"message":"internal serialization error"}}`)
	}
	return b
}
