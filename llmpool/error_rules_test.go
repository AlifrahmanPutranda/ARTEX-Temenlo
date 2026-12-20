package llmpool

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/llmerrors"
	"github.com/Autumn-27/norma/llm"
)

// A reject rule returns the provider error directly: no failover to the next
// member, no same-member retry, and no breaker state change for a stream.
func TestErrorRuleRejectStopsFailover(t *testing.T) {
	a := failProv("a", 402)
	b := okProv("b", "should not run")
	reg := NewRegistry(nil, nil)
	rules := []llmerrors.Rule{{Status: "402", Action: llmerrors.ActionReject}}
	p := NewWithPolicy([]*Member{member(1, "a", 10, a), member(2, "b", 5, b)}, reg, rules)

	_, err := drain(p.Stream(context.Background(), llm.CompletionRequest{}))
	if err == nil || !strings.Contains(err.Error(), "status 402") {
		t.Fatalf("stream err=%v, want the raw 402", err)
	}
	if a.calls != 1 || b.calls != 0 {
		t.Fatalf("calls a=%d b=%d, want 1/0", a.calls, b.calls)
	}
	if st := reg.Get(1); st.Trips != 0 || st.Open() {
		t.Fatalf("state=%+v, reject must not trip the breaker", st)
	}

	_, _, _, err = p.Complete(context.Background(), llm.CompletionRequest{})
	if err == nil || !strings.Contains(err.Error(), "status 402") {
		t.Fatalf("complete err=%v, want the raw 402", err)
	}
	if b.calls != 0 {
		t.Fatalf("b calls=%d, reject must not fail over", b.calls)
	}
}

// A retry_same rule replays the same member using its retry budget before
// failing over.
func TestErrorRuleRetrySameUsesMemberBudget(t *testing.T) {
	a := &fakeProv{name: "a", errs: []error{
		fmt.Errorf("anthropic: status 402: temporary credit rotation"),
		nil,
	}, events: [][]llm.StreamEvent{
		nil,
		{{Type: llm.SETextDelta, Text: "same-member ok"}},
	}}
	b := okProv("b", "wrong member")
	reg := NewRegistry(nil, nil)
	m1 := member(1, "a", 10, a)
	m1.RetryAttempts = 1
	m1.RetryInterval = time.Millisecond
	m1.Rules = []llmerrors.Rule{{Status: "402", Action: llmerrors.ActionRetry}}
	p := NewWithPolicy([]*Member{m1, member(2, "b", 5, b)}, reg, nil)

	got, err := drain(p.Stream(context.Background(), llm.CompletionRequest{}))
	if err != nil {
		t.Fatalf("stream err=%v, want same-member retry to succeed", err)
	}
	if got != "same-member ok" {
		t.Fatalf("text=%q, want same-member ok", got)
	}
	if a.calls != 2 || b.calls != 0 {
		t.Fatalf("calls a=%d b=%d, want 2/0", a.calls, b.calls)
	}
}

// hard_failure in an explicit rule overrides the built-in soft threshold and
// trips the breaker on the first failure.
func TestErrorRuleHardFailureOverridesBreaker(t *testing.T) {
	a := failProv("a", 503)
	reg := NewRegistry(nil, nil)
	rules := []llmerrors.Rule{{Status: "503", Action: llmerrors.ActionFailover, Hard: true}}
	p := NewWithPolicy([]*Member{member(1, "a", 10, a)}, reg, rules)

	_, err := drain(p.Stream(context.Background(), llm.CompletionRequest{}))
	if err == nil {
		t.Fatal("expected the single-member chain to fail")
	}
	if !errors.Is(err, ErrExhausted) {
		t.Fatalf("err=%v, want ErrExhausted", err)
	}
	if st := reg.Get(1); st.Trips != 1 || !st.Open() {
		t.Fatalf("state=%+v, hard rule must trip the breaker on first failure", st)
	}
}
