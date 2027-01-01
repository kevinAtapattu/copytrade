package config

import "testing"

func TestMaxPremiumPct(t *testing.T) {
	for raw, want := range map[string]float64{"": 5, "0": 0, "2.5": 2.5, "NaN": 5, "+Inf": 5, "-1": 5, "101": 5, "bad": 5} {
		t.Setenv("EXEC_MAX_PREMIUM_PCT", raw)
		if got := maxPremiumPct(); got != want {
			t.Errorf("%q: got %v, want %v", raw, got, want)
		}
	}
}

func TestMaxMintUSD(t *testing.T) {
	for raw, want := range map[string]float64{"": 40, "0": 0, "25.5": 25.5, "NaN": 40, "+Inf": 40, "-1": 40, "bad": 40} {
		t.Setenv("MAX_MINT_USD", raw)
		if got := maxMintUSD(); got != want {
			t.Errorf("%q: got %v, want %v", raw, got, want)
		}
	}
}
