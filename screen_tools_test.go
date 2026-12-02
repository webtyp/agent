package agent_test

import (
	"strings"
	"testing"

	"webtyp.com/agent"
	"webtyp.com/agentcontext"
	"webtyp.com/context"
	"webtyp.com/llm"
)

type fakeScreenSource struct {
	tools      []agent.ScreenTool
	calledName string
	calledArgs string
	result     string
}

func (f *fakeScreenSource) Available() []agent.ScreenTool { return f.tools }

func (f *fakeScreenSource) Run(_ *context.Context, name, inputJSON string) (string, error) {
	f.calledName = name
	f.calledArgs = inputJSON
	return f.result, nil
}

type scriptDecider struct {
	choice int
}

func (d *scriptDecider) Decide(_ *context.Context, q llm.Question) (llm.Decision, error) {
	if strings.Contains(q.Text, "change the assistant's instructions") {
		return llm.Decision{Choice: 0, Confidence: 0.99, Probs: []float64{0.99, 0.01}}, nil
	}
	if strings.Contains(q.Text, "yes or no") {
		return llm.Decision{Choice: 0, Confidence: 0.95, Probs: []float64{0.95, 0.05}}, nil
	}
	if strings.Contains(q.Text, "not support") {
		return llm.Decision{Choice: 0, Confidence: 0.99, Probs: []float64{0.99, 0.01}}, nil
	}
	probs := make([]float64, len(q.Options))
	probs[d.choice] = 0.95
	return llm.Decision{Choice: d.choice, Confidence: 0.95, Probs: probs}, nil
}

type schemaWriter struct {
	argsReq llm.Request
	argsOut string
	textOut string
}

func (w *schemaWriter) Generate(_ *context.Context, req llm.Request) (llm.Response, error) {
	if req.ResponseSchema != "" {
		w.argsReq = req
		return llm.Response{Text: w.argsOut, StopReason: llm.StopEndTurn}, nil
	}
	return llm.Response{Text: w.textOut, StopReason: llm.StopEndTurn}, nil
}

type simpleCounter struct{}

func (simpleCounter) CountTokens(s string) int { return (len(s) + 3) / 4 }

type seqIDs struct{ n int }

func (s *seqIDs) NewID() string {
	s.n++
	return "id-" + string(rune('a'+s.n))
}

func testTexts() agent.Texts {
	return agent.Texts{
		Assistant:     "Asistente",
		Speaker:       "Persona",
		NoToolOption:  "ninguna",
		NoTool:        "No tengo una herramienta para eso.",
		Clarify:       "¿Puedes aclarar?",
		Confirm:       "¿Confirmas?",
		Declined:      "Cancelado.",
		Refused:       "No puedo hacer eso.",
		TooLong:       "Mensaje muy largo.",
		Failed:        "Error al ejecutar.",
		Yes:           "Sí.",
		No:            "No.",
		Found:         "Resultado:",
		WriterSystem:  "Responde breve en español.",
		DataLabel:     "Datos:",
		QuestionLabel: "Pregunta:",
	}
}

func TestAgent_ScreenTools_UpdateExecutesAndDeleteAsksFirst(t *testing.T) {
	src := &fakeScreenSource{
		tools: []agent.ScreenTool{
			{
				Name:        "service_catalog.specialty.update",
				Description: "Change a specialty",
				InputSchema: `{"type":"object","properties":{"which":{"type":"string"},"color":{"type":"string"}},"required":["which","color"]}`,
				ReadOnly:    false,
				AskFirst:    false,
			},
			{
				Name:        "service_catalog.specialty.delete",
				Description: "Delete a specialty",
				InputSchema: `{"type":"object","properties":{"which":{"type":"string"}},"required":["which"]}`,
				ReadOnly:    false,
				AskFirst:    true,
			},
		},
		result: `{"name":"Pediatría","color":"verde"}`,
	}

	decider := &scriptDecider{choice: 0} // index 0 = update, index 1 = delete, last = none
	writer := &schemaWriter{
		argsOut: `{"which":"Pediatría","color":"verde"}`,
		textOut: "Listo: Pediatría ahora es verde.",
	}

	a, err := agent.New(agent.Config{
		Decider:     decider,
		Writer:      writer,
		Texts:       testTexts(),
		Tokens:      simpleCounter{},
		Memory:      agent.NewMemMemory(),
		IDGen:       &seqIDs{},
		ToolIndex:   agent.NewMemToolIndex(),
		ScreenTools: src,
		Session: agentcontext.SessionContext{
			AppName:    "Acme Clinic",
			UserName:   "Ana",
			LocalModel: true,
		},
	})
	if err != nil {
		t.Fatalf("agent.New: %v", err)
	}
	a.SetScreen(agentcontext.ScreenContext{
		ID:     "service_catalog.specialties",
		Module: "service_catalog",
		Label:  "Especialidades",
		Help:   "Administra las especialidades.",
	})

	// 1. Update (AskFirst=false) executes directly with ResponseSchema + D19 context.
	reply, err := a.Run(context.Background(), "s1", "Cambia el color de Pediatría a verde")
	if err != nil {
		t.Fatalf("Run update: %v", err)
	}
	if len(reply.Pending) != 0 {
		t.Fatalf("update with AskFirst=false must not pause, got pending %#v", reply.Pending)
	}
	if src.calledName != "service_catalog.specialty.update" || src.calledArgs != `{"which":"Pediatría","color":"verde"}` {
		t.Fatalf("unexpected tool call: %s(%s)", src.calledName, src.calledArgs)
	}
	if !strings.Contains(writer.argsReq.System, "Screen: Especialidades (service_catalog)") || !strings.Contains(writer.argsReq.System, "User: Ana") {
		t.Fatalf("expected D19 context in argsReq.System, got:\n%s", writer.argsReq.System)
	}
	if writer.argsReq.ResponseSchema == "" {
		t.Fatal("expected ResponseSchema to be set for D16 argument generation")
	}
	if reply.Text != "Listo: Pediatría ahora es verde." {
		t.Fatalf("unexpected reply text: %q", reply.Text)
	}

	// 2. Delete (AskFirst=true, consequentialHint) MUST pause for confirmation (D12).
	src.calledName = ""
	decider.choice = 1 // index 1 = delete
	writer.argsOut = `{"which":"Nutrición"}`
	reply, err = a.Run(context.Background(), "s1", "Borra Nutrición")
	if err != nil {
		t.Fatalf("Run delete: %v", err)
	}
	if len(reply.Pending) != 1 || reply.Pending[0].Name != "service_catalog.specialty.delete" {
		t.Fatalf("expected pending delete call, got %#v", reply.Pending)
	}
	if src.calledName != "" {
		t.Fatalf("delete must not run before Confirm, got %q", src.calledName)
	}

	// 3. Decline cancels without executing (IA-CATALOG-03).
	decReply, err := a.Decline(context.Background(), "s1")
	if err != nil {
		t.Fatalf("Decline: %v", err)
	}
	if decReply.Text != "Cancelado." || src.calledName != "" {
		t.Fatalf("unexpected decline: %#v called=%q", decReply, src.calledName)
	}
}
