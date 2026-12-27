package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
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
