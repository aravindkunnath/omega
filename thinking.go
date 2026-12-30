package main

// Newer Claude models reject replayed thinking if the system prompt or tools
// changed since it was written. Both can change here (/prompt, /tools,
// /plugins, a new date on resume), and so can the history (compaction), so each
// thinking block is tagged with what it was written under, and stale ones are
// left out of later requests.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"slices"
)

const prefixKey = "_prefix" // only in session files, never sent to a model

// first is the first message sent. A before_model hook that rewrites history,
// such as compaction, changes it.
func prefixID(system string, tools []Tool, first Message) string {
	b, _ := json.Marshal(struct {
		S string
		T []Tool
		F Message
	}{system, tools, first})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

func isThinking(b Block) bool { return b.Type == "thinking" || b.Type == "redacted_thinking" }

// retag sets (or with "" removes) the tag on a thinking block and returns the
// old one.
func retag(b Block, id string) (Block, string) {
	var m map[string]any
	if json.Unmarshal(b.raw, &m) != nil {
		return b, ""
	}
	old, _ := m[prefixKey].(string)
	delete(m, prefixKey)
	if id != "" {
		m[prefixKey] = id
	}
	if raw, err := json.Marshal(m); err == nil {
		b.raw = raw
	}
	return b, old
}

func stampThinking(blocks []Block, id string) []Block {
	out := slices.Clone(blocks)
	for i, b := range out {
		if isThinking(b) {
			out[i], _ = retag(b, id)
		}
	}
	return out
}

// replayable drops thinking up to the last block written under something else
// (the API wants what is kept to be an unbroken run), and removes the tags.
func replayable(msgs []Message, id string) []Message {
	stale := -1
	for i, m := range msgs {
		for _, b := range m.Content {
			if isThinking(b) {
				if _, old := retag(b, ""); old != id {
					stale = i
				}
			}
		}
	}
	out := make([]Message, 0, len(msgs))
	for i, m := range msgs {
		var keep []Block
		for _, b := range m.Content {
			if isThinking(b) {
				if i <= stale {
					continue
				}
				b, _ = retag(b, "")
			}
			keep = append(keep, b)
		}
		if len(keep) > 0 {
			m.Content = keep
			out = append(out, m)
		}
	}
	return out
}
