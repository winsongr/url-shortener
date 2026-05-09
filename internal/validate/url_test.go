package validate_test

import (
	"strings"
	"testing"

	"github.com/winsongr/url-shortener/internal/validate"
)

func TestURL_normalisesCorrectly(t *testing.T) {
	got, err := validate.URL("HTTPS://EXAMPLE.COM/path?b=2&a=1#frag")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	const want = "https://example.com/path?a=1&b=2"
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestURL_lowercasesHost(t *testing.T) {
	got, err := validate.URL("HTTPS://EXAMPLE.COM/")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.HasPrefix(got, "https://example.com") {
		t.Errorf("host not lowercased: %q", got)
	}
}

func TestURL_stripsFragment(t *testing.T) {
	got, err := validate.URL("https://example.com/page#section")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Contains(got, "#") {
		t.Errorf("fragment not stripped: %q", got)
	}
}

func TestURL_sortsQueryParams(t *testing.T) {
	got, err := validate.URL("https://example.com/?z=last&a=first")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got, "a=first&z=last") {
		t.Errorf("query params not sorted: %q", got)
	}
}

func TestURL_invalidScheme(t *testing.T) {
	for _, raw := range []string{"ftp://example.com", "file:///etc/passwd", "javascript:alert(1)"} {
		if _, err := validate.URL(raw); err == nil {
			t.Errorf("expected error for %q", raw)
		}
	}
}

func TestURL_tooLong(t *testing.T) {
	long := "https://example.com/" + strings.Repeat("a", 2048)
	if _, err := validate.URL(long); err == nil {
		t.Error("expected error for URL over 2048 chars")
	}
}

func TestURL_ssrfLoopback(t *testing.T) {
	if _, err := validate.URL("http://127.0.0.1/secret"); err == nil {
		t.Error("expected SSRF error for loopback address")
	}
}

func TestURL_ssrfLinkLocal(t *testing.T) {
	if _, err := validate.URL("http://169.254.169.254/latest/meta-data"); err == nil {
		t.Error("expected SSRF error for AWS IMDS address")
	}
}

func TestURL_ssrfPrivateClass(t *testing.T) {
	for _, raw := range []string{
		"http://10.0.0.1/internal",
		"http://192.168.1.1/admin",
		"http://172.16.0.1/private",
	} {
		if _, err := validate.URL(raw); err == nil {
			t.Errorf("expected SSRF error for %q", raw)
		}
	}
}

func TestAlias_valid(t *testing.T) {
	for _, alias := range []string{"abc", "my-link", "test_123", "ABCDEF", "a1b"} {
		if err := validate.Alias(alias); err != nil {
			t.Errorf("alias %q: unexpected error: %v", alias, err)
		}
	}
}

func TestAlias_invalid(t *testing.T) {
	for _, alias := range []string{"ab", strings.Repeat("a", 13), "has space", "has.dot"} {
		if err := validate.Alias(alias); err == nil {
			t.Errorf("alias %q: expected error", alias)
		}
	}
}
