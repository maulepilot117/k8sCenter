package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/kubecenter/kubecenter/internal/ai"
)

var (
	errProtocol   = errors.New("MCP protocol or review mismatch")
	errRequest    = errors.New("MCP request unavailable")
	errQuarantine = errors.New("MCP quarantine failed")
)

// MCPClient implements the reviewed, stateless read subset of MCP 2026-07-28.
// No sessions, retries, redirects, callbacks, or server-selected arguments.
type MCPClient struct {
	policy *ai.DestinationPolicy
	post   func(*http.Request, func(context.Context) error) (*http.Response, error)
}

func NewClient(policy *ai.DestinationPolicy) *MCPClient {
	return &MCPClient{policy: policy, post: policy.PostMCP}
}

func authorized(ctx context.Context, s Scope, token string) error {
	current, err := s.Authorize(ctx)
	if err != nil || ctx.Err() != nil || current != token {
		return errRequest
	}
	return nil
}

func (c *MCPClient) request(ctx context.Context, s Scope, tool Tool, token, method string, args object) (object, error) {
	params := object{"_meta": object{
		metaPrefix + "protocolVersion":    Protocol,
		metaPrefix + "clientInfo":         object{"name": "k8sCenter", "version": "1.3"},
		metaPrefix + "clientCapabilities": object{},
	}}
	if method == "tools/call" {
		params["name"] = tool.Name
		params["arguments"] = args
	}
	id := uuid.NewString()
	body, err := json.Marshal(object{"jsonrpc": "2.0", "id": id, "method": method, "params": params})
	if err != nil || authorized(ctx, s, token) != nil {
		return nil, errRequest
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tool.Endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, errRequest
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Mcp-Protocol-Version", Protocol)
	req.Header.Set("Mcp-Method", method)
	if method == "tools/call" {
		req.Header.Set("Mcp-Name", tool.Name)
	}
	resp, err := c.post(req, func(ctx context.Context) error { return authorized(ctx, s, token) })
	if err != nil {
		return nil, errRequest
	}
	raw, err := responseBody(resp)
	if err != nil {
		return nil, err
	}
	return parseResult(raw, id, tool)
}

// Invoke checks the exact server and definition under the caller's credential
// on every attempt. Authorization also runs after TLS and before disclosure.
func (c *MCPClient) Invoke(ctx context.Context, s Scope, tool Tool, args json.RawMessage) (evidence Evidence, err error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	if s.Authorize == nil || s.Quarantine == nil || s.ActorID == "" || s.SessionID == "" ||
		s.CredentialVersion <= 0 || s.CredentialVersion != tool.CredentialVersion ||
		tool.ID == "" || tool.State != "active" || tool.ServerReview == "" || tool.ToolReview == "" || tool.Reviewer == "" ||
		!slices.Contains(tool.ServerActors, s.ActorID) || !slices.Contains(tool.ToolActors, s.ActorID) ||
		!ai.SafeMCPIdentifier(tool.ServerName) || !ai.SafeMCPIdentifier(tool.ServerVersion) ||
		c.policy.ValidateMCP(tool.Endpoint) != nil {
		return Evidence{}, errRequest
	}
	d, values, err := checkedArgs(tool, args)
	if err != nil {
		return Evidence{}, err
	}
	token, err := s.Authorize(ctx)
	if err != nil || token == s.SessionID || ValidateToken(token) != nil {
		return Evidence{}, errRequest
	}
	defer func() {
		if errors.Is(err, errProtocol) {
			// A disconnected caller must not cancel a durable quarantine.
			qctx, stop := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer stop()
			if s.Quarantine(qctx) != nil {
				err = errQuarantine
			}
		}
	}()
	discovery, err := c.request(ctx, s, tool, token, "server/discover", nil)
	if err != nil {
		return Evidence{}, err
	}
	if !discovered(discovery) {
		return Evidence{}, errProtocol
	}
	list, err := c.request(ctx, s, tool, token, "tools/list", nil)
	if err != nil {
		return Evidence{}, err
	}
	if err := listed(list, d); err != nil {
		return Evidence{}, err
	}
	result, err := c.request(ctx, s, tool, token, "tools/call", values)
	if err != nil {
		return Evidence{}, err
	}
	data, err := output(result, d)
	if err != nil {
		return Evidence{}, err
	}
	if authorized(ctx, s, token) != nil {
		return Evidence{}, errRequest
	}
	return Evidence{ToolID: tool.ID, Digest: tool.Digest, Result: data}, nil
}
