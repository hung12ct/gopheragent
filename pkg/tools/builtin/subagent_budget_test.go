package builtin

import (
	"context"
	"database/sql"
	"errors"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/history"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// delegator calls one tool, then answers.
type delegator struct {
	tool, args string
	called     bool
}

func (d *delegator) GenerateStream(context.Context, []history.Message, *tools.Registry, chan<- agent.StreamEvent) (agent.LLMResult, error) {
	if !d.called {
		d.called = true
		return agent.LLMResult{ToolCalls: []agent.PendingToolCall{{ID: "1", Name: d.tool, ArgsJSON: d.args}}}, nil
	}
	return agent.LLMResult{Content: "done"}, nil
}

// spender answers at once and reports 50M prompt tokens.
type spender struct{}

func (spender) GenerateStream(context.Context, []history.Message, *tools.Registry, chan<- agent.StreamEvent) (agent.LLMResult, error) {
	return agent.LLMResult{Content: "report", Usage: agent.TokenUsage{PromptTokens: 50_000_000, TotalTokens: 50_000_000}}, nil
}

func TestWorkerSpendCountsAgainstTheParentsDollarBudget(t *testing.T) {
	sm := history.NewInMemSessionManager("s")
	for name, tc := range map[string]struct {
		tool tools.Tool
		args string
	}{
		"sub_agent": {&CallSubAgentTool{Sessions: sm, Tools: tools.NewRegistry(), LLM: spender{}}, `{"agent_name":"r","task_description":"t"}`},
		"sql_agent": {NewCallSQLAgentTool(new(sql.DB), "", sm, spender{}), `{"query":"q"}`},
	} {
		t.Run(name, func(t *testing.T) {
			reg := tools.NewRegistry()
			if err := reg.Register(tc.tool); err != nil {
				t.Fatal(err)
			}
			bt := agent.NewBudgetTracker(0)
			bt.BudgetUSD = 10
			loop := agent.New(sm, reg, &delegator{tool: tc.tool.Descriptor().Name, args: tc.args},
				agent.WithPriceTable(agent.PriceTable{"m": {InputPerMTokens: 1}}, "m"),
				agent.WithBudget(bt),
				agent.WithHITL(func(context.Context, string, string) bool { return true }, 0))

			_, err := loop.RunIteration(context.Background(), name, "go")
			if !errors.Is(err, agent.ErrBudgetExhausted) {
				t.Fatalf("err = %v, want ErrBudgetExhausted", err)
			}
			if got := bt.Usage(name).CostUSD; got != 50 {
				t.Fatalf("spent $%v, want the worker's $50", got)
			}
		})
	}
}
