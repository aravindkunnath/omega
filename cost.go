package main

// What a conversation has cost, as its provider reports it: a "cost" in dollars
// with each reply. omega has no price list, so a reply without one is not
// counted.

import "fmt"

// Spend adds up the calls of a conversation.
type Spend struct {
	USD                float64
	counted, uncounted int
}

func (s *Spend) add(r *Response) (usd float64, known bool) {
	if r.Cost == nil {
		s.uncounted++
		return 0, false
	}
	s.USD += *r.Cost
	s.counted++
	return *r.Cost, true
}

// String is "" if no call reported a cost, and ends in "+" if only some did.
func (s Spend) String() string {
	if s.counted == 0 {
		return ""
	}
	out := fmt.Sprintf("$%.2f", s.USD)
	if s.USD > 0 && s.USD < 0.01 {
		out = fmt.Sprintf("$%.4f", s.USD)
	}
	if s.uncounted > 0 {
		out += "+"
	}
	return out
}
