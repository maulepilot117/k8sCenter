package mcp

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"mime"
	"net/http"
	"slices"
	"strings"
)

const (
	maxResponse = 128 << 10
	metaPrefix  = "io.modelcontextprotocol/"
)

// This profile accepts one final SSE message, including multiline data and
// keepalive comments. Never resume a stream or act on server notifications.
func sseMessage(raw []byte) ([]byte, error) {
	raw = bytes.ReplaceAll(raw, []byte("\r\n"), []byte("\n"))
	if bytes.IndexByte(raw, '\r') >= 0 {
		return nil, errProtocol
	}
	var data bytes.Buffer
	var done, event bool
	for line := range bytes.SplitSeq(raw, []byte("\n")) {
		if len(line) == 0 {
			if data.Len() > 0 {
				done = true
			}
			continue
		}
		if line[0] == ':' {
			continue
		}
		if done {
			return nil, errProtocol
		}
		key, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			return nil, errProtocol
		}
		value = bytes.TrimPrefix(value, []byte(" "))
		switch string(key) {
		case "event":
			if event || string(value) != "message" {
				return nil, errProtocol
			}
			event = true
		case "data":
			data.Write(value)
			data.WriteByte('\n')
		default:
			return nil, errProtocol
		}
	}
	if !done || !bytes.HasSuffix(raw, []byte("\n\n")) {
		return nil, errProtocol
	}
	return data.Bytes(), nil
}

func responseBody(resp *http.Response) ([]byte, error) {
	defer resp.Body.Close()
	// An HTTP denial may be specific to this credential or request. Ignore
	// its headers and body entirely, including any suggested session reset.
	if resp.StatusCode != http.StatusOK {
		return nil, errRequest
	}
	if len(resp.Header.Values("Mcp-Session-Id")) != 0 || len(resp.Header.Values("Mcp-Protocol-Version")) > 1 ||
		(len(resp.Header.Values("Mcp-Protocol-Version")) == 1 && resp.Header.Get("Mcp-Protocol-Version") != Protocol) {
		return nil, errProtocol
	}
	if len(resp.Header.Values("Content-Type")) != 1 || len(resp.Header.Values("Content-Encoding")) != 0 || resp.ContentLength > maxResponse {
		return nil, errProtocol
	}
	kind, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || (len(params) > 0 && (len(params) != 1 || !strings.EqualFold(params["charset"], "utf-8"))) {
		return nil, errProtocol
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return nil, errRequest
	}
	if len(raw) > maxResponse || len(resp.Trailer) != 0 {
		return nil, errProtocol
	}
	switch kind {
	case "application/json":
		return raw, nil
	case "text/event-stream":
		return sseMessage(raw)
	default:
		return nil, errProtocol
	}
}

func onlyKeys(o object, keys ...string) bool {
	for key := range o {
		if !slices.Contains(keys, key) {
			return false
		}
	}
	return true
}

func parseResult(raw []byte, id string, tool Tool) (object, error) {
	msg, err := decodeObject(raw)
	if err != nil || msg["jsonrpc"] != "2.0" {
		return nil, errProtocol
	}
	if rpcErr, ok := msg["error"].(object); ok {
		_, hasCode := rpcErr["code"].(int64)
		_, hasMessage := rpcErr["message"].(string)
		// An error may omit the request ID. Never propagate its message/data.
		got, present := msg["id"]
		if (!present || got == id) && hasCode && hasMessage && onlyKeys(msg, "jsonrpc", "id", "error") {
			return nil, errRequest
		}
		return nil, errProtocol
	}
	result, _ := msg["result"].(object)
	if len(msg) != 3 || msg["id"] != id || result["resultType"] != "complete" {
		return nil, errProtocol
	}
	if rawMeta, ok := result["_meta"]; ok {
		meta, _ := rawMeta.(object)
		info, _ := meta[metaPrefix+"serverInfo"].(object)
		if len(meta) != 1 || len(info) != 2 || info["name"] != tool.ServerName || info["version"] != tool.ServerVersion {
			return nil, errProtocol
		}
	}
	return result, nil
}

func validCache(o object) bool {
	ttl, ok := o["ttlMs"].(int64)
	return ok && ttl >= 0 && ttl <= maxSafeInteger && (o["cacheScope"] == "private" || o["cacheScope"] == "public")
}

func discovered(o object) bool {
	versions, _ := o["supportedVersions"].([]any)
	capabilities, _ := o["capabilities"].(object)
	tools, _ := capabilities["tools"].(object)
	if o["_meta"] == nil || tools == nil || !validCache(o) || !onlyKeys(o, "resultType", "supportedVersions", "capabilities", "_meta", "ttlMs", "cacheScope") {
		return false
	}
	found := false
	for _, item := range versions {
		version, ok := item.(string)
		if !ok || version == "" {
			return false
		}
		found = found || version == Protocol
	}
	return found
}

// Require an unpaginated list with a unique match. Ignore other tools
// entirely; their descriptions, schemas and hints never reach the caller.
func listed(o object, d definition) error {
	entries, _ := o["tools"].([]any)
	if entries == nil || len(entries) > 128 || !validCache(o) || !onlyKeys(o, "resultType", "tools", "_meta", "ttlMs", "cacheScope") {
		return errProtocol
	}
	found := false
	for _, entry := range entries {
		tool, _ := entry.(object)
		name, _ := tool["name"].(string)
		if name == "" {
			return errProtocol
		}
		if name != d.name {
			continue
		}
		current, err := parseDefinition(tool)
		if err != nil || found || current.digest != d.digest {
			return errProtocol
		}
		found = true
	}
	// MCP permits a different visible set of tools for each credential.
	if !found {
		return errRequest
	}
	return nil
}

// Never surface text blocks, links, instructions, embedded resources or
// unvalidated server JSON. A compatibility text block must be redundant.
func output(o object, d definition) (json.RawMessage, error) {
	if o["isError"] == true {
		// Tool execution errors may contain arbitrary private diagnostics.
		return nil, errRequest
	}
	values, _ := o["structuredContent"].(object)
	blocks, ok := o["content"].([]any)
	if !ok || len(blocks) > 1 || !d.output.accepts(values) || !onlyKeys(o, "resultType", "content", "structuredContent", "isError", "_meta") {
		return nil, errProtocol
	}
	if failed, present := o["isError"]; present && failed != false {
		return nil, errProtocol
	}
	if len(blocks) == 1 {
		block, _ := blocks[0].(object)
		text, _ := block["text"].(string)
		other, err := decodeObject([]byte(text))
		if len(block) != 2 || block["type"] != "text" || err != nil || !d.output.accepts(other) || !maps.Equal(values, other) {
			return nil, errProtocol
		}
	}
	return json.Marshal(values)
}
