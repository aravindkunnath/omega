package main

// Server-sent events: rebuilding a model reply that arrives in pieces.

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
)

var errCutOff = errors.New("the model's reply stream ended early")

// events calls fn with the data of each event until fn says stop or the stream
// ends. Both model APIs put one whole JSON value on each data line.
func events(r io.Reader, fn func(data []byte) (stop bool, err error)) error {
	br := bufio.NewReader(r)
	for {
		line, err := br.ReadString('\n')
		if data, ok := strings.CutPrefix(line, "data:"); ok && strings.HasSuffix(line, "\n") {
			if stop, err := fn([]byte(strings.TrimSpace(data))); stop || err != nil {
				return err
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

// toolInput returns a tool call's arguments as JSON.
func toolInput(args string) json.RawMessage {
	if args == "" {
		return json.RawMessage(`{}`)
	}
	if !json.Valid([]byte(args)) { // let the tool report it, so the model can retry
		in, _ := json.Marshal(map[string]string{"_malformed_arguments": args})
		return in
	}
	return json.RawMessage(args)
}

type usage struct {
	In     int `json:"input_tokens"`
	Out    int `json:"output_tokens"`
	Read   int `json:"cache_read_input_tokens"`
	Create int `json:"cache_creation_input_tokens"`
}

func anthropicStream(r io.Reader, delta, think func(string)) (*Response, error) {
	// Blocks stay as maps so that types we do not model keep all their fields.
	blocks := map[int]map[string]any{}
	args := map[int]*strings.Builder{}
	var u usage
	res := &Response{}
	wroteText, wroteThink, done := false, false, false

	err := events(r, func(data []byte) (bool, error) {
		var e struct {
			Type    string         `json:"type"`
			Index   int            `json:"index"`
			Block   map[string]any `json:"content_block"`
			Message struct {
				Usage usage `json:"usage"`
			} `json:"message"`
			Delta struct {
				Type      string `json:"type"`
				Text      string `json:"text"`
				JSON      string `json:"partial_json"`
				Thinking  string `json:"thinking"`
				Signature string `json:"signature"`
				Stop      string `json:"stop_reason"`
			} `json:"delta"`
			Usage struct {
				Out int `json:"output_tokens"`
			} `json:"usage"`
			Error struct {
				Type    string `json:"type"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return false, fmt.Errorf("bad stream event: %w", err)
		}
		extend := func(field, more string) {
			if b := blocks[e.Index]; b != nil {
				old, _ := b[field].(string)
				b[field] = old + more
			}
		}
		switch e.Type {
		case "message_start":
			u = e.Message.Usage
		case "content_block_start":
			blocks[e.Index] = e.Block
			if e.Block["type"] == "text" && wroteText {
				delta("\n\n")
			}
			if e.Block["type"] == "thinking" && wroteThink && think != nil {
				think("\n\n")
			}
		case "content_block_delta":
			switch e.Delta.Type {
			case "text_delta":
				extend("text", e.Delta.Text)
				if e.Delta.Text != "" {
					wroteText = true
					delta(e.Delta.Text)
				}
			case "input_json_delta":
				if args[e.Index] == nil {
					args[e.Index] = &strings.Builder{}
				}
				args[e.Index].WriteString(e.Delta.JSON)
			case "thinking_delta":
				extend("thinking", e.Delta.Thinking)
				if e.Delta.Thinking != "" && think != nil {
					wroteThink = true
					think(e.Delta.Thinking)
				}
			case "signature_delta":
				extend("signature", e.Delta.Signature)
			}
		case "message_delta":
			res.Stop, u.Out = e.Delta.Stop, e.Usage.Out
		case "message_stop":
			done = true
			return true, nil
		case "error":
			return false, fmt.Errorf("model API error: %s: %s", e.Error.Type, e.Error.Message)
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if !done {
		return nil, errCutOff
	}
	for _, i := range sortedKeys(blocks) {
		if a := args[i]; a != nil {
			blocks[i]["input"] = toolInput(a.String())
		}
		raw, err := json.Marshal(blocks[i])
		if err != nil {
			return nil, err
		}
		var b Block
		if err := json.Unmarshal(raw, &b); err != nil {
			return nil, err
		}
		res.Content = append(res.Content, b)
	}
	res.InTokens, res.OutTokens = u.In+u.Read+u.Create, u.Out
	res.CacheRead, res.CacheWrite = u.Read, u.Create
	return res, nil
}

func openaiStream(r io.Reader, provider string, delta, think func(string)) (*Response, error) {
	var text strings.Builder
	calls := map[int]*oaCall{}
	res := &Response{}

	err := events(r, func(data []byte) (bool, error) {
		if string(data) == "[DONE]" {
			return true, nil
		}
		var e struct {
			Choices []struct {
				Finish string `json:"finish_reason"`
				Delta  struct {
					Content string `json:"content"`
					// Reasoning text: OpenRouter and Ollama use the first name, others the second.
					Reasoning        string `json:"reasoning"`
					ReasoningContent string `json:"reasoning_content"`
					Calls            []struct {
						Index int `json:"index"`
						oaCall
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Usage *oaUsage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &e); err != nil {
			return false, fmt.Errorf("bad stream event: %w", err)
		}
		if e.Error != nil {
			return false, fmt.Errorf("model API error: %s", e.Error.Message)
		}
		if e.Usage != nil {
			e.Usage.fill(res, provider)
		}
		if len(e.Choices) == 0 {
			return false, nil
		}
		c := e.Choices[0]
		if c.Finish != "" {
			res.Stop = c.Finish
		}
		if t := c.Delta.Reasoning + c.Delta.ReasoningContent; t != "" && think != nil {
			think(t)
		}
		if c.Delta.Content != "" {
			text.WriteString(c.Delta.Content)
			delta(c.Delta.Content)
		}
		for _, p := range c.Delta.Calls {
			call := calls[p.Index]
			if call == nil {
				call = &oaCall{}
				calls[p.Index] = call
			}
			if p.ID != "" {
				call.ID = p.ID
			}
			if p.Function.Name != "" {
				call.Function.Name = p.Function.Name
			}
			call.Function.Arguments += p.Function.Arguments
		}
		return false, nil
	})
	if err != nil {
		return nil, err
	}
	if res.Stop == "" {
		return nil, errCutOff
	}
	if res.Stop == "length" {
		res.Stop = "max_tokens"
	}
	if text.Len() > 0 {
		res.Content = append(res.Content, Block{Type: "text", Text: text.String()})
	}
	for _, i := range sortedKeys(calls) {
		c := calls[i]
		res.Content = append(res.Content, Block{Type: "tool_use", ID: c.ID, Name: c.Function.Name, Input: toolInput(c.Function.Arguments)})
	}
	return res, nil
}

func sortedKeys[V any](m map[int]V) []int {
	keys := make([]int, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	return keys
}
