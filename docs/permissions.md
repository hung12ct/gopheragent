# Permissions & human-in-the-loop

When a tool returns `RequiresConfirmation() = true`, the loop denies the call
**unless one of**:

- A `loop.ConfirmHITL` hook returns `true` (human approves), or
- A `loop.Permissions` rule returns `PermissionAllow` (policy auto-approves).

With neither, the call is denied and the model receives a directive
"permission gate" message telling it to ask the user for approval.

## Pre-approve trusted tools (autonomous agents)

For agents with no human reviewer, pre-approve trusted tools with the
permission DSL (deny-over-allow ordering):

```go
rules, err := agent.NewPermissionRuleSet(
    []string{"call_sql_agent"},             // allow: bypass HITL for this tool
    []string{"dangerous_tool", "shell(*sudo*)"}, // deny: always wins
)
loop.Permissions = rules
```

A rule is a tool name, or `tool(glob)` matched against the call's JSON
arguments (`*` any sequence, `?` one character). `tool()` is rejected: write
`tool` to match every call. `rules.AddConfirm` forces approval for matching
calls of a tool that does not normally ask.

## Opt a tool out of confirmation

Or remove the confirmation requirement at the source:

```go
sqlTool := builtin.NewSQLAgentTool(db, "", sm, provider).
    WithRequiresConfirmation(false)
```

See [`examples/hitl_server`](../examples/hitl_server) for approvals delivered
over HTTP with an async bridge.

## Durable approvals (answers that arrive hours later)

`ConfirmHITL` blocks the run until it returns, so a restart loses every
open approval. Where users answer much later (chat apps, email), set
`DeferApprovals` instead:

```go
loop.DeferApprovals = true

for ev := range loop.RunText(ctx, sessionKey, text) {
    if p, ok := ev.Payload.(agent.ActionRequiredEvent); ok {
        askUser(sessionKey, p.ID, p.Tool, p.Args) // e.g. a chat message
    }
    // the run ends with errors.Is(err, agent.ErrApprovalPending)
}

// Later, from any process that shares the SessionManager:
seq, err := loop.Resume(ctx, sessionKey, map[string]bool{approvalID: true})
```

The gated call is saved in session history without a result, so every
`SessionManager` backend keeps it across restarts. Other calls in the same
wave still run; calls in later waves wait, since they may depend on it.
`Resume` runs approved calls, records denials, and continues the turn. Calls
left without a decision stay pending. `PendingApprovals(ctx, sessionKey)`
lists what is open, for asking again after a restart or for routing a reply
to `Resume` instead of `Run`.

When the answer is text rather than yes or no, use `ResumeWithResults`. The
tool does not run; the model reads the text as its result. Do not auto-allow
such a tool in a permission policy, or it runs without asking.

```go
// ask_user has RequiresConfirmation, so the call waits for an answer.
seq, err := loop.ResumeWithResults(ctx, sessionKey, map[string]string{
    approvalID: "12 Le Loi, District 1",
})
```

- `agent.WithVerdictHook` observes every ruling, by the policy or a person,
  once per call, including those handed to `Resume`.
- An approval ID names one call and is never reused, so a repeated or late
  answer (a webhook retry) ends in `ErrUnknownApproval` or
  `ErrNothingToResume` and runs nothing. Turns saved without
  `DeferApprovals`, or before v0.53.0, go by the model's call ID, which some
  providers repeat.
- A new `Run` on the session seals pending calls as cancelled, which is
  how a user moving on reads to the model.
- Runs on one session are serialized within one `AgentLoop`. With several
  processes, route each session's answers to one of them, or an approved
  call can run twice.
- Sub-agent workers and the plan-mode gate still block on their callbacks.
