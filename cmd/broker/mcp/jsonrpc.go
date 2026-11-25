package mcp

import (
	"encoding/json"
	"io"
	"strconv"

	"github.com/Dailiduzhou/shipmate/internal/schema"
)

type rpcRequest struct {
	id     json.RawMessage
	method string
	params map[string]json.RawMessage
}

type rpcError struct {
	id      json.RawMessage
	number  int
	message string
}

func decodeRequest(body io.Reader) (rpcRequest, *rpcError) {
	fields, err := schema.DecodeStrict[map[string]json.RawMessage](body, schema.DefaultMaxBytes, "")
	if err != nil {
		if schema.IsStrictError(err, schema.ReasonMalformed) {
			return rpcRequest{}, &rpcError{number: -32700, message: "Parse error"}
		}
		return rpcRequest{}, &rpcError{number: -32600, message: "Invalid request"}
	}
	var req rpcRequest
	invalid := func() (rpcRequest, *rpcError) {
		return rpcRequest{}, &rpcError{id: req.id, number: -32600, message: "Invalid request"}
	}
	if id := fields["id"]; id != nil {
		if _, err := strconv.ParseInt(string(id), 10, 64); id[0] != '"' && err != nil {
			return invalid()
		}
		req.id = id
	}
	for key := range fields {
		switch key {
		case "jsonrpc", "method", "id", "params":
		default:
			return invalid()
		}
	}
	var protocol string
	if json.Unmarshal(fields["jsonrpc"], &protocol) != nil || protocol != "2.0" ||
		json.Unmarshal(fields["method"], &req.method) != nil || req.method == "" {
		return invalid()
	}
	if p := fields["params"]; p != nil && (json.Unmarshal(p, &req.params) != nil || req.params == nil) {
		return invalid()
	}
	return req, nil
}
