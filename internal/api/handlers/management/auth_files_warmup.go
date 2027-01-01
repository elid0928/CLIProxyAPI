package management

import (
	"bytes"
	"io"
	"net/http"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/clienterror"
	coreauth "github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

type warmupCredentialsRequest struct {
	Provider         string            `json:"provider"`
	Providers        []string          `json:"providers"`
	Names            []string          `json:"names"`
	AuthIDs          []string          `json:"auth_ids"`
	AntigravityTiers []string          `json:"antigravity_tiers"`
	Model            string            `json:"model"`
	ProviderModels   map[string]string `json:"provider_models"`
	Prompt           string            `json:"prompt"`
	IncludeDisabled  bool              `json:"include_disabled"`
	ForceRefresh     bool              `json:"force_refresh"`
}

// WarmupCredentialsV8 runs credential warmup across enabled credentials matching
// the requested provider scope (or all enabled credentials when provider is empty or "all").
func (h *Handler) WarmupCredentialsV8(c *gin.Context) {
	if h == nil || h.authManager == nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "core auth manager unavailable"})
		return
	}

	var req warmupCredentialsRequest
	if c.Request != nil && c.Request.Body != nil {
		rawBody, errRead := io.ReadAll(c.Request.Body)
		if errRead != nil {
			c.JSON(clienterror.HTTPStatusFromErrorOr(errRead, http.StatusBadRequest), gin.H{"error": "invalid request body"})
			return
		}
		if len(bytes.TrimSpace(rawBody)) > 0 {
			if errUnmarshal := json.Unmarshal(rawBody, &req); errUnmarshal != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request body: " + errUnmarshal.Error()})
				return
			}
		}
	}

	providers := append([]string(nil), req.Providers...)
	if p := strings.TrimSpace(req.Provider); p != "" {
		providers = append(providers, p)
	}
	if qp := strings.TrimSpace(c.Query("provider")); qp != "" {
		providers = append(providers, qp)
	}

	tiers := append([]string(nil), req.AntigravityTiers...)
	if qt := strings.TrimSpace(c.Query("antigravity_tiers")); qt != "" {
		tiers = append(tiers, qt)
	}

	if strings.EqualFold(strings.TrimSpace(c.Query("include_disabled")), "true") {
		req.IncludeDisabled = true
	}
	if strings.EqualFold(strings.TrimSpace(c.Query("force_refresh")), "true") {
		req.ForceRefresh = true
	}

	ctx := c.Request.Context()
	var pluginProviders map[string]string
	if host := h.pluginHostSnapshot(); host != nil {
		pluginProviders = host.QuotaProviderPluginIDs(ctx)
	}

	summary := h.authManager.WarmupCredentials(ctx, coreauth.WarmupOptions{
		Providers:        providers,
		Names:            req.Names,
		AuthIDs:          req.AuthIDs,
		AntigravityTiers: tiers,
		Model:            req.Model,
		ProviderModels:   req.ProviderModels,
		Prompt:           req.Prompt,
		IncludeDisabled:  req.IncludeDisabled,
		ForceRefresh:     req.ForceRefresh,
		PluginProviders:  pluginProviders,
	})

	c.JSON(http.StatusOK, summary)
}
