package management

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
)

type testWarmupExec struct {
	id     string
	models []string
}

func (e *testWarmupExec) Identifier() string { return e.id }

func (e *testWarmupExec) Execute(_ context.Context, _ *coreauth.Auth, req cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.models = append(e.models, req.Model)
	return cliproxyexecutor.Response{
		Payload: []byte(`{"choices":[{"message":{"content":"Clear skies"}}]}`),
	}, nil
}

func (e *testWarmupExec) ExecuteStream(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, &coreauth.Error{HTTPStatus: http.StatusNotImplemented, Message: "not implemented"}
}

func (e *testWarmupExec) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth.Clone(), nil
}

func (e *testWarmupExec) CountTokens(context.Context, *coreauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *testWarmupExec) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestWarmupCredentialsV8_ScopesAndAntigravityTiers(t *testing.T) {
	gin.SetMode(gin.TestMode)
	ctx := context.Background()
	mgr := coreauth.NewManager(nil, nil, nil)

	codexExec := &testWarmupExec{id: "codex"}
	agExec := &testWarmupExec{id: "antigravity"}
	mgr.RegisterExecutor(codexExec)
	mgr.RegisterExecutor(agExec)

	validExpiry := time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)
	_, _ = mgr.Register(ctx, &coreauth.Auth{
		ID:       "codex-a.json",
		FileName: "codex-a.json",
		Provider: "codex",
		Metadata: map[string]any{"type": "codex", "access_token": "tok-a", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &coreauth.Auth{
		ID:       "codex-disabled.json",
		FileName: "codex-disabled.json",
		Provider: "codex",
		Disabled: true,
		Status:   coreauth.StatusDisabled,
		Metadata: map[string]any{"type": "codex", "access_token": "tok-b", "expired": validExpiry},
	})
	_, _ = mgr.Register(ctx, &coreauth.Auth{
		ID:       "ag-a.json",
		FileName: "ag-a.json",
		Provider: "antigravity",
		Metadata: map[string]any{"type": "antigravity", "access_token": "tok-c", "expired": validExpiry},
	})

	h := NewHandler(&config.Config{}, "", mgr)
	router := gin.New()
	router.POST("/v8/management/credentials/warmup", h.WarmupCredentialsV8)

	// 1. All scope defaults to enabled credentials and antigravity gemini tier.
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v8/management/credentials/warmup", bytes.NewBufferString(`{"provider":"all"}`))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("all status = %d body=%s", rec.Code, rec.Body.String())
	}
	var allResp coreauth.WarmupSummary
	if err := json.Unmarshal(rec.Body.Bytes(), &allResp); err != nil {
		t.Fatalf("unmarshal all response: %v", err)
	}
	if allResp.Scope != "all" || allResp.TotalCredentials != 2 || allResp.TotalTargets != 2 || allResp.Succeeded != 2 || allResp.Skipped != 1 {
		t.Fatalf("unexpected all response: %+v", allResp)
	}

	// 2. Codex scope warms only enabled codex credentials.
	recCodex := httptest.NewRecorder()
	reqCodex := httptest.NewRequest(http.MethodPost, "/v8/management/credentials/warmup", bytes.NewBufferString(`{"provider":"codex"}`))
	reqCodex.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recCodex, reqCodex)
	if recCodex.Code != http.StatusOK {
		t.Fatalf("codex status = %d body=%s", recCodex.Code, recCodex.Body.String())
	}
	var codexResp coreauth.WarmupSummary
	if err := json.Unmarshal(recCodex.Body.Bytes(), &codexResp); err != nil {
		t.Fatalf("unmarshal codex response: %v", err)
	}
	if codexResp.Scope != "codex" || codexResp.TotalCredentials != 1 || codexResp.Succeeded != 1 || codexResp.Skipped != 1 {
		t.Fatalf("unexpected codex response: %+v", codexResp)
	}

	// 3. Antigravity scope with all three tiers.
	recAG := httptest.NewRecorder()
	reqAG := httptest.NewRequest(http.MethodPost, "/v8/management/credentials/warmup", bytes.NewBufferString(`{"provider":"antigravity","antigravity_tiers":["gemini","claude","argon"]}`))
	reqAG.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recAG, reqAG)
	if recAG.Code != http.StatusOK {
		t.Fatalf("antigravity status = %d body=%s", recAG.Code, recAG.Body.String())
	}
	var agResp coreauth.WarmupSummary
	if err := json.Unmarshal(recAG.Body.Bytes(), &agResp); err != nil {
		t.Fatalf("unmarshal antigravity response: %v", err)
	}
	if agResp.Scope != "antigravity" || agResp.TotalCredentials != 1 || agResp.TotalTargets != 3 || agResp.Succeeded != 3 {
		t.Fatalf("unexpected antigravity response: %+v", agResp)
	}

	// 4. Invalid JSON body returns 400.
	recBad := httptest.NewRecorder()
	reqBad := httptest.NewRequest(http.MethodPost, "/v8/management/credentials/warmup", bytes.NewBufferString(`{bad`))
	reqBad.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusBadRequest {
		t.Fatalf("invalid json status = %d, want 400", recBad.Code)
	}
}
