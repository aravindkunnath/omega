package main

import (
	"strings"
	"testing"
)

func TestReportedCost(t *testing.T) {
	reported, err := openaiStream(strings.NewReader("data: {\"choices\":[{\"finish_reason\":\"stop\",\"delta\":{\"content\":\"a\"}}]}\n\n"+
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1,\"cost\":0.004,\"prompt_tokens_details\":{\"cached_tokens\":3}}}\n\n"+
		"data: [DONE]\n\n"), "openrouter", func(string) {}, nil)
	if err != nil || reported.Cost == nil || reported.CacheRead != 3 {
		t.Fatal(err, reported)
	}
	var s Spend
	if s.add(reported); s.String() != "$0.0040" {
		t.Fatal(s.String())
	}
	s.add(&Response{})
	if s.String() != "$0.0040+" || (Spend{}).String() != "" {
		t.Fatal(s.String())
	}
}
