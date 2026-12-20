package server

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/llmerrors"
	"github.com/Autumn-27/norma/llm"
)

// An explicit failover rule makes a normally non-failover status (400) advance
// the task chain immediately instead of waiting for the failure streak.
func TestTaskLLMErrorRuleFailoverOn400(t *testing.T) {
	resetLLMFailStreaksForTest()
	bad := errors.New("openai: status 400: provider-specific rejection")
	first := &scriptedLLMProvider{err: bad}
	second := &scriptedLLMProvider{events: []llm.StreamEvent{{Type: llm.SETextDelta, Text: "fallback"}}}
	active := int64(11)
	exhaustCalls := 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			if active == 11 {
				return taskLLMSelection{profileID: 11, provider: first, errorRules: []llmerrors.Rule{{Status: "400", Action: llmerrors.ActionFailover}}}, nil
			}
			return taskLLMSelection{profileID: 22, provider: second}, nil
		},
		exhaust: func(sel taskLLMSelection, _ error) (db.TaskLLMTransition, error) {
			exhaustCalls++
			active = 22
			next := active
			return db.TaskLLMTransition{PreviousProfileID: sel.profileID, NextProfileID: &next, Advanced: true}, nil
		},
	}
	for _, stream := range []bool{false, true} {
		resetLLMFailStreaksForTest()
		first.calls, second.calls, exhaustCalls, active = 0, 0, 0, 11
		res := runLogicalCall(context.Background(), stream, "rules-failover", hooks)
		if res.err != nil {
			t.Fatalf("stream=%v err=%v, want fallback success", stream, res.err)
		}
		if res.text != "fallback" {
			t.Fatalf("stream=%v text=%q, want fallback", stream, res.text)
		}
		if first.calls != 1 || second.calls != 1 || exhaustCalls != 1 {
			t.Fatalf("stream=%v calls first=%d second=%d exhaust=%d, want 1/1/1", stream, first.calls, second.calls, exhaustCalls)
		}
	}
}

// A reject rule surfaces the error immediately: no failover, no retry, and no
// chain state change, even for a status that normally fails over (402).
func TestTaskLLMErrorRuleRejectStopsFailover(t *testing.T) {
	resetLLMFailStreaksForTest()
	bad := errors.New("openai: status 402: no credit on this key")
	prov := &scriptedLLMProvider{err: bad}
	exhaustCalls := 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			return taskLLMSelection{
				profileID: 11, provider: prov, retry: agent.RetryConfig{StreamAttempts: 2},
				errorRules: []llmerrors.Rule{{Status: "402", Action: llmerrors.ActionReject}},
			}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhaustCalls++
			return db.TaskLLMTransition{}, nil
		},
	}
	for _, stream := range []bool{false, true} {
		prov.calls = 0
		res := runLogicalCall(context.Background(), stream, "rules-reject", hooks)
		if !errors.Is(res.err, bad) {
			t.Fatalf("stream=%v err=%v, want the raw provider error", stream, res.err)
		}
		if prov.calls != 1 || exhaustCalls != 0 {
			t.Fatalf("stream=%v calls=%d exhaust=%d, want 1/0", stream, prov.calls, exhaustCalls)
		}
	}
}

// A retry_same rule replays a normally non-retryable status (402) on the same
// provider using the selected profile's safe-window budget.
func TestTaskLLMErrorRuleRetrySameOn402(t *testing.T) {
	resetLLMFailStreaksForTest()
	defer withZeroRetryBackoff()()
	bad := errors.New("openai: status 402: temporary account rotation")
	prov := &flakyThenOKProvider{
		failCount: 1,
		failErr:   bad,
		okEvents:  []llm.StreamEvent{{Type: llm.SETextDelta, Text: "same ok"}},
	}
	exhaustCalls := 0
	hooks := taskLLMStreamHooks{
		current: func(context.Context) (taskLLMSelection, error) {
			return taskLLMSelection{
				profileID: 11, provider: prov, retry: agent.RetryConfig{StreamAttempts: 1},
				errorRules: []llmerrors.Rule{{Status: "402", Action: llmerrors.ActionRetry}},
			}, nil
		},
		exhaust: func(taskLLMSelection, error) (db.TaskLLMTransition, error) {
			exhaustCalls++
			return db.TaskLLMTransition{}, nil
		},
	}
	for _, stream := range []bool{false, true} {
		prov.calls = 0
		res := runLogicalCall(context.Background(), stream, "rules-retry", hooks)
		if res.err != nil {
			t.Fatalf("stream=%v err=%v, want same-provider retry success", stream, res.err)
		}
		if res.text != "same ok" {
			t.Fatalf("stream=%v text=%q, want same ok", stream, res.text)
		}
		if prov.calls != 2 || exhaustCalls != 0 {
			t.Fatalf("stream=%v calls=%d exhaust=%d, want 2/0", stream, prov.calls, exhaustCalls)
		}
	}
}
