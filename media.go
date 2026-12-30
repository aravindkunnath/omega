package main

// Images and PDFs. They are kept in the shape the Claude API takes them,
// {"type":"image"|"document","source":{...}}, and converted for other APIs. You
// attach one with @path in a prompt; a tool returns one as a content block.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

const (
	maxImage    = 3_750_000 // the APIs take 5 MB once encoded
	maxDocument = 20 << 20
	maxAttached = 20 << 20 // in one prompt or tool result
)

// sniff tells a file's type from its first bytes, "" if it cannot be sent.
func sniff(b []byte) string {
	for magic, mime := range map[string]string{"\x89PNG\r\n\x1a\n": "image/png", "\xff\xd8\xff": "image/jpeg",
		"GIF87a": "image/gif", "GIF89a": "image/gif", "%PDF-": "application/pdf"} {
		if bytes.HasPrefix(b, []byte(magic)) {
			return mime
		}
	}
	if len(b) > 12 && string(b[:4]) == "RIFF" && string(b[8:12]) == "WEBP" {
		return "image/webp"
	}
	return ""
}

type media struct {
	Type   string `json:"type"`
	Title  string `json:"title,omitempty"`
	Source struct {
		Type      string `json:"type"`
		MediaType string `json:"media_type"`
		Data      string `json:"data"`
	} `json:"source"`
}

// mediaBlock makes the block for a file's content, if it can be sent.
func mediaBlock(data []byte, name string) (Block, error) {
	var m media
	m.Type, m.Source.Type, m.Source.MediaType = "image", "base64", sniff(data)
	limit := maxImage
	switch m.Source.MediaType {
	case "":
		return Block{}, fmt.Errorf("%s is not a PNG, JPEG, GIF, WebP or PDF", name)
	case "application/pdf":
		m.Type, m.Title, limit = "document", name, maxDocument
	}
	if len(data) > limit {
		return Block{}, fmt.Errorf("%s is too large to send: %d bytes, the limit is %d", name, len(data), limit)
	}
	m.Source.Data = base64.StdEncoding.EncodeToString(data)
	raw, err := json.Marshal(m)
	return Block{Type: m.Type, raw: raw}, err
}

func isMedia(b Block) bool { return b.Type == "image" || b.Type == "document" }

func asMedia(b Block) (m media) {
	json.Unmarshal(b.raw, &m)
	return m
}

var mention = regexp.MustCompile(`(?:^|\s)@(?:"([^"]+)"|(\S+))`)

// attachments reads the images and PDFs a prompt names with @path, or
// @"a path with spaces". Anything else after an @ is left as text.
func attachments(prompt string) (blocks []Block, names []string, err error) {
	total := 0
	for _, m := range mention.FindAllStringSubmatch(prompt, -1) {
		path := m[1] + strings.TrimRight(m[2], ".,;:!?)")
		switch strings.ToLower(filepath.Ext(path)) {
		case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".pdf":
		default:
			continue
		}
		if rest, ok := strings.CutPrefix(path, "~/"); ok {
			home, _ := os.UserHomeDir()
			path = filepath.Join(home, rest)
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if total += int(info.Size()); total > maxAttached {
			return nil, nil, fmt.Errorf("the attached files are over %d bytes together", maxAttached)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return nil, nil, err
		}
		b, err := mediaBlock(data, filepath.Base(path))
		if err != nil {
			return nil, nil, err
		}
		blocks, names = append(blocks, b), append(names, filepath.Base(path))
	}
	return blocks, names, nil
}

// withFiles puts the files of tool results where the Claude API wants them: in
// the result's content.
func withFiles(msgs []Message) []Message {
	out := make([]Message, len(msgs))
	for i, m := range msgs {
		content := make([]Block, len(m.Content))
		for j, b := range m.Content {
			if b.Type == "tool_result" && len(b.Files) > 0 {
				var parts []Block
				if b.Content != "" {
					parts = append(parts, Block{Type: "text", Text: b.Content})
				}
				raw, err := json.Marshal(map[string]any{"type": b.Type, "tool_use_id": b.ToolUseID,
					"is_error": b.IsError, "content": append(parts, b.Files...)})
				if err == nil {
					b = Block{Type: b.Type, ToolUseID: b.ToolUseID, raw: raw}
				}
			}
			content[j] = b
		}
		out[i] = Message{m.Role, content}
	}
	return out
}

// openaiPart is an image or PDF as OpenAI-compatible APIs take it.
func openaiPart(b Block) map[string]any {
	m := asMedia(b)
	url := "data:" + m.Source.MediaType + ";base64," + m.Source.Data
	if m.Type == "document" {
		name := m.Title
		if name == "" {
			name = "document.pdf"
		}
		return map[string]any{"type": "file", "file": map[string]string{"filename": name, "file_data": url}}
	}
	return map[string]any{"type": "image_url", "image_url": map[string]string{"url": url}}
}
