package httpx

import (
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestAuthorizePageEscapesOAuthValues(t *testing.T) {
	values := url.Values{
		"response_type":         {"code"},
		"client_id":             {`client"><script>alert(1)</script>`},
		"redirect_uri":          {`https://client.example/callback?next=<script>alert(1)</script>`},
		"code_challenge":        {"challenge"},
		"code_challenge_method": {"S256"},
		"resource":              {"https://agentdock.example/mcp"},
		"scope":                 {`mcp"><svg onload=alert(1)>`},
		"state":                 {`state"><img src=x onerror=alert(1)>`},
	}

	response := httptest.NewRecorder()
	writeAuthorizeForm(response, values, "", "Test Client")
	body := response.Body.String()
	if strings.Contains(body, "<script>alert(1)</script>") || strings.Contains(body, "<img src=x") || strings.Contains(body, "<svg onload=") {
		t.Fatalf("authorization page rendered unescaped OAuth values: %s", body)
	}
	for _, escaped := range []string{"&lt;script&gt;alert(1)&lt;/script&gt;", "&lt;svg onload=alert(1)&gt;", "&lt;img src=x onerror=alert(1)&gt;"} {
		if !strings.Contains(body, escaped) {
			t.Fatalf("authorization page does not contain escaped value %q", escaped)
		}
	}
}

func TestAuthorizePagePostsToCleanAuthorizeEndpoint(t *testing.T) {
	values := url.Values{
		"client_id":    {"client-id"},
		"redirect_uri": {"https://client.example/oauth/callback"},
	}
	response := httptest.NewRecorder()
	writeAuthorizeForm(response, values, "", "Test Client")

	body := response.Body.String()
	if !strings.Contains(body, `<form method="post" action="/oauth/authorize" autocomplete="on">`) {
		t.Fatalf("authorization form does not post to the clean endpoint: %s", body)
	}
	if strings.Contains(body, `action="/oauth/authorize?`) {
		t.Fatalf("authorization form action unexpectedly contains OAuth query parameters: %s", body)
	}
}

func TestAuthorizePageShowsClientIdentityAndRedirectHost(t *testing.T) {
	values := url.Values{"redirect_uri": {"https://client.example:8443/oauth/callback"}, "state": {"request-state"}}
	response := httptest.NewRecorder()
	writeAuthorizeForm(response, values, "", "测试客户端")
	body := response.Body.String()
	for _, want := range []string{"测试客户端", ">测</span>", "验证后返回 client.example:8443", "验证并连接", "拒绝并返回", "error=access_denied", "state=request-state"} {
		if !strings.Contains(body, want) {
			t.Fatalf("authorization page missing %q", want)
		}
	}
}

func TestAuthorizationPageCSPDoesNotRestrictOAuthRedirectChain(t *testing.T) {
	values := url.Values{"redirect_uri": {"https://client.example:8443/oauth/callback?source=test"}}
	response := httptest.NewRecorder()
	writeAuthorizeForm(response, values, "", "Test Client")

	got := response.Header().Get("Content-Security-Policy")
	if got != authorizationPageCSP {
		t.Fatalf("Content-Security-Policy = %q, want %q", got, authorizationPageCSP)
	}
	if strings.Contains(got, "form-action") {
		t.Fatalf("authorization page CSP must not constrain the OAuth redirect chain: %q", got)
	}
	for _, directive := range []string{"default-src 'none'", "base-uri 'none'", "frame-ancestors 'none'"} {
		if !strings.Contains(got, directive) {
			t.Fatalf("authorization page CSP missing security directive %q: %q", directive, got)
		}
	}
}
