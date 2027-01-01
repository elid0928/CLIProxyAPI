package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/MoeForge/moego/ojson"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v8/sdk/translator"
)

const (
	// DefaultWarmupPrompt is the minimal prompt sent to activate rolling quota windows.
	DefaultWarmupPrompt = "What is the weather in Seoul today?"

	// WarmupAntigravityTierGemini targets the Gemini quota tier on Antigravity accounts.
	WarmupAntigravityTierGemini = "gemini"
	// WarmupAntigravityTierClaude targets the Claude quota tier on Antigravity accounts.
	WarmupAntigravityTierClaude = "claude"
	// WarmupAntigravityTierArgon targets the Argon quota tier on Antigravity accounts.
	WarmupAntigravityTierArgon = "argon"

	DefaultWarmupCodexModel             = "gpt-5.6-luna"
	DefaultWarmupClaudeModel            = "claude-haiku-5-5"
	DefaultWarmupAntigravityGeminiModel = "gemini-3.8-flash-high"
	DefaultWarmupAntigravityClaudeModel = "claude-sonnet-5-5-high"
	DefaultWarmupAntigravityArgonModel  = "gemini-4-argon-high"
	DefaultWarmupXAIModel               = "grok-4.7-build-fast"
	DefaultWarmupKimiModel              = "kimi-k2.5"
	DefaultWarmupGeminiModel            = "gemini-3.8-flash"
	DefaultWarmupDevinModel             = "swe-2"
	DefaultWarmupMetaModel              = "muse-spark-1.3"

	warmupAccessTokenRefreshLeeway = 60 * time.Second
	defaultWarmupMaxConcurrency    = 4
	maxWarmupConcurrency           = 8
)

// WarmupTarget describes a single model invocation for a credential warmup.
type WarmupTarget struct {
	Tier  string
	Model string
}

// WarmupOptions configures which credentials are warmed up and how each request is built.
type WarmupOptions struct {
	// Providers restricts warmup to matching provider keys. Empty or containing "all" selects all enabled credentials.
	Providers []string
	// Names optionally restricts warmup to specific credential filenames or IDs.
	Names []string
	// AuthIDs optionally restricts warmup to specific credential IDs.
	AuthIDs []string
	// AntigravityTiers selects which Antigravity quota tiers to warm up (gemini, claude, argon, or all; default: gemini).
	AntigravityTiers []string
	// Model overrides the warmup model across all providers when non-empty.
	Model string
	// ProviderModels overrides the default model per provider (or antigravity.<tier>).
	ProviderModels map[string]string
	// Prompt overrides the default warmup prompt when non-empty.
	Prompt string
	// IncludeDisabled includes disabled credentials when true. Defaults to false.
	IncludeDisabled bool
	// ForceRefresh forces OAuth token refresh prior to execution.
	ForceRefresh bool
	// PluginProviders maps lowercase provider names to plugin IDs for the "plugin" scope.
	PluginProviders map[string]string
	// MaxConcurrency bounds parallel credential warmups. Defaults to 4.
	MaxConcurrency int
}

// WarmupItemResult records the outcome of a single warmup target invocation.
type WarmupItemResult struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	AuthIndex    string `json:"auth_index,omitempty"`
	Provider     string `json:"provider"`
	Tier         string `json:"tier,omitempty"`
	Model        string `json:"model"`
	Success      bool   `json:"success"`
	Skipped      bool   `json:"skipped,omitempty"`
	Refreshed    bool   `json:"refreshed,omitempty"`
	StatusCode   int    `json:"status_code,omitempty"`
	DurationMs   int64  `json:"duration_ms,omitempty"`
	ReplyPreview string `json:"reply_preview,omitempty"`
	Note         string `json:"note,omitempty"`
	Error        string `json:"error,omitempty"`
}

// WarmupSummary aggregates per-target results for a credential warmup run.
type WarmupSummary struct {
	Status           string             `json:"status"`
	Scope            string             `json:"scope"`
	TotalCredentials int                `json:"total_credentials"`
	TotalTargets     int                `json:"total_targets"`
	Succeeded        int                `json:"succeeded"`
	Failed           int                `json:"failed"`
	Skipped          int                `json:"skipped"`
	Refreshed        int                `json:"refreshed"`
	Results          []WarmupItemResult `json:"results"`
}

// NormalizeWarmupProvider canonicalizes provider aliases used across CLI, management API, and WebUI tabs.
func NormalizeWarmupProvider(provider string) string {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "anthropic":
		return "claude"
	case "kimi-ai", "kimi.ai", "kimi.com":
		return "kimi"
	case "grok":
		return "xai"
	case "github-copilot":
		return "copilot"
	case "google_ultra":
		return "google-ultra"
	default:
		return p
	}
}

// NormalizeWarmupAntigravityModel maps shorthand Antigravity model names to their canonical thinking variants.
func NormalizeWarmupAntigravityModel(name string) string {
	trimmed := strings.TrimSpace(name)
	switch trimmed {
	case "gemini-3.8.flash-high", "gemini-3.8-flash":
		return DefaultWarmupAntigravityGeminiModel
	case "claude-sonnet-5-5":
		return DefaultWarmupAntigravityClaudeModel
	case "gemini-4-argon":
		return DefaultWarmupAntigravityArgonModel
	default:
		return trimmed
	}
}

// ParseWarmupAntigravityTiers expands and deduplicates Antigravity tier selectors.
// Defaults to ["gemini"] when empty.
func ParseWarmupAntigravityTiers(raw []string) []string {
	var result []string
	seen := make(map[string]bool)
	add := func(tier string) {
		tier = strings.ToLower(strings.TrimSpace(tier))
		if tier == "" || seen[tier] {
			return
		}
		seen[tier] = true
		result = append(result, tier)
	}

	for _, entry := range raw {
		for _, part := range strings.Split(entry, ",") {
			part = strings.ToLower(strings.TrimSpace(part))
			switch part {
			case "":
				continue
			case "all":
				add(WarmupAntigravityTierGemini)
				add(WarmupAntigravityTierClaude)
				add(WarmupAntigravityTierArgon)
			case WarmupAntigravityTierGemini, WarmupAntigravityTierClaude, WarmupAntigravityTierArgon:
				add(part)
			default:
				add(part)
			}
		}
	}
	if len(result) == 0 {
		return []string{WarmupAntigravityTierGemini}
	}
	return result
}

// AdjustAntigravityWarmupModel applies account capability fallback rules for Antigravity warmup tiers.
func AdjustAntigravityWarmupModel(auth *Auth, tier, requestedModel string) (string, string) {
	if auth == nil || auth.Metadata == nil {
		return requestedModel, ""
	}
	hints, ok := auth.Metadata["antigravity_capability_hints"].(map[string]any)
	if !ok || hints == nil {
		return requestedModel, ""
	}
	modelIDsRaw, okList := hints["model_ids"].([]any)
	if !okList || len(modelIDsRaw) == 0 {
		return requestedModel, ""
	}
	supported := make(map[string]bool, len(modelIDsRaw))
	for _, m := range modelIDsRaw {
		if s, okStr := m.(string); okStr {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				supported[trimmed] = true
			}
		}
	}
	if len(supported) == 0 || supported[requestedModel] {
		return requestedModel, ""
	}

	if tier == WarmupAntigravityTierClaude {
		for _, fallback := range []string{"claude-sonnet-4-6", "claude-opus-4-6-thinking"} {
			if supported[fallback] {
				return fallback, fmt.Sprintf("fallback to %s (%s not in account capabilities)", fallback, requestedModel)
			}
		}
	}
	if tier == WarmupAntigravityTierArgon && supported["gemini-4-argon-disabled"] {
		return requestedModel, "argon is disabled for this account in Google capabilities"
	}
	return requestedModel, ""
}

// ResolveWarmupTargets computes the model targets for a single credential.
func ResolveWarmupTargets(auth *Auth, opts WarmupOptions) []WarmupTarget {
	if auth == nil {
		return nil
	}
	provider := NormalizeWarmupProvider(auth.Provider)
	providerOverrides := normalizeWarmupProviderModelMap(opts.ProviderModels)
	globalOverride := normalizeWarmupModelName(opts.Model)

	if provider != "antigravity" {
		if model, ok := providerOverrides[provider]; ok && model != "" {
			return []WarmupTarget{{Model: model}}
		}
		if rawProvider := strings.ToLower(strings.TrimSpace(auth.Provider)); rawProvider != "" && rawProvider != provider {
			if model, ok := providerOverrides[rawProvider]; ok && model != "" {
				return []WarmupTarget{{Model: model}}
			}
		}
		if globalOverride != "" {
			return []WarmupTarget{{Model: globalOverride}}
		}
		if def := defaultWarmupModelForProvider(provider); def != "" {
			return []WarmupTarget{{Model: def}}
		}
		if selected := selectVerifyInferenceModel(registry.GetGlobalRegistry().GetModelsForClient(auth.ID)); selected != "" {
			return []WarmupTarget{{Model: selected}}
		}
		return []WarmupTarget{{Model: ""}}
	}

	if globalOverride != "" {
		return []WarmupTarget{{Model: NormalizeWarmupAntigravityModel(globalOverride)}}
	}
	if override, ok := providerOverrides["antigravity"]; ok && override != "" {
		return []WarmupTarget{{Tier: WarmupAntigravityTierGemini, Model: NormalizeWarmupAntigravityModel(override)}}
	}

	tiers := ParseWarmupAntigravityTiers(opts.AntigravityTiers)
	targets := make([]WarmupTarget, 0, len(tiers))
	for _, tier := range tiers {
		model := defaultAntigravityModelForTier(tier)
		if override, ok := providerOverrides["antigravity."+tier]; ok && override != "" {
			model = NormalizeWarmupAntigravityModel(override)
		}
		targets = append(targets, WarmupTarget{Tier: tier, Model: model})
	}
	return targets
}

// SelectWarmupAuths filters candidate credentials by warmup scope and returns
// the selected credentials along with the count of matching disabled credentials skipped.
func SelectWarmupAuths(auths []*Auth, opts WarmupOptions) (selected []*Auth, skippedDisabled int) {
	scopeAll, allowedProviders, wantPlugin := parseWarmupProviderScope(opts.Providers)
	nameFilter := makeStringSetLower(opts.Names)
	idFilter := makeStringSetLower(opts.AuthIDs)
	explicitTarget := len(nameFilter) > 0 || len(idFilter) > 0

	for _, a := range auths {
		if a == nil {
			continue
		}
		if !explicitTarget && isExcludedStaticWarmupAuth(a) {
			continue
		}
		if !matchesWarmupProviderScope(a, scopeAll, allowedProviders, wantPlugin, opts.PluginProviders) {
			continue
		}
		if explicitTarget && !matchesWarmupIdentityFilter(a, nameFilter, idFilter) {
			continue
		}
		if (a.Disabled || a.Status == StatusDisabled) && !opts.IncludeDisabled {
			skippedDisabled++
			continue
		}
		selected = append(selected, a)
	}

	sort.SliceStable(selected, func(i, j int) bool {
		pi := NormalizeWarmupProvider(selected[i].Provider)
		pj := NormalizeWarmupProvider(selected[j].Provider)
		if pi != pj {
			return pi < pj
		}
		ni := warmupAuthDisplayName(selected[i])
		nj := warmupAuthDisplayName(selected[j])
		if ni != nj {
			return ni < nj
		}
		return selected[i].ID < selected[j].ID
	})
	return selected, skippedDisabled
}

// WarmupCredentials warms up matching credentials managed by m using the native provider executors.
func (m *Manager) WarmupCredentials(ctx context.Context, opts WarmupOptions) WarmupSummary {
	summary := WarmupSummary{
		Status:  "ok",
		Scope:   formatWarmupScope(opts.Providers),
		Results: make([]WarmupItemResult, 0),
	}
	if m == nil {
		summary.Status = "error"
		return summary
	}
	if ctx == nil {
		ctx = context.Background()
	}

	promptText := strings.TrimSpace(opts.Prompt)
	if promptText == "" {
		promptText = DefaultWarmupPrompt
	}

	candidates := m.List()
	selected, skippedDisabled := SelectWarmupAuths(candidates, opts)
	summary.TotalCredentials = len(selected)
	summary.Skipped = skippedDisabled
	if len(selected) == 0 {
		return summary
	}

	workers := opts.MaxConcurrency
	if workers <= 0 {
		workers = defaultWarmupMaxConcurrency
	}
	if workers > maxWarmupConcurrency {
		workers = maxWarmupConcurrency
	}
	if workers > len(selected) {
		workers = len(selected)
	}

	perAuthResults := make([][]WarmupItemResult, len(selected))

	type warmupJob struct {
		index int
		auth  *Auth
	}
	jobs := make(chan warmupJob, len(selected))
	for i, auth := range selected {
		jobs <- warmupJob{index: i, auth: auth}
	}
	close(jobs)

	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for job := range jobs {
				perAuthResults[job.index] = m.warmupSingleAuth(ctx, job.auth, opts, promptText)
			}
		}()
	}
	wg.Wait()

	for _, batch := range perAuthResults {
		for _, item := range batch {
			summary.Results = append(summary.Results, item)
			summary.TotalTargets++
			if item.Refreshed {
				summary.Refreshed++
			}
			if item.Skipped {
				summary.Skipped++
			} else if item.Success {
				summary.Succeeded++
			} else {
				summary.Failed++
			}
		}
	}

	if summary.Failed > 0 {
		if summary.Succeeded > 0 {
			summary.Status = "partial"
		} else {
			summary.Status = "error"
		}
	}
	return summary
}

func (m *Manager) warmupSingleAuth(ctx context.Context, auth *Auth, opts WarmupOptions, promptText string) []WarmupItemResult {
	if auth == nil {
		return nil
	}
	auth.EnsureIndex()
	provider := NormalizeWarmupProvider(auth.Provider)
	name := warmupAuthDisplayName(auth)
	targets := ResolveWarmupTargets(auth, opts)
	if len(targets) == 0 {
		return nil
	}

	results := make([]WarmupItemResult, 0, len(targets))
	current := auth.Clone()

	for _, target := range targets {
		item := WarmupItemResult{
			ID:        current.ID,
			Name:      name,
			AuthIndex: current.Index,
			Provider:  provider,
			Tier:      target.Tier,
			Model:     target.Model,
		}

		if errCtx := ctx.Err(); errCtx != nil {
			item.Error = SanitizeRenewalMessage(errCtx.Error())
			results = append(results, item)
			continue
		}

		if current.RequiresSignIn {
			item.StatusCode = http.StatusConflict
			item.Error = "credential requires sign-in before warmup"
			results = append(results, item)
			continue
		}

		targetModel := target.Model
		if provider == "antigravity" {
			var note string
			targetModel, note = AdjustAntigravityWarmupModel(current, target.Tier, targetModel)
			item.Model = targetModel
			item.Note = note
		}
		if strings.TrimSpace(targetModel) == "" {
			item.StatusCode = http.StatusBadRequest
			item.Error = fmt.Sprintf("no warmup model available for provider %q", provider)
			results = append(results, item)
			continue
		}

		updated, outcome := m.executeWarmupTarget(ctx, current, targetModel, promptText, opts.ForceRefresh)
		if updated != nil {
			current = updated
		}
		item.Refreshed = outcome.refreshed
		item.StatusCode = outcome.statusCode
		item.DurationMs = outcome.duration.Milliseconds()
		item.ReplyPreview = outcome.replyPreview
		if outcome.err != nil {
			item.Success = false
			item.Error = SanitizeRenewalMessage(outcome.err.Error())
		} else {
			item.Success = true
			if item.StatusCode == 0 {
				item.StatusCode = http.StatusOK
			}
		}
		results = append(results, item)
	}

	return results
}

type warmupExecOutcome struct {
	refreshed    bool
	statusCode   int
	replyPreview string
	duration     time.Duration
	err          error
}

func (m *Manager) executeWarmupTarget(
	ctx context.Context,
	auth *Auth,
	targetModel string,
	promptText string,
	forceRefresh bool,
) (*Auth, warmupExecOutcome) {
	var outcome warmupExecOutcome
	current := auth.Clone()
	now := time.Now()

	executorKey := executorKeyFromAuth(current)
	if executorKey == "" {
		executorKey = strings.ToLower(strings.TrimSpace(current.Provider))
	}
	m.mu.RLock()
	baseExecutor, okExec := m.executorLocked(executorKey)
	m.mu.RUnlock()
	if !okExec || baseExecutor == nil {
		outcome.statusCode = http.StatusBadRequest
		outcome.err = fmt.Errorf("executor not registered for provider %q", current.Provider)
		return current, outcome
	}

	didRefresh := false
	if forceRefresh || needsWarmupTokenRefresh(current, now) {
		refreshed, errRefresh := m.ForceRefreshAuth(ctx, current.ID)
		if errRefresh != nil {
			outcome.statusCode = warmupStatusCodeFromError(errRefresh)
			outcome.err = fmt.Errorf("refresh token: %w", errRefresh)
			return current, outcome
		}
		if refreshed != nil {
			current = refreshed.Clone()
			outcome.refreshed = true
			didRefresh = true
		}
	}

	baseCtx := m.WithAuthTransport(ctx, current)
	execCtx := m.newUpstreamAttemptContext(baseCtx)

	prepared, errPrepare := m.prepareRequestAuthAtVersion(execCtx, baseExecutor, current, current.RegistrationEpoch, current.CredentialVersion)
	if errPrepare != nil {
		outcome.statusCode = warmupStatusCodeFromError(errPrepare)
		outcome.err = fmt.Errorf("prepare credential: %w", errPrepare)
		return current, outcome
	}
	if prepared != nil {
		current = prepared.Clone()
	}

	exec := executorForAuth(baseExecutor, current)
	payload := buildWarmupPayload(targetModel, promptText)
	req := cliproxyexecutor.Request{
		Model:   targetModel,
		Payload: payload,
		Format:  sdktranslator.FormatOpenAI,
	}
	execOpts := cliproxyexecutor.Options{
		Stream:          false,
		SourceFormat:    sdktranslator.FormatOpenAI,
		ResponseFormat:  sdktranslator.FormatOpenAI,
		OriginalRequest: payload,
	}

	start := time.Now()
	respPayload, errExec := runWarmupExecution(execCtx, exec, current, req, execOpts)
	outcome.duration = time.Since(start)

	if errExec != nil && !didRefresh && isWarmupUnauthorized(errExec) && authHasRefreshCredential(current) {
		if refreshed, errRefresh := m.ForceRefreshAuth(ctx, current.ID); errRefresh == nil && refreshed != nil {
			current = refreshed.Clone()
			outcome.refreshed = true
			baseCtx = m.WithAuthTransport(ctx, current)
			execCtx = m.newUpstreamAttemptContext(baseCtx)
			if prepRetry, errPrepRetry := m.prepareRequestAuthAtVersion(execCtx, baseExecutor, current, current.RegistrationEpoch, current.CredentialVersion); errPrepRetry == nil && prepRetry != nil {
				current = prepRetry.Clone()
			}
			exec = executorForAuth(baseExecutor, current)
			startRetry := time.Now()
			respPayload, errExec = runWarmupExecution(execCtx, exec, current, req, execOpts)
			outcome.duration = time.Since(startRetry)
		}
	}

	if errExec != nil {
		outcome.statusCode = warmupStatusCodeFromError(errExec)
		outcome.err = errExec
		return current, outcome
	}

	outcome.statusCode = http.StatusOK
	outcome.replyPreview = extractWarmupReplyPreview(respPayload)
	return current, outcome
}

func runWarmupExecution(
	ctx context.Context,
	exec ProviderExecutor,
	auth *Auth,
	req cliproxyexecutor.Request,
	opts cliproxyexecutor.Options,
) ([]byte, error) {
	resp, errExec := exec.Execute(ctx, auth, req, opts)
	if errExec == nil {
		return resp.Payload, nil
	}
	if rerr := resultErrorFromError(errExec); rerr != nil && rerr.HTTPStatus == http.StatusNotImplemented {
		streamOpts := opts
		streamOpts.Stream = true
		streamRes, errStream := exec.ExecuteStream(ctx, auth, req, streamOpts)
		if errStream != nil {
			return nil, errStream
		}
		if streamRes == nil || streamRes.Chunks == nil {
			return nil, nil
		}
		var lastPayload []byte
		var chunkErr error
		for {
			select {
			case <-ctx.Done():
				discardStreamChunks(streamRes.Chunks)
				return lastPayload, ctx.Err()
			case chunk, ok := <-streamRes.Chunks:
				if !ok {
					return lastPayload, chunkErr
				}
				if chunk.Err != nil && chunkErr == nil {
					chunkErr = chunk.Err
				}
				if len(chunk.Payload) > 0 {
					lastPayload = chunk.Payload
				}
			}
		}
	}
	return nil, errExec
}

func buildWarmupPayload(modelName, promptText string) []byte {
	doc := ojson.NewDocString(`{"model":"","messages":[{"role":"user","content":""}]}`)
	_ = doc.Set("model", modelName)
	_ = doc.Set("messages.0.content", promptText)
	return doc.Bytes()
}

func extractWarmupReplyPreview(payload []byte) string {
	if len(payload) == 0 {
		return "Response completed"
	}
	for _, path := range []string{
		"choices.0.message.content",
		"choices.0.message.reasoning_content",
		"output_text",
	} {
		val := strings.TrimSpace(ojson.GetBytes(payload, path).String())
		if val != "" {
			val = strings.Join(strings.Fields(val), " ")
			runes := []rune(val)
			if len(runes) > 80 {
				val = string(runes[:80]) + "..."
			}
			return val
		}
	}
	return "Response completed"
}

func needsWarmupTokenRefresh(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		_, _, needOuter := CodexOuterNeedsRefresh(auth, now)
		_, _, needSIWC := CodexSIWCNeedsRefresh(auth, now)
		if needOuter || needSIWC {
			return true
		}
	}
	if exp, ok := auth.ExpirationTime(); ok && !exp.IsZero() {
		if !now.Add(warmupAccessTokenRefreshLeeway).Before(exp) {
			return authHasRefreshCredential(auth)
		}
	}
	if !auth.HasValidAccessToken(now) && authHasRefreshCredential(auth) {
		return true
	}
	return false
}

func isWarmupUnauthorized(err error) bool {
	if err == nil {
		return false
	}
	if warmupStatusCodeFromError(err) == http.StatusUnauthorized {
		return true
	}
	return isUnauthorizedError(err)
}

func warmupStatusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	if rerr := resultErrorFromError(err); rerr != nil && rerr.HTTPStatus > 0 {
		return rerr.HTTPStatus
	}
	var sc interface{ StatusCode() int }
	if errors.As(err, &sc) && sc != nil && sc.StatusCode() > 0 {
		return sc.StatusCode()
	}
	var hc interface{ HTTPStatus() int }
	if errors.As(err, &hc) && hc != nil && hc.HTTPStatus() > 0 {
		return hc.HTTPStatus()
	}
	var hsc interface{ HTTPStatusCode() int }
	if errors.As(err, &hsc) && hsc != nil && hsc.HTTPStatusCode() > 0 {
		return hsc.HTTPStatusCode()
	}
	return 0
}

func defaultWarmupModelForProvider(provider string) string {
	switch NormalizeWarmupProvider(provider) {
	case "codex":
		return DefaultWarmupCodexModel
	case "claude":
		return DefaultWarmupClaudeModel
	case "antigravity":
		return DefaultWarmupAntigravityGeminiModel
	case "xai":
		return DefaultWarmupXAIModel
	case "kimi":
		return DefaultWarmupKimiModel
	case "gemini", "vertex", "aistudio":
		return DefaultWarmupGeminiModel
	case "devin":
		return DefaultWarmupDevinModel
	case "meta":
		return DefaultWarmupMetaModel
	default:
		return ""
	}
}

func defaultAntigravityModelForTier(tier string) string {
	switch strings.ToLower(strings.TrimSpace(tier)) {
	case WarmupAntigravityTierClaude:
		return DefaultWarmupAntigravityClaudeModel
	case WarmupAntigravityTierArgon:
		return DefaultWarmupAntigravityArgonModel
	default:
		return DefaultWarmupAntigravityGeminiModel
	}
}

func normalizeWarmupModelName(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "gemini-3.8.flash-high" {
		return DefaultWarmupAntigravityGeminiModel
	}
	return trimmed
}

func normalizeWarmupProviderModelMap(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	out := make(map[string]string, len(input))
	for rawKey, rawVal := range input {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		val := normalizeWarmupModelName(rawVal)
		if key == "" || val == "" {
			continue
		}
		if strings.HasPrefix(key, "antigravity.") {
			out[key] = NormalizeWarmupAntigravityModel(val)
			continue
		}
		out[NormalizeWarmupProvider(key)] = val
	}
	return out
}

func parseWarmupProviderScope(providers []string) (scopeAll bool, allowed map[string]struct{}, wantPlugin bool) {
	allowed = make(map[string]struct{})
	for _, entry := range providers {
		for _, part := range strings.Split(entry, ",") {
			trimmed := strings.ToLower(strings.TrimSpace(part))
			if trimmed == "" {
				continue
			}
			if trimmed == "all" {
				return true, nil, false
			}
			if trimmed == "plugin" {
				wantPlugin = true
				continue
			}
			allowed[trimmed] = struct{}{}
			allowed[NormalizeWarmupProvider(trimmed)] = struct{}{}
		}
	}
	if len(allowed) == 0 && !wantPlugin {
		return true, nil, false
	}
	return false, allowed, wantPlugin
}

func formatWarmupScope(providers []string) string {
	scopeAll, _, wantPlugin := parseWarmupProviderScope(providers)
	if scopeAll {
		return "all"
	}
	seen := make(map[string]bool)
	ordered := make([]string, 0, len(providers))
	for _, entry := range providers {
		for _, part := range strings.Split(entry, ",") {
			norm := NormalizeWarmupProvider(part)
			if norm == "" || seen[norm] {
				continue
			}
			seen[norm] = true
			ordered = append(ordered, norm)
		}
	}
	if len(ordered) == 0 && wantPlugin {
		return "plugin"
	}
	return strings.Join(ordered, ",")
}

func matchesWarmupProviderScope(
	auth *Auth,
	scopeAll bool,
	allowed map[string]struct{},
	wantPlugin bool,
	pluginProviders map[string]string,
) bool {
	if auth == nil {
		return false
	}
	if scopeAll {
		return true
	}
	rawProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
	normProvider := NormalizeWarmupProvider(rawProvider)
	if wantPlugin && isWarmupPluginAuth(auth, pluginProviders) {
		return true
	}
	if _, ok := allowed[normProvider]; ok {
		return true
	}
	if _, ok := allowed[rawProvider]; ok {
		return true
	}
	return false
}

func isWarmupPluginAuth(auth *Auth, pluginProviders map[string]string) bool {
	if auth == nil {
		return false
	}
	rawProvider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if len(pluginProviders) > 0 && rawProvider != "" {
		if pluginID := strings.TrimSpace(pluginProviders[rawProvider]); pluginID != "" {
			return true
		}
	}
	if auth.Metadata != nil {
		if probe, ok := auth.Metadata["quota_probe"]; ok && probe != nil {
			return true
		}
	}
	if auth.Attributes != nil {
		if strings.TrimSpace(auth.Attributes["plugin_id"]) != "" {
			return true
		}
	}
	return false
}

func isExcludedStaticWarmupAuth(auth *Auth) bool {
	if auth == nil {
		return true
	}
	if strings.EqualFold(authAttribute(auth, AttributeRuntimeOnly), "true") {
		return true
	}
	if auth.AuthKind() == AuthKindAPIKey {
		return true
	}
	if auth.AuthSourceKind() == AuthSourceConfig {
		return true
	}
	return false
}

func matchesWarmupIdentityFilter(auth *Auth, nameFilter, idFilter map[string]struct{}) bool {
	if auth == nil {
		return false
	}
	if len(idFilter) > 0 {
		if _, ok := idFilter[strings.ToLower(strings.TrimSpace(auth.ID))]; ok {
			return true
		}
	}
	if len(nameFilter) > 0 {
		candidates := []string{
			strings.ToLower(strings.TrimSpace(auth.ID)),
			strings.ToLower(strings.TrimSpace(auth.FileName)),
			strings.ToLower(strings.TrimSpace(filepath.Base(auth.FileName))),
		}
		for _, cand := range candidates {
			if cand != "" {
				if _, ok := nameFilter[cand]; ok {
					return true
				}
			}
		}
	}
	return false
}

func warmupAuthDisplayName(auth *Auth) string {
	if auth == nil {
		return ""
	}
	if name := strings.TrimSpace(auth.FileName); name != "" {
		return filepath.Base(name)
	}
	return strings.TrimSpace(auth.ID)
}

func makeStringSetLower(values []string) map[string]struct{} {
	if len(values) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if trimmed := strings.ToLower(strings.TrimSpace(value)); trimmed != "" {
			set[trimmed] = struct{}{}
		}
	}
	if len(set) == 0 {
		return nil
	}
	return set
}
