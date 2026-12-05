package main

import (
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestProxyURIForLog(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "保留路径与普通参数",
			raw:  "http://192.168.6.223:5666/app/fun-baozai-oc/opencode/api/fs/list?location%5Bdirectory%5D=%2Fvol1%2F1000%2Fworkspace&path=D%3A%2FWorkspece%2F",
			want: "/app/fun-baozai-oc/opencode/api/fs/list?location%5Bdirectory%5D=%2Fvol1%2F1000%2Fworkspace&path=D%3A%2FWorkspece%2F",
		},
		{
			name: "敏感参数脱敏",
			raw:  "http://x/api/session?auth_token=abc123",
			want: "/api/session?auth_token=REDACTED",
		},
		{
			name: "空路径补斜杠",
			raw:  "http://x",
			want: "/",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			u, err := url.Parse(tc.raw)
			if err != nil {
				t.Fatal(err)
			}
			if got := proxyURIForLog(u); got != tc.want {
				t.Fatalf("proxyURIForLog(%q) = %q, want %q", tc.raw, got, tc.want)
			}
		})
	}
}

func TestProxyURIForLogNil(t *testing.T) {
	if got := proxyURIForLog(nil); got != "" {
		t.Fatalf("proxyURIForLog(nil) = %q, want empty", got)
	}
}

func TestRedactQueryText(t *testing.T) {
	q := "a=1;token=abc123"
	want := "a=1;token=REDACTED"
	if got := redactQueryText(q); got != want {
		t.Fatalf("redactQueryText(%q) = %q, want %q", q, got, want)
	}
}

func TestErrorBodySnippetRestoresBody(t *testing.T) {
	const body = `{"name":"NotFoundError","data":{"message":"Session not found"}}`
	resp := &http.Response{
		StatusCode:    404,
		ContentLength: int64(len(body)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(body)),
		Request:       &http.Request{Method: http.MethodGet},
	}
	got := errorBodySnippet(resp, 4096)
	if !strings.Contains(got, "Session not found") {
		t.Fatalf("snippet = %q, want message", got)
	}
	if strings.Contains(got, "\n") {
		t.Fatalf("snippet 应压成单行: %q", got)
	}
	rest, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if string(rest) != body {
		t.Fatalf("响应体未还原: %q", rest)
	}
}

func TestErrorBodySnippetSkipsHeadAndLarge(t *testing.T) {
	head := &http.Response{
		StatusCode:    404,
		ContentLength: 10,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader("0123456789")),
		Request:       &http.Request{Method: http.MethodHead},
	}
	if got := errorBodySnippet(head, 4096); got != "" {
		t.Fatalf("HEAD snippet = %q, want empty", got)
	}
	large := &http.Response{
		StatusCode:    500,
		ContentLength: 8192,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          io.NopCloser(strings.NewReader(strings.Repeat("x", 8192))),
		Request:       &http.Request{Method: http.MethodGet},
	}
	if got := errorBodySnippet(large, 4096); got != "" {
		t.Fatalf("large snippet = %q, want empty", got)
	}
}

func TestPrefixShimClearsStaleSessionRoute(t *testing.T) {
	shim := prefixShim("/app/fun-baozai-oc/opencode")
	for _, want := range []string{
		"opencode.pwa.last-route",
		"opencode.window.browser.dat:",
		`/api\/session\/ses_[A-Za-z0-9]+$/`,
	} {
		if !strings.Contains(shim, want) {
			t.Errorf("shim 缺少失效会话清理片段 %q", want)
		}
	}
}
