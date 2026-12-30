package main

import (
	"strings"
	"testing"
	"time"
)

func TestAgo(t *testing.T) {
	for d, want := range map[time.Duration]string{
		0: "0s", 59 * time.Second: "59s", time.Minute: "1m", 59*time.Minute + 59*time.Second: "59m", 2*time.Hour + 3*time.Minute: "2h 3m",
	} {
		if got := ago(d); got != want {
			t.Errorf("ago(%v) = %q, want %q", d, got, want)
		}
	}
}

func TestUsage(t *testing.T) {
	m := &tui{model: "p/m", windows: map[string]int{}}
	m.update(usageMsg{40_000, 1_000, "", 0})
	m.update(usageMsg{99_000, 1_000, "", 0})
	if got, want := m.usage(), " | in 139k out 2k | ctx 100k"; got != want {
		t.Errorf("unknown window: %q, want %q", got, want)
	}
	m.update(windowMsg{"p/m", 1_000_000})
	m.update(usageMsg{99_000, 0, "$0.42", 0})
	if got := m.usage(); !strings.Contains(got, "| $0.42 |") {
		t.Errorf("cost missing: %q", got)
	}
	m.cost, m.inTokens = "", m.inTokens-99_000
	if got, want := m.usage(), " | in 139k out 2k | ctx 10% of 1M"; got != want {
		t.Errorf("known window: %q, want %q", got, want)
	}
	m.update(usageMsg{10_000, 0, "", 8_000})
	if got := m.usage(); !strings.Contains(got, "in 149k (8k cached) out 2k") {
		t.Errorf("cached tokens missing: %q", got)
	}
}
