// Package mcp implements the line-delimited JSON-RPC transport for seancer.
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"unicode/utf8"
)

type object = map[string]any
type Handler func(context.Context, string, object) object

// A tool may defer state changes until its response has been written.
type ToolHandler func(context.Context, string, object) (object, func() error)

func (r Registry) Serve(ctx context.Context, in io.Reader, out io.Writer, version string, call ToolHandler) error {
	lines := bufio.NewScanner(in)
	lines.Buffer(make([]byte, 64<<10), 64<<20)
	enc := json.NewEncoder(out)
	for lines.Scan() {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var commit func() error
		reply := r.dispatch(ctx, lines.Bytes(), version, func(ctx context.Context, name string, args object) object {
			data, after := call(ctx, name, args)
			if data["ok"] == true {
				commit = after
			}
			return data
		})
		if reply != nil {
			if err := enc.Encode(reply); err != nil {
				return err
			}
			if commit != nil && reply["result"] != nil {
				if err := commit(); err != nil {
					return err
				}
			}
		}
	}
	return lines.Err()
}

func rpcError(id any, code int, message string) object {
	return object{"jsonrpc": "2.0", "id": id, "error": object{"code": code, "message": message}}
}

func (r Registry) dispatch(ctx context.Context, line []byte, version string, call Handler) object {
	if !utf8.Valid(line) || !json.Valid(line) {
		return rpcError(nil, -32700, "Parse error")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.UseNumber()
	var req object
	if dec.Decode(&req) != nil || req["jsonrpc"] != "2.0" {
		return rpcError(nil, -32600, "Invalid Request")
	}
	id, hasID := req["id"]
	switch id.(type) {
	case nil, string, json.Number:
	default:
		return rpcError(nil, -32600, "Invalid Request")
	}
	method, ok := req["method"].(string)
	if !ok || method == "" {
		return rpcError(nil, -32600, "Invalid Request")
	}
	// A notification never elicits a response or invokes a command.
	if !hasID {
		return nil
	}
	params, ok := req["params"].(object)
	if _, present := req["params"]; present && !ok {
		return rpcError(id, -32602, "Invalid params")
	}
	var result any
	switch method {
	case "initialize":
		protocol, _ := params["protocolVersion"].(string)
		switch protocol {
		case "2024-11-05", "2025-03-26", "2025-06-18", "2025-11-25":
		default:
			protocol = "2025-11-25"
		}
		result = object{"protocolVersion": protocol, "capabilities": object{"tools": object{}}, "serverInfo": object{"name": "seancer", "version": version}}
	case "ping":
		result = object{}
	case "tools/list":
		result = object{"tools": r.list()}
	case "tools/call":
		name, _ := params["name"].(string)
		args, ok := params["arguments"].(object)
		if _, present := params["arguments"]; name == "" || present && !ok {
			return rpcError(id, -32602, "Invalid params")
		}
		if args == nil {
			args = object{}
		}
		data := r.invoke(ctx, name, args, call)
		b, err := json.Marshal(data)
		if err != nil {
			return rpcError(id, -32603, "Internal error")
		}
		result = object{"content": []object{{"type": "text", "text": string(b)}}, "isError": data["ok"] != true}
	default:
		return rpcError(id, -32601, "Method not found")
	}
	return object{"jsonrpc": "2.0", "id": id, "result": result}
}
