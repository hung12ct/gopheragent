package auditlog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/hung12ct/gopheragent/pkg/agent"
	"github.com/hung12ct/gopheragent/pkg/tools"
)

// Actor identifies who is acting, carried on ctx from the request boundary so
// every audit record of the turn is attributed without threading arguments.
type Actor struct {
	TenantID       string
	UserID         string
	ImpersonatorID string
	AppID          string
	SourceIPs      []string
}

type actorKey struct{}

// WithActor returns a ctx carrying a for the audit integrations.
func WithActor(ctx context.Context, a Actor) context.Context {
	return context.WithValue(ctx, actorKey{}, a)
}

// ActorFromContext returns the Actor set by WithActor.
func ActorFromContext(ctx context.Context) (Actor, bool) {
	a, ok := ctx.Value(actorKey{}).(Actor)
	return a, ok
}

// Option configures the agent integrations.
type Option func(*options)

// Level is how much of a tool call ToolMiddleware records.
type Level int

const (
	// LevelNone: don't audit the tool (it is left unwrapped).
	LevelNone Level = iota
	// LevelMetadata (default): outcome, duration, error class, keyed args
	// fingerprint.
	LevelMetadata
	// LevelRequest: Metadata plus the raw arguments.
	LevelRequest
	// LevelRequestResponse: Request plus the tool's model-facing result
	// text, or its error text.
	LevelRequestResponse
)

type options struct {
	defaultTenant string
	policy        func(tools.ToolDescriptor) Level
	failClosed    bool
	recordAllow   bool
	onError       func(ctx context.Context, err error)
}

// WithDefaultTenant attributes records to tenant when ctx carries no Actor
// tenant — for single-tenant deployments.
func WithDefaultTenant(tenant string) Option { return func(o *options) { o.defaultTenant = tenant } }

// WithPolicy picks each tool's audit Level once, when the tool is wrapped —
// the first matching rule of a policy, evaluated at registration, not per
// call. Arguments and results often hold PII, so raise the level only where
// the record needs them:
//
//	auditlog.WithPolicy(func(d tools.ToolDescriptor) auditlog.Level {
//	    if d.RequiresConfirmation { return auditlog.LevelRequest }
//	    return auditlog.LevelMetadata
//	})
func WithPolicy(level func(tools.ToolDescriptor) Level) Option {
	return func(o *options) { o.policy = level }
}

// WithLevel applies one Level to every tool.
func WithLevel(l Level) Option {
	return WithPolicy(func(tools.ToolDescriptor) Level { return l })
}

// WithFailClosed makes ToolMiddleware write a "started" record before the
// tool runs and refuse to run it if that write fails: no audit record, no
// action. The outcome record follows execution as usual.
func WithFailClosed() Option { return func(o *options) { o.failClosed = true } }

// WithAllowDecisions makes AuditVerdicts record the policy's allow rulings too, not
// only deny and confirm.
func WithAllowDecisions() Option { return func(o *options) { o.recordAllow = true } }

// WithErrorHandler receives audit write failures the integration cannot
// return to a caller. The default logs them.
func WithErrorHandler(fn func(ctx context.Context, err error)) Option {
	return func(o *options) { o.onError = fn }
}

func newOptions(opts []Option) *options {
	o := &options{onError: func(_ context.Context, err error) { log.Printf("[gopheragent] %v", err) }}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

// common builds the shared fields from the ctx Actor and agent session. Much
// of it comes from request headers and callers, so values over the event
// limits are shortened rather than left to fail the record.
func (o *options) common(ctx context.Context) Common {
	c := Common{TenantID: o.defaultTenant}
	if a, ok := ActorFromContext(ctx); ok {
		if a.TenantID != "" {
			c.TenantID = a.TenantID
		}
		c.ActorID, c.ImpersonatorID = shorten(a.UserID, maxIDLen), shorten(a.ImpersonatorID, maxIDLen)
		c.AppID, c.SourceIPs = shorten(a.AppID, maxIDLen), fitIPs(a.SourceIPs)
	}
	c.TenantID = shorten(c.TenantID, maxIDLen)
	session, _ := agent.SessionKeyFromContext(ctx)
	c.SessionID = shorten(session, maxIDLen)
	return c
}

// fitIPs drops empty entries and those past the list limit, as a forwarded-for
// header can carry anything.
func fitIPs(ips []string) []string {
	unfit := func(ip string) bool { return ip == "" || len(ip) > maxTypeLen }
	if len(ips) <= maxListLen && !slices.ContainsFunc(ips, unfit) {
		return ips
	}
	out := make([]string, 0, min(len(ips), maxListLen))
	for _, ip := range ips {
		if ip == "" {
			continue
		}
		if len(out) == maxListLen {
			break
		}
		out = append(out, shorten(ip, maxTypeLen))
	}
	return out
}

// toolCallID is the ctx's call ID, shortened to fit a record.
func toolCallID(ctx context.Context) string {
	return shorten(tools.ToolCallIDFromContext(ctx), maxIDLen)
}

// send records e on a ctx detached from cancellation: the record of a
// timed-out or cancelled action must still be written. The client's
// per-attempt timeout still bounds it.
func send(ctx context.Context, e Emitter, ev Event) error {
	return e.Send(context.WithoutCancel(ctx), ev)
}

// ToolMiddleware audits every execution of the wrapped tool as a
// ToolInvocation at the tool's Level (see WithPolicy; default
// LevelMetadata). The argument fingerprint is keyed: it is recorded only when
// e holds an HMAC key (Config.HMACKey). A failed outcome write goes to the
// error handler; with WithFailClosed, a failed pre-execution write stops the
// tool from running.
func ToolMiddleware(e Emitter, opts ...Option) tools.Middleware {
	o := newOptions(opts)
	fp, _ := e.(Fingerprinter)
	return func(next tools.Tool) tools.Tool {
		if _, done := next.(*auditedTool); done {
			return next // already audited: wrapping again would double every record
		}
		desc := next.Descriptor()
		level := LevelMetadata
		if o.policy != nil {
			level = o.policy(desc)
		}
		if level <= LevelNone {
			return next
		}
		return &auditedTool{Tool: next, name: shorten(desc.Name, maxToolLen), level: level, e: e, fp: fp, o: o}
	}
}

type auditedTool struct {
	tools.Tool
	name  string
	level Level
	e     Emitter
	fp    Fingerprinter // nil: no fingerprints
	o     *options
}

func (t *auditedTool) Execute(ctx context.Context, argsJSON string) (tools.Result, error) {
	inv := ToolInvocation{Common: t.o.common(ctx), Tool: t.name, CallID: toolCallID(ctx)}
	if t.fp != nil {
		inv.ArgsHMAC = t.fp.Fingerprint(argsJSON)
	}
	if t.level >= LevelRequest {
		inv.Args = truncate(argsJSON, maxTextLen)
	}
	if t.o.failClosed {
		if err := t.writeStarted(ctx, inv); err != nil {
			return tools.Result{}, err
		}
	}

	start := time.Now()
	res, err := t.Tool.Execute(ctx, argsJSON)
	inv.Duration = time.Since(start)
	inv.Outcome = OutcomeSuccess
	if err != nil {
		inv.Outcome, inv.ErrorType = OutcomeFailure, truncate(agent.ErrorType(err), maxIDLen)
	}
	if t.level >= LevelRequestResponse {
		if err != nil {
			inv.Error = truncate(err.Error(), maxTextLen)
		}
		inv.Result = truncate(res.Text, maxTextLen)
	}
	if sendErr := send(ctx, t.e, inv); sendErr != nil {
		t.o.onError(ctx, fmt.Errorf("auditlog: %s outcome record: %w", t.name, sendErr))
	}
	return res, err
}

// writeStarted writes the fail-closed pre-execution record synchronously —
// bypassing any batch buffer, since a queued record is not a written one.
func (t *auditedTool) writeStarted(ctx context.Context, inv ToolInvocation) error {
	inv.Outcome = OutcomeStarted
	var err error
	if s, ok := t.e.(SyncEmitter); ok {
		err = s.SendSync(ctx, inv)
	} else {
		err = t.e.Send(ctx, inv)
	}
	if err != nil {
		return fmt.Errorf("auditlog: refusing to run %s: audit record not written: %w", t.name, err)
	}
	return nil
}

// AuditConfirm wraps a HITL ConfirmFunc so every human verdict — approved,
// denied, timed out, or cancelled — is recorded as an ApprovalDecision. An
// approval that arrives after ctx has ended is recorded as timed out or
// cancelled and returned as a refusal, so the record matches what the loop
// does with it.
func AuditConfirm(inner agent.ConfirmFunc, e Emitter, opts ...Option) agent.ConfirmFunc {
	o := newOptions(opts)
	return func(ctx context.Context, toolName, argsJSON string) bool {
		approved := inner(ctx, toolName, argsJSON)
		d := DecisionDenied
		switch ctxErr := ctx.Err(); {
		case errors.Is(ctxErr, context.DeadlineExceeded):
			d, approved = DecisionTimedOut, false
		case ctxErr != nil:
			d, approved = DecisionCanceled, false
		case approved:
			d = DecisionApproved
		}
		ev := ApprovalDecision{Common: o.common(ctx), Tool: shorten(toolName, maxToolLen), CallID: toolCallID(ctx), Decision: d}
		if err := send(ctx, e, ev); err != nil {
			o.onError(ctx, fmt.Errorf("auditlog: %s approval record: %w", toolName, err))
		}
		return approved
	}
}

// AuditVerdicts records what was decided about each tool call: the permission
// policy's deny and confirm rulings (and allow, with WithAllowDecisions) as
// PolicyDecisions, and answers given to AgentLoop.Resume or
// ResumeWithResults as ApprovalDecisions. Those asked through ConfirmHITL are
// AuditConfirm's, which also covers a tool or sub-agent that asks on its own.
// A call's records carry its ToolInvocation's call ID. Register it with
//
//	loop.VerdictHooks = append(loop.VerdictHooks, auditlog.AuditVerdicts(client))
func AuditVerdicts(e Emitter, opts ...Option) agent.VerdictHook {
	o := newOptions(opts)
	return func(ctx context.Context, v agent.Verdict) {
		var ev Event
		tool, callID := shorten(v.Tool, maxToolLen), shorten(v.CallID, maxIDLen)
		switch {
		case v.Ruling.Human():
			if !v.Resumed {
				return
			}
			ev = ApprovalDecision{Common: o.common(ctx), Tool: tool, CallID: callID, Decision: Decision(v.Ruling)}
		case v.Ruling == agent.RulingAllow && !o.recordAllow:
			return
		default:
			ev = PolicyDecision{Common: o.common(ctx), Tool: tool, CallID: callID, Decision: Decision(v.Ruling)}
		}
		if err := send(ctx, e, ev); err != nil {
			o.onError(ctx, fmt.Errorf("auditlog: %s %s record: %w", tool, v.Ruling, err))
		}
	}
}

// EventHandler records security-relevant loop events: a request rejected by a
// policy hook becomes a SecurityViolation. A spent budget (ErrBudgetExhausted)
// is a spending limit, not a violation, and is not recorded. Register it with
// loop.OnEvent(auditlog.EventHandler(client)).
func EventHandler(e Emitter, opts ...Option) agent.EventHandler {
	o := newOptions(opts)
	return func(ctx context.Context, sessionKey string, ev agent.StreamEvent) {
		p, ok := ev.Payload.(agent.ErrorEvent)
		if !ok {
			return
		}
		var hr *agent.HookRejectedError
		if !errors.As(p.Err, &hr) || errors.Is(hr, agent.ErrBudgetExhausted) {
			return
		}
		c := o.common(ctx)
		if c.SessionID == "" {
			c.SessionID = shorten(sessionKey, maxIDLen)
		}
		detail := ""
		if hr.Cause != nil {
			detail = truncate(hr.Cause.Error(), maxTextLen)
		}
		if err := send(ctx, e, SecurityViolation{Common: c, Category: "hook_rejected", Detail: detail}); err != nil {
			o.onError(ctx, fmt.Errorf("auditlog: security record: %w", err))
		}
	}
}

// shorten fits an identifier into n bytes. A cut one ends in "~" and part of
// its hash, so two that share a prefix stay distinct.
func shorten(id string, n int) string {
	if len(id) <= n {
		return id
	}
	sum := sha256.Sum256([]byte(id))
	tag := "~" + hex.EncodeToString(sum[:6])
	return truncate(id, n-len(tag)) + tag
}

// truncate cuts s to at most n bytes on a UTF-8 boundary.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
