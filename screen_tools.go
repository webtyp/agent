package agent

import (
	"webtyp.com/agentcontext"
	"webtyp.com/context"
	"webtyp.com/fmt"
	"webtyp.com/llm"
)

// ScreenTool describes one tool currently exposed by the open screen (read via WebMCP).
type ScreenTool struct {
	Name        string
	Description string
	InputSchema string
	ReadOnly    bool // WebMCP annotations.readOnlyHint
	AskFirst    bool // WebMCP annotations.consequentialHint (D12)
}

// ToolSource reads and executes the tools registered on the active screen.
// In the browser, webtyp/webmcp's reader side implements it; in tests, an in-memory fake does.
type ToolSource interface {
	Available() []ScreenTool
	Run(ctx *context.Context, name, inputJSON string) (string, error)
}

// AppliedChange summarizes one record change performed by a tool so the panel can render
// the D14 result card ("Pediatría · color: azul → verde" with a "Ver" button).
type AppliedChange struct {
	Entity   string         // e.g. "specialty"
	RecordID string         // record identifier for the "Ver" button
	Label    string         // human-readable record label
	Diffs    []fmt.KeyValue // field diffs (Key: field label, Value: "old → new")
}

// SetScreen updates the active screen context included in every turn (D19).
// Call this from view.ScreenWatcher.ScreenShown when the user navigates.
func (a *Agent) SetScreen(sc agentcontext.ScreenContext) {
	a.screen = sc
}

// SetEnabledTools restricts which tools from Config.ScreenTools the agent may use on the
// active screen (D6: user-configured per-screen checkboxes). Pass nil to allow all available tools.
func (a *Agent) SetEnabledTools(names []string) {
	if names == nil {
		a.enabledTools = nil
		a.hasEnabledFilter = false
		return
	}
	cp := make([]string, len(names))
	copy(cp, names)
	a.enabledTools = cp
	a.hasEnabledFilter = true
}

func (a *Agent) syncScreenTools(ctx *context.Context) error {
	if a.cfg.ScreenTools == nil {
		return nil
	}
	avail := a.cfg.ScreenTools.Available()
	filtered := make([]ScreenTool, 0, len(avail))
	for _, t := range avail {
		if a.hasEnabledFilter && !containsName(a.enabledTools, t.Name) {
			continue
		}
		filtered = append(filtered, t)
	}
	a.registry.setScreenTools(a.cfg.ScreenTools, filtered)
	return a.cfg.ToolIndex.IndexTools(ctx, a.registry.getTools())
}

func containsName(list []string, target string) bool {
	for _, item := range list {
		if item == target {
			return true
		}
	}
	return false
}

// compileTurnContext builds the D19 llm.Request context (app, local user name, current screen
// and help, local date/time stamp, and active screen tools) via agentcontext.Compile.
func (a *Agent) compileTurnContext(msg string, tool llm.ToolDef) (llm.Request, error) {
	now := a.cfg.Clock.Now().Unix()
	in := agentcontext.Input{
		Identity: agentcontext.Identity{
			Name:         a.cfg.Texts.Assistant,
			Role:         "Screen assistant",
			Instructions: "Return only valid JSON matching the requested schema for the selected tool.",
		},
		Session: a.cfg.Session,
		Screen:  a.screen,
		Turns: []agentcontext.Turn{{
			ID:        a.idGen.NewID(),
			CreatedAt: now,
			Message:   llm.Message{Role: llm.RoleUser, Content: msg},
			Tokens:    a.cfg.Tokens.CountTokens(msg),
		}},
		Tools:            []llm.ToolDef{tool},
		UTCOffsetMinutes: a.cfg.Clock.UTCOffsetMinutes(),
	}
	budget := agentcontext.Budget{
		ContextTokens: 4096,
		OutputTokens:  a.cfg.WriterMaxTokens,
	}
	req, err := agentcontext.Compile(in, budget, a.cfg.Tokens)
	if err != nil {
		return llm.Request{}, err
	}
	req.ResponseSchema = tool.InputSchema
	return req, nil
}
