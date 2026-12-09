package main

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// mcpStore is kvmcp as an MCP server over stdio, started by the analyst in read-only mode
// with the analyst key (ADR-0042). kvmcp gets only the store URL and that key: not the
// model's key, nothing else from the analyst's environment (ADR-0044).
type mcpStore struct {
	cs *mcp.ClientSession
}

func startKVMCP(ctx context.Context, bin, storeURL, key string) (*mcpStore, error) {
	cmd := exec.Command(bin, "--read-only")
	cmd.Env = []string{"KV_URL=" + storeURL, "KV_API_KEY=" + key, "KV_MCP_READ_ONLY=1"}
	client := mcp.NewClient(&mcp.Implementation{Name: "kvanalyst"}, nil)
	cs, err := client.Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		return nil, err
	}
	return &mcpStore{cs: cs}, nil
}

func (s *mcpStore) Close() error { return s.cs.Close() }

func (s *mcpStore) Tools(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	for t, err := range s.cs.Tools(ctx, nil) {
		if err != nil {
			return nil, err
		}
		out[t.Name] = t.Annotations != nil && t.Annotations.ReadOnlyHint
	}
	return out, nil
}

// Call returns the tool's structured result, failures included: kvmcp names its outcomes
// (not_found, not_permitted, unavailable, …) there.
func (s *mcpStore) Call(ctx context.Context, tool string, args map[string]any) (json.RawMessage, error) {
	res, err := s.cs.CallTool(ctx, &mcp.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, err
	}
	if res.StructuredContent == nil {
		return nil, errors.New(tool + " returned no structured result")
	}
	return json.Marshal(res.StructuredContent)
}
