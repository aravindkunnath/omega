package main

// Your own HTTP headers on model requests: a client id, a gateway login, ...

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// extraHeaders go on every model request and replace the built-in ones.
var extraHeaders = http.Header{}

// headerFlag collects repeated -header "Name: value" flags.
type headerFlag []string

func (h *headerFlag) String() string     { return "" }
func (h *headerFlag) Set(s string) error { *h = append(*h, s); return nil }

// parseHeaders adds up the settings file, a JSON object from OMEGA_HEADERS and
// the flags; each wins over the one before. Errors never quote a value, as it may be a secret.
func parseHeaders(settings map[string]string, env string, flags []string) (http.Header, error) {
	h := http.Header{}
	add := func(name, value string) error {
		name, value = strings.TrimSpace(name), strings.TrimSpace(value)
		if name == "" || strings.IndexFunc(name, notToken) >= 0 {
			return fmt.Errorf("bad header name %q", name)
		}
		if strings.IndexFunc(value, func(r rune) bool { return r < 32 && r != '\t' || r == 127 }) >= 0 {
			return fmt.Errorf("header %s: the value has a line break or control character", name)
		}
		h.Set(name, value)
		return nil
	}
	for name, value := range settings {
		if err := add(name, value); err != nil {
			return nil, err
		}
	}
	if env != "" {
		var m map[string]string
		if json.Unmarshal([]byte(env), &m) != nil {
			return nil, fmt.Errorf(`OMEGA_HEADERS must be a JSON object, such as {"X-Client-Id":"my-id"}`)
		}
		for name, value := range m {
			if err := add(name, value); err != nil {
				return nil, err
			}
		}
	}
	for _, f := range flags {
		name, value, ok := strings.Cut(f, ":")
		if !ok {
			return nil, fmt.Errorf(`-header must look like "Name: value"`)
		}
		if err := add(name, value); err != nil {
			return nil, err
		}
	}
	return h, nil
}

// notToken reports whether r is not allowed in a header name.
func notToken(r rune) bool {
	return !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("!#$%&'*+-.^_`|~", r))
}
