package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/hung12ct/gopheragent/pkg/agent"
)

func postApproval(body string) int {
	w := httptest.NewRecorder()
	ApproveHandler(w, httptest.NewRequest(http.MethodPost, "/api/approve", strings.NewReader(body)))
	return w.Code
}

func TestApproval_AnsweredOnce(t *testing.T) {
	for _, want := range []bool{true, false} {
		var second int
		_, got := awaitApproval(context.Background(), func(id string) {
			body := `{"id":"` + id + `","approved":false}`
			if want {
				body = `{"id":"` + id + `","approved":true}`
			}
			if code := postApproval(body); code != http.StatusOK {
				t.Fatalf("status = %d, want 200", code)
			}
			// The waiter has not read the answer yet: a second must not block.
			second = postApproval(`{"id":"` + id + `","approved":true}`)
		})
		if got != want || second != http.StatusNotFound {
			t.Fatalf("approved = %v (want %v), second status = %d", got, want, second)
		}
	}
}

func TestApproval_CancelledRunIsDenied(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	id, approved := awaitApproval(ctx, func(string) { cancel() })
	if approved {
		t.Fatal("a cancelled run must not count as approved")
	}
	if code := postApproval(`{"id":"` + id + `","approved":true}`); code != http.StatusNotFound {
		t.Fatalf("late answer: status = %d, want 404", code)
	}
}

func TestApproval_BadRequests(t *testing.T) {
	for body, want := range map[string]int{"": http.StatusBadRequest, `{"id":"1","approved":true}`: http.StatusNotFound} {
		if code := postApproval(body); code != want {
			t.Fatalf("body %q: status = %d, want %d", body, code, want)
		}
	}
}

func TestApproval_GoesToTheRunsOwnPage(t *testing.T) {
	page := make(chan agent.StreamEvent, 1)
	answer := make(chan bool, 1)
	go func() { answer <- buildHITL()(withStream(context.Background(), page), "code_interpreter", `{}`) }()

	p, ok := (<-page).Payload.(agent.ActionRequiredEvent)
	if !ok || p.Tool != "code_interpreter" {
		t.Fatalf("event = %+v", p)
	}
	if code := postApproval(`{"id":"` + p.ID + `","approved":true}`); code != http.StatusOK || !<-answer {
		t.Fatalf("status = %d, want an approved call", code)
	}
}
