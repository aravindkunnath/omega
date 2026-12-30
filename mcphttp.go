package main

// MCP over HTTP ("Streamable HTTP"). "omega mcp-http <url>" is a plugin that
// passes messages between omega, on stdin and stdout, and the server, so the
// rest of omega treats it as any other MCP server. Logins that need a browser
// (OAuth) are not supported: give a token in a header.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const headersVar = "OMEGA_MCP_HEADERS" // not an argument: others can read those

var varRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

// httpBridge turns a manifest with a url into one that runs the bridge.
func httpBridge(m Manifest) (Manifest, []string, error) {
	u, err := url.Parse(m.URL)
	if err != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "http" {
		return m, nil, fmt.Errorf("url must be an http or https address")
	}
	if len(m.Command) > 0 || m.Protocol != "" && m.Protocol != "mcp" {
		return m, nil, errors.New("a plugin with a url is an MCP server: leave out command and protocol")
	}
	headers := map[string]string{}
	for name, value := range m.Headers {
		var missing string
		headers[name] = varRef.ReplaceAllStringFunc(value, func(ref string) string {
			key := ref[2 : len(ref)-1]
			v := os.Getenv(key)
			if !slices.Contains(m.Env, key) || v == "" {
				missing = key
			}
			return v
		})
		if missing != "" {
			return m, nil, fmt.Errorf("header %s needs %s: set it, and list it in env", name, missing)
		}
	}
	b, err := json.Marshal(headers)
	if err != nil {
		return m, nil, err
	}
	m.Protocol, m.Command, m.Env = "mcp", []string{"${OMEGA}", "mcp-http", m.URL}, nil
	m.Sandbox = Grants{Network: true} // it only passes messages to the server
	return m, []string{headersVar + "=" + string(b)}, nil
}

type mcpBridge struct {
	url     string
	headers map[string]string
	client  *http.Client

	mu               sync.Mutex // guards what follows and out
	out              io.Writer
	session, version string
	cancels          map[string]context.CancelFunc
}

func serveMCPHTTP(address string, in io.Reader, out io.Writer) error {
	signal.Ignore(os.Interrupt)
	b := &mcpBridge{url: address, out: out, cancels: map[string]context.CancelFunc{},
		// A redirect could carry your headers to another server.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
	if v := os.Getenv(headersVar); v != "" {
		if err := json.Unmarshal([]byte(v), &b.headers); err != nil {
			return fmt.Errorf("%s: %w", headersVar, err)
		}
	}
	defer b.end()
	var wg sync.WaitGroup
	br := bufio.NewReader(in)
	for {
		line, err := br.ReadBytes('\n')
		var m rpcMsg
		if len(bytes.TrimSpace(line)) > 0 && json.Unmarshal(line, &m) == nil {
			if m.Method == "notifications/cancelled" {
				var p struct {
					RequestID json.RawMessage `json:"requestId"`
				}
				json.Unmarshal(m.Params, &p)
				b.mu.Lock()
				if c := b.cancels[string(p.RequestID)]; c != nil {
					c()
				}
				b.mu.Unlock()
			}
			isRequest := m.Method != "" && len(m.ID) > 0
			limit := 30 * time.Second // nobody waits for the answer to a notification
			if isRequest {
				limit = time.Hour // omega cancels it sooner
			}
			ctx, cancel := context.WithTimeout(context.Background(), limit)
			if isRequest {
				b.mu.Lock()
				b.cancels[string(m.ID)] = cancel
				b.mu.Unlock()
			}
			post := func() {
				defer cancel()
				err := b.post(ctx, line, m)
				if isRequest {
					b.mu.Lock()
					delete(b.cancels, string(m.ID))
					b.mu.Unlock()
					if err != nil {
						b.send(rpcMsg{JSONRPC: "2.0", ID: m.ID, Error: &rpcError{-32603, err.Error()}})
					}
				} else if err != nil {
					fmt.Fprintln(os.Stderr, "mcp:", err)
				}
			}
			// The handshake must arrive in order; the rest may overlap.
			if m.Method == "initialize" || m.Method == "notifications/initialized" {
				post()
			} else {
				wg.Add(1)
				go func() { defer wg.Done(); post() }()
			}
		}
		if err != nil {
			b.mu.Lock()
			for _, c := range b.cancels {
				c()
			}
			b.mu.Unlock()
			wg.Wait()
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func (b *mcpBridge) send(m any) {
	line, err := json.Marshal(m)
	if err != nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.out.Write(append(line, '\n'))
}

func (b *mcpBridge) request(ctx context.Context, method string, body []byte) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, b.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("content-type", "application/json")
	req.Header.Set("accept", "application/json, text/event-stream")
	for name, value := range b.headers {
		req.Header.Set(name, value)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.session != "" {
		req.Header.Set("Mcp-Session-Id", b.session)
	}
	if b.version != "" {
		req.Header.Set("MCP-Protocol-Version", b.version)
	}
	return req, nil
}

// post sends one message and passes on whatever comes back for it.
func (b *mcpBridge) post(ctx context.Context, body []byte, m rpcMsg) error {
	req, err := b.request(ctx, "POST", body)
	if err != nil {
		return err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		text, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return fmt.Errorf("the MCP server answered %d (after a restart of the server, use /reload): %s", resp.StatusCode, text)
	}
	if m.Method == "initialize" {
		b.mu.Lock()
		b.session = resp.Header.Get("Mcp-Session-Id")
		b.mu.Unlock()
	}
	answered := false
	// pass forwards one message and says whether it answers ours.
	pass := func(data []byte) bool {
		var r rpcMsg
		if json.Unmarshal(data, &r) != nil {
			return false
		}
		mine := r.Method == "" && string(r.ID) == string(m.ID)
		if mine && m.Method == "initialize" {
			var out struct {
				Version string `json:"protocolVersion"`
			}
			json.Unmarshal(r.Result, &out)
			b.mu.Lock()
			b.version = out.Version
			b.mu.Unlock()
		}
		b.send(r) // marshalling puts it back on one line
		answered = answered || mine
		return mine
	}
	kind := resp.Header.Get("content-type")
	switch {
	case strings.HasPrefix(kind, "text/event-stream"):
		br, data := bufio.NewReader(resp.Body), []string{}
		for !answered {
			line, err := br.ReadString('\n')
			line = strings.TrimRight(line, "\r\n")
			if rest, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(rest, " "))
			} else if line == "" && len(data) > 0 { // a blank line ends an event
				pass([]byte(strings.Join(data, "\n")))
				data = nil
			}
			if err != nil {
				break
			}
		}
	case strings.HasPrefix(kind, "application/json"):
		text, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
		if err != nil {
			return err
		}
		pass(text)
	}
	if m.Method != "" && len(m.ID) > 0 && !answered {
		return errors.New("the MCP server sent no answer")
	}
	return nil
}

// end tells the server the session is over.
func (b *mcpBridge) end() {
	if b.session == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if req, err := b.request(ctx, "DELETE", nil); err == nil {
		if resp, err := b.client.Do(req); err == nil {
			resp.Body.Close()
		}
	}
}
