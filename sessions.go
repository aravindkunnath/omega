package main

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"
)

func newSessionPath(dir string) string {
	return filepath.Join(dir, time.Now().Format("20060102-150405")+"-"+randHex(2)+".jsonl")
}

// firstPrompt is the start of a session's first message, to tell them apart.
func firstPrompt(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	line, _ := bufio.NewReader(f).ReadBytes('\n')
	var m Message
	if json.Unmarshal(line, &m) != nil || len(m.Content) == 0 {
		return ""
	}
	return clip(clean(strings.Join(strings.Fields(m.Content[0].Text), " ")), 70)
}
