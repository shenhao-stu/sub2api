package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/openai"
	"github.com/stretchr/testify/require"
)

func TestGPT62RoutingAndPricing(t *testing.T) {
	s := &BillingService{fallbackPrices: map[string]*ModelPricing{}}
	s.initFallbackPricing()
	boundary := time.Date(2027, 3, 1, 8, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		model                        string
		input, cached, write, output float64
	}{
		{"gpt-6.2-astra", 8, .4, 10, 40}, {"gpt-6.2-sol", 2, .1, 2.5, 10},
	} {
		t.Run(tc.model, func(t *testing.T) {
			require.Contains(t, openai.DefaultModelIDs(), tc.model)
			alias := "openai/" + tc.model + "-high"
			require.Equal(t, tc.model, normalizeCodexModel(alias))
			require.Equal(t, tc.model, NormalizeOpenAICompatRequestedModel(alias))
			require.Equal(t, tc.model, newConfiguredCodexModelDescriptor(tc.model).Slug)
			require.Empty(t, openai.GPT62ModelID(tc.model+"-preview"))
			require.Error(t, validateGPT61CompatRequest([]byte(`{"reasoning":{"effort":"none"}}`), tc.model))
			require.NoError(t, validateGPT61CompatRequest([]byte(`{"reasoning":{"effort":"high"}}`), tc.model))
			p := s.getFallbackPricing(alias)
			require.NotNil(t, p)
			for _, pair := range [][2]float64{{tc.input, p.InputPricePerToken}, {tc.cached, p.CacheReadPricePerToken}, {tc.write, p.CacheCreationPricePerToken}, {tc.output, p.OutputPricePerToken}, {tc.input * 2, p.InputPricePerTokenPriority}} {
				require.InDelta(t, pair[0], pair[1]*1e6, 1e-9)
			}
			for _, v := range []struct {
				at   time.Time
				mult float64
			}{{boundary.Add(-time.Second), 3}, {boundary, 6}} {
				resolved := s.applyModelSpecificPricingPolicyEx(tc.model, p, true, v.at)
				require.Equal(t, v.mult, resolved.UltrafastMultiplier)
				require.NotNil(t, resolved.CacheCreation12hPricePerToken)
				require.InDelta(t, 2*tc.write, *resolved.CacheCreation12hPricePerToken*1e6, 1e-9)
			}
			require.Equal(t, 272000, p.LongContextInputThreshold)
			require.Equal(t, 2.0, p.LongContextInputMultiplier)
			require.Equal(t, 1.5, p.LongContextOutputMultiplier)
			dynamic := (&PricingService{}).matchOpenAIModel(tc.model)
			require.NotNil(t, dynamic)
			require.InDelta(t, tc.input, dynamic.InputCostPerToken*1e6, 1e-9)
		})
	}
}

func TestGPT62CodexManifestDescriptorAndCapabilities(t *testing.T) {
	relayAccount := Account{
		ID:          11,
		Platform:    PlatformOpenAI,
		Type:        AccountTypeAPIKey,
		Credentials: map[string]any{"base_url": "https://relay.example.invalid/v1"},
	}
	svc := &GatewayService{accountRepo: codexModelsVisibilityAccountRepo{byGroup: map[int64][]Account{1: {relayAccount}}}}
	body, err := svc.BuildCodexModelsManifestForGroup(context.Background(), &Group{ID: 1, Platform: PlatformOpenAI}, "", []string{"gpt-6.2-sol", "gpt-6.2-astra"})
	require.NoError(t, err)

	models := decodeCodexManifestModels(t, body)
	require.Len(t, models, 2)
	bySlug := make(map[string]map[string]any, len(models))
	for _, m := range models {
		bySlug[m["slug"].(string)] = m
	}

	for _, tc := range []struct {
		slug          string
		contextWindow float64
	}{
		{"gpt-6.2-sol", 500000},
		{"gpt-6.2-astra", 272000},
	} {
		t.Run(tc.slug, func(t *testing.T) {
			m := bySlug[tc.slug]
			require.NotNil(t, m)
			require.Equal(t, "shell_command", m["shell_type"])
			require.Equal(t, "code_mode_only", m["tool_mode"])
			require.Equal(t, "3000", m["comp_hash"])
			require.Equal(t, "v2", m["multi_agent_version"])
			require.Equal(t, "xhigh", m["multi_agent_reasoning_effort"])
			require.Equal(t, true, m["prefer_websockets"])
			require.Equal(t, true, m["supports_parallel_tool_calls"])
			require.Equal(t, true, m["supports_reasoning_summaries"])
			require.Equal(t, true, m["supports_reasoning_effort_updates"])
			require.Equal(t, false, m["use_responses_lite"])
			require.Equal(t, tc.contextWindow, m["context_window"])
			require.Equal(t, float64(872000), m["max_context_window"])
			require.Equal(t, "low", m["default_reasoning_level"])
			tiers, ok := m["service_tiers"].([]any)
			require.True(t, ok)
			tierIDs := make([]string, 0, len(tiers))
			for _, rawTier := range tiers {
				tierIDs = append(tierIDs, rawTier.(map[string]any)["id"].(string))
			}
			require.Equal(t, []string{"priority", "ultrafast"}, tierIDs)
			mm, ok := m["model_messages"].(map[string]any)
			require.True(t, ok)
			require.Equal(t, openai.CodexBaseInstructionsForModel(tc.slug), strings.TrimSpace(mm["instructions_template"].(string)))
			require.Contains(t, mm["instructions_template"].(string), "functions.exec")
		})
	}
}
