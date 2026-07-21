package oidc

import "testing"

func TestSafeRedirectTarget(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"//evil.com", "/"},
		{"/\\evil.com", "/"},
		{"http://evil.com", "/"},
		{"https://evil.com/path", "/"},
		{"/\\/evil.com", "/"},
		{"/foo\\bar", "/"},
		{"", "/"},
		{"/calendars", "/calendars"},
		{"/views/12", "/views/12"},
		{"/calendars?tab=shared", "/calendars?tab=shared"},
	}
	for _, c := range cases {
		if got := safeRedirectTarget(c.in); got != c.want {
			t.Errorf("safeRedirectTarget(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}
