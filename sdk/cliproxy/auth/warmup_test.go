package auth

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/MoeForge/moego/ojson"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type stubWarmupExecutor struct {
	id           string
	mu           sync.Mutex
	models       []string
	prompts      []string
	refreshCalls int
	executeFn    func(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error)
	refreshFn    func(ctx context.Context, auth *Auth) (*Auth, error)
}

func (e *stubWarmupExecutor) Identifier() string { return e.id }

func (e *stubWarmupExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.mu.Lock()
	e.models = append(e.models, req.Model)
	e.prompts = append(e.prompts, ojson.GetBytes(req.Payload, "messages.0.content").String())
	e.mu.Unlock()
	if e.executeFn != nil {
		return e.executeFn(ctx, auth, req, opts)
	}
	return cliproxyexecutor.Response{
		Payload: []byte(`{"choices":[{"message":{"content":"Sunny in Seoul"}}]}`),
	}, nil
}

func (e *stubWarmupExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *stubWarmupExecutor) Refresh(ctx context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshCalls++
	e.mu.Unlock()
	if e.refreshFn != nil {
		return e.refreshFn(ctx, auth)
	}
	updated := auth.Clone()
	if updated.Metadata == nil {
		updated.Metadata = map[string]any{}
	}
	updated.Metadata["access_token"] = "refreshed-token"
	updated.Metadata["expired"] = time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return updated, nil
}

func (e *stubWarmupExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *stubWarmupExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestParseWarmupAntigravityTiers(t *testing.T) {
	tests := []struct {
		name string
		raw  []string
		want []string
	}{
		{name: "empty defaults to gemini", raw: nil, want: []string{"gemini"}},
		{name: "all expands all tiers", raw: []string{"all"}, want: []string{"gemini", "claude", "argon"}},
		{name: "comma list deduplicates", raw: []string{"claude,argon", "claude"}, want: []string{"claude", "argon"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ParseWarmupAntigravityTiers(tc.raw)
			if len(got) != len(tc.want) {
				t.Fatalf("ParseWarmupAntigravityTiers(%v) = %v, want %v", tc.raw, got, tc.want)
			}
			for i := range tc.want {
				if got[i] != tc.want[i] {
					t.Fatalf("ParseWarmupAntigravityTiers(%v)[%d] = %q, want %q", tc.raw, i, got[i], tc.want[i])
				}
			}
		})
	}
}

func TestAdjustAntigravityWarmupModelFallback(t *testing.T) {
	auth := &Auth{
		ID:       "ag-1",
		Provider: "antigravity",
		Metadata: map[string]any{
			"antigravity_capability_hints": map[string]any{
				"model_ids": []any{"gemini-3.8-flash-high", "claude-sonnet-4-6"},
			},
		},
	}

	gotModel, note := AdjustAntigravityWarmupModel(auth, WarmupAntigravityTierClaude, DefaultWarmupAntigravityClaudeModel)
	if gotModel != "claude-sonnet-4-6" {
		t.Fatalf("AdjustAntigravityWarmupModel() model = %q, want claude-sonnet-4-6", gotModel)
	}
	if note == "" {
		t.Fatal("expected fallback note for claude tier")
	}
}

func TestWarmupCredentials_ScopeAllVsProviderAndDisabled(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager(nil, nil, nil)

	codexExec := &stubWarmupExecutor{id: "codex"}
	claudeExec := &stubWarmupExecutor{id: "claude"}
	agExec := &stubWarmupExecutor{id: "antigravity"}
	mgr.RegisterExecutor(codexExec)
	mgr.RegisterExecutor(claudeExec)
	mgr.RegisterExecutor(agExec)

	validExpiry := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

	_, _ = mgr.Register(ctx, &Auth{
		ID:       "codex-1.json",
		FileName: "codex-1.json",
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "tok1", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &Auth{
		ID:       "codex-disabled.json",
		FileName: "codex-disabled.json",
		Provider: "codex",
		Disabled: true,
		Status:   StatusDisabled,
		Metadata: map[string]any{"type": "codex", "access_token": "tok2", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &Auth{
		ID:       "claude-1.json",
		FileName: "claude-1.json",
		Provider: "claude",
		Metadata: map[string]any{"type": "claude", "access_token": "tok3", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &Auth{
		ID:       "ag-1.json",
		FileName: "ag-1.json",
		Provider: "antigravity",
		Metadata: map[string]any{"type": "antigravity", "access_token": "tok4", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &Auth{
		ID:         "config-key-1",
		Provider:   "codex",
		Attributes: map[string]string{AttributeAPIKey: "sk-test", AttributeSource: "config:codex"},
	})

	// Scope: all enabled credentials (defaults to gemini tier for antigravity).
	allSummary := mgr.WarmupCredentials(ctx, WarmupOptions{})
	if allSummary.Status != "ok" {
		t.Fatalf("all warmup status = %q, want ok (results=%+v)", allSummary.Status, allSummary.Results)
	}
	if allSummary.Scope != "all" {
		t.Fatalf("all warmup scope = %q, want all", allSummary.Scope)
	}
	if allSummary.TotalCredentials != 3 || allSummary.TotalTargets != 3 || allSummary.Succeeded != 3 || allSummary.Failed != 0 || allSummary.Skipped != 1 {
		t.Fatalf("unexpected all warmup summary: %+v", allSummary)
	}
	if len(codexExec.models) != 1 || codexExec.models[0] != DefaultWarmupCodexModel {
		t.Fatalf("codex warmup models = %v, want [%s]", codexExec.models, DefaultWarmupCodexModel)
	}
	if len(claudeExec.models) != 1 || claudeExec.models[0] != DefaultWarmupClaudeModel {
		t.Fatalf("claude warmup models = %v, want [%s]", claudeExec.models, DefaultWarmupClaudeModel)
	}
	if len(agExec.models) != 1 || agExec.models[0] != DefaultWarmupAntigravityGeminiModel {
		t.Fatalf("antigravity default warmup models = %v, want [%s]", agExec.models, DefaultWarmupAntigravityGeminiModel)
	}
	if len(codexExec.prompts) != 1 || codexExec.prompts[0] != DefaultWarmupPrompt {
		t.Fatalf("codex prompt = %v, want [%q]", codexExec.prompts, DefaultWarmupPrompt)
	}

	// Scope: codex only.
	codexSummary := mgr.WarmupCredentials(ctx, WarmupOptions{Providers: []string{"codex"}})
	if codexSummary.Scope != "codex" || codexSummary.TotalCredentials != 1 || codexSummary.Succeeded != 1 || codexSummary.Skipped != 1 {
		t.Fatalf("unexpected codex warmup summary: %+v", codexSummary)
	}

	// Scope: antigravity with all tiers.
	agExec.models = nil
	agSummary := mgr.WarmupCredentials(ctx, WarmupOptions{
		Providers:        []string{"antigravity"},
		AntigravityTiers: []string{"all"},
	})
	if agSummary.Scope != "antigravity" || agSummary.TotalCredentials != 1 || agSummary.TotalTargets != 3 || agSummary.Succeeded != 3 {
		t.Fatalf("unexpected antigravity all-tiers summary: %+v", agSummary)
	}
	wantAGModels := []string{
		DefaultWarmupAntigravityGeminiModel,
		DefaultWarmupAntigravityClaudeModel,
		DefaultWarmupAntigravityArgonModel,
	}
	for i, want := range wantAGModels {
		if agExec.models[i] != want {
			t.Fatalf("antigravity model[%d] = %q, want %q", i, agExec.models[i], want)
		}
	}
}

func TestWarmupCredentials_RetriesAfter401Refresh(t *testing.T) {
	ctx := context.Background()
	mgr := NewManager(nil, nil, nil)

	attempts := 0
	exec := &stubWarmupExecutor{
		id: "codex",
		executeFn: func(_ context.Context, _ *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
			attempts++
			if attempts == 1 {
				return cliproxyexecutor.Response{}, &Error{HTTPStatus: http.StatusUnauthorized, Message: "token expired"}
			}
			return cliproxyexecutor.Response{
				Payload: []byte(`{"choices":[{"message":{"content":"Warmup OK"}}]}`),
			}, nil
		},
	}
	mgr.RegisterExecutor(exec)

	_, _ = mgr.Register(ctx, &Auth{
		ID:       "codex-retry.json",
		FileName: "codex-retry.json",
		Provider: "codex",
		Metadata: map[string]any{
			"type":          "codex",
			"access_token":  "stale-token",
			"refresh_token": "valid-refresh-token",
			"expired":       time.Now().Add(10 * 24 * time.Hour).UTC().Format(time.RFC3339),
		},
	})

	summary := mgr.WarmupCredentials(ctx, WarmupOptions{Providers: []string{"codex"}})
	if summary.Status != "ok" || summary.Succeeded != 1 || summary.Refreshed != 1 {
		t.Fatalf("unexpected retry warmup summary: %+v", summary)
	}
	if attempts != 2 || exec.refreshCalls != 1 {
		t.Fatalf("attempts=%d refreshCalls=%d, want 2 and 1", attempts, exec.refreshCalls)
	}
}
