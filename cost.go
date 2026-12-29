package main

// What a conversation has cost. A provider's own figure is used when it gives
// one; otherwise the tokens are priced from ~/.omega/prices.json, keyed by
// "provider/model", in dollars per million tokens. A model in neither has no
// cost shown, rather than a wrong one.

import (
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"strings"
)

type Rates struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cache_read"`
	CacheWrite float64 `json:"cache_write"`
}

type Price struct {
	Rates
	// Long, if set, replaces the rates for a request with more input tokens.
	Long *struct {
		Above int `json:"above"`
		Rates
	} `json:"long"`
}

func readPrices(path string) (map[string]Price, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var prices map[string]Price
	if err := json.Unmarshal(b, &prices); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return prices, nil
}

var dated = regexp.MustCompile(`^-\d{8}$`)

// priceFor finds a model's price. A dated id, such as name-20251001, has the
// price of the name.
func priceFor(prices map[string]Price, provider, model string) (Price, bool) {
	key := provider + "/" + model
	if p, ok := prices[key]; ok {
		return p, true
	}
	for name, p := range prices {
		if rest, ok := strings.CutPrefix(key, name); ok && dated.MatchString(rest) {
			return p, true
		}
	}
	return Price{}, false
}

func (p Price) cost(r *Response) float64 {
	rates := p.Rates
	if p.Long != nil && r.InTokens > p.Long.Above {
		rates = p.Long.Rates
	}
	fresh := max(r.InTokens-r.CacheRead-r.CacheWrite, 0)
	return (float64(fresh)*rates.Input + float64(r.CacheRead)*rates.CacheRead +
		float64(r.CacheWrite)*rates.CacheWrite + float64(r.OutTokens)*rates.Output) / 1e6
}

// Spend adds up the calls of a conversation.
type Spend struct {
	USD              float64
	priced, unpriced int
}

func (s *Spend) add(prices map[string]Price, provider, model string, r *Response) (usd float64, known bool) {
	if r.Cost != nil {
		usd, known = *r.Cost, true
	} else if p, ok := priceFor(prices, provider, model); ok {
		usd, known = p.cost(r), true
	}
	if known {
		s.USD += usd
		s.priced++
	} else {
		s.unpriced++
	}
	return usd, known
}

// String is "" if nothing could be priced, and ends in "+" if only some could.
func (s Spend) String() string {
	if s.priced == 0 {
		return ""
	}
	out := fmt.Sprintf("$%.2f", s.USD)
	if s.USD > 0 && s.USD < 0.01 {
		out = fmt.Sprintf("$%.4f", s.USD)
	}
	if s.unpriced > 0 {
		out += "+"
	}
	return out
}
