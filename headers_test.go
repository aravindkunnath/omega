package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestExtraHeaders(t *testing.T) {
	h, err := parseHeaders(map[string]string{"X-Client-Id": "from-settings"}, `{"x-client-id":"from-env","User-Agent":"omega"}`, []string{"X-Client-Id: from-flag", "Authorization: Bearer a:b"})
	if err != nil {
		t.Fatal(err)
	}
	extraHeaders = h
	defer func() { extraHeaders = http.Header{} }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for name, want := range map[string]string{"X-Client-Id": "from-flag", "User-Agent": "omega", "Authorization": "Bearer a:b"} {
			if got := r.Header.Values(name); len(got) != 1 || got[0] != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()
	p := &openai{"openai", srv.URL, "key", "m"}
	if _, err := p.Complete(context.Background(), Request{}); err != nil {
		t.Fatal(err)
	}
}

func TestBadHeaders(t *testing.T) {
	for _, c := range []struct{ env, flag string }{
		{"X-A: b", ""}, {"", "no colon"}, {"", "Bad Name: v"}, {"", ": v"}, {"", "X-A: v\r\nX-B: w"}, {`{"X-A":1}`, ""},
	} {
		var flags []string
		if c.flag != "" {
			flags = []string{c.flag}
		}
		if _, err := parseHeaders(nil, c.env, flags); err == nil {
			t.Errorf("%+v: want an error", c)
		}
	}
}
