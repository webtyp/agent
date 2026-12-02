package agent

import (
	"sync"

	"webtyp.com/context"
	"webtyp.com/fmt"
	"webtyp.com/json"
	"webtyp.com/llm"
	"webtyp.com/mcp"
	"webtyp.com/model"
)

// mcpCaller abstracts the JSON-RPC transport for MCP protocol calls.
// HTTPMCPClient implements this interface; MockMCPClient implements it in tests.
type mcpCaller interface {
	Call(ctx *context.Context, method string, params any) ([]byte, error)
}

type mcpToolEntry struct {
	Client   mcpCaller
	Def      llm.ToolDef
	ReadOnly bool
}

type mcpRegistry struct {
	localTools   []Tool
	mcpTools     []mcpToolEntry
	screenSource ToolSource
	screenTools  []ScreenTool
	mu           sync.RWMutex
}

func (r *mcpRegistry) setScreenTools(src ToolSource, tools []ScreenTool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.screenSource = src
	r.screenTools = tools
}

func (r *mcpRegistry) asksFirst(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, t := range r.screenTools {
		if t.Name == name {
			return t.AskFirst
		}
	}
	for _, t := range r.localTools {
		if t.Name() == name {
			return t.Action() != model.Read
		}
	}
	for _, entry := range r.mcpTools {
		if entry.Def.Name == name {
			return !entry.ReadOnly
		}
	}
	return true
}

func newMCPRegistry() *mcpRegistry {
	return &mcpRegistry{}
}

func (r *mcpRegistry) addLocalTool(t Tool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.localTools = removeToolByName(r.localTools, t.Name())
	r.localTools = append(r.localTools, t)
}

func removeToolByName(tools []Tool, name string) []Tool {
	for i, t := range tools {
		if t.Name() == name {
			return append(tools[:i], tools[i+1:]...)
		}
	}
	return tools
}

func removeMCPToolByName(tools []mcpToolEntry, name string) []mcpToolEntry {
	for i, t := range tools {
		if t.Def.Name == name {
			return append(tools[:i], tools[i+1:]...)
		}
	}
	return tools
}

func (r *mcpRegistry) addMCPServer(ctx *context.Context, server MCPServer, timeoutMS int) error {
	client := NewHTTPMCPClient(server.URL(), timeoutMS)
	return r.addMCPClient(ctx, client)
}

func (r *mcpRegistry) addMCPClient(ctx *context.Context, client mcpCaller) error {
	resRaw, err := client.Call(ctx, "tools/list", nil)
	if err != nil {
		return fmt.Errf("tools/list failed: %w", err)
	}

	var list listToolsResult
	if err := json.Decode(resRaw, &list); err != nil {
		return fmt.Errf("failed to unmarshal tools list: %w", err)
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for _, t := range list.Tools {
		r.mcpTools = removeMCPToolByName(r.mcpTools, t.Name)
		r.mcpTools = append(r.mcpTools, mcpToolEntry{
			Client: client,
			Def: llm.ToolDef{
				Name:        t.Name,
				Description: t.Description,
				InputSchema: t.InputSchema,
			},
			ReadOnly: t.ReadOnly,
		})
	}
	return nil
}

func (r *mcpRegistry) getTools() []llm.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()

	var tools []llm.ToolDef

	for _, t := range r.localTools {
		tools = append(tools, llm.ToolDef{
			Name:        t.Name(),
			Description: t.Description(),
			InputSchema: t.InputSchema(),
		})
	}

	for _, t := range r.mcpTools {
		tools = append(tools, t.Def)
	}

	for _, t := range r.screenTools {
		tools = append(tools, llm.ToolDef{
			Name:        t.Name,
			Description: t.Description,
			InputSchema: t.InputSchema,
		})
	}

	return tools
}

func (r *mcpRegistry) execute(ctx *context.Context, name string, argsJSON string) (string, error) {
	r.mu.RLock()
	var local Tool
	for _, t := range r.localTools {
		if t.Name() == name {
			local = t
			break
		}
	}

	var mcpEntry mcpToolEntry
	var hasMCP bool
	if local == nil {
		for _, entry := range r.mcpTools {
			if entry.Def.Name == name {
				mcpEntry = entry
				hasMCP = true
				break
			}
		}
	}
	var hasScreen bool
	var screenSrc ToolSource
	if local == nil && !hasMCP {
		for _, t := range r.screenTools {
			if t.Name == name {
				hasScreen = true
				screenSrc = r.screenSource
				break
			}
		}
	}
	r.mu.RUnlock()

	if hasScreen && screenSrc != nil {
		return screenSrc.Run(ctx, name, argsJSON)
	}

	if local != nil {
		return local.Execute(ctx, argsJSON)
	}

	if hasMCP {
		params := &mcp.CallToolParams{
			Name:      name,
			Arguments: argsJSON,
		}

		resRaw, err := mcpEntry.Client.Call(ctx, "tools/call", params)
		if err != nil {
			return "", err
		}

		res, err := mcp.ParseResult(resRaw)
		if err != nil {
			return "", fmt.Errf("failed to parse tool result: %w", err)
		}

		// The person and the templates read the tool's text, not the MCP content array.
		text, textErr := mcp.GetText(res)
		if textErr != nil {
			text = res.Content
		}
		if res.IsError {
			if text == "" {
				text = "unknown tool error"
			}
			return "", fmt.Errf("tool execution failed: %s", text)
		}

		return text, nil
	}

	return "", fmt.Errf("tool not found: %s", name)
}
