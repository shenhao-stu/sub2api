package service

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestKimi32FlashPricingAndRouting(t *testing.T) {
	s := &BillingService{fallbackPrices: make(map[string]*ModelPricing)}
	s.initFallbackPricing()
	for _, v := range []string{"k3.2-flash", "kimi-k3.2-flash", "Moonshot/Kimi-K3.2-Flash"} {
		require.False(t, isOpenAIOAuthServableModel(v))
		p := s.getFallbackPricing(v)
		require.NotNil(t, p)
		require.Equal(t, []float64{0.30e-6, 1.2e-6, 0.006e-6, 0.3e-6, 0.6e-6}, []float64{p.InputPricePerToken, p.OutputPricePerToken, p.CacheReadPricePerToken, p.CacheCreation5mPrice, p.CacheCreation1hPrice})
		require.True(t, p.SupportsCacheBreakdown)
	}
	require.NotSame(t, s.getFallbackPricing("kimi-k3.2-flash"), s.getFallbackPricing("kimi-k3"))
	require.NotSame(t, s.getFallbackPricing("kimi-k3.2-flash"), s.getFallbackPricing("k3.2-flash-test"))
}
