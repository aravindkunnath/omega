package main

import (
	"math"
	"strings"
	"testing"
)

func TestCost(t *testing.T) {
	prices, err := readPrices("prices.json")
	if err != nil {
		t.Fatal(err)
	}
	r := &Response{InTokens: 1_000_000, CacheRead: 600_000, CacheWrite: 200_000, OutTokens: 100_000}
	var s Spend
	// Sonnet 5.6: 0.2M fresh at $2, 0.6M read at $0.10, 0.2M written at $2.50, 0.1M out at $10.
	usd, _ := s.add(prices, "anthropic", "claude-sonnet-5-6", r)
	if math.Abs(usd-1.96) > 1e-9 || s.String() != "$1.96" {
		t.Fatal(usd, s.String())
	}
	if p, ok := priceFor(prices, "anthropic", "claude-haiku-4-5-20251001"); !ok || p.Input != 1 {
		t.Fatal("dated id")
	}
	if _, ok := priceFor(prices, "anthropic", "claude-opus-4-9"); ok {
		t.Fatal("priced an unknown model as another")
	}
	long, _ := priceFor(prices, "anthropic", "claude-haiku-5-5")
	if got := long.cost(&Response{InTokens: 200_000}); math.Abs(got-0.1) > 1e-9 {
		t.Fatal("long prompt", got)
	}
	s.add(prices, "openai", "unknown", r)
	if s.String() != "$1.96+" || (Spend{}).String() != "" {
		t.Fatal(s.String())
	}

	reported, err := openaiStream(strings.NewReader("data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{\"content\":\"a\"}}]}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"cost\":0.004,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n"+
		"data: [DONE]\n\n"), "openrouter", func(string) {}, nil)
	if err != nil || reported.Cost == nil || reported.CacheRead != 3 {
		t.Fatal(err, reported)
	}
	s = Spend{}
	if s.add(nil, "openrouter", "x", reported); s.String() != "$0.0040" {
		t.Fatal(s.String())
	}
}
