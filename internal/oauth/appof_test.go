package oauth

import "testing"

func TestAppOf(t *testing.T) {
	for _, c := range []struct{ client, redirect, want string }{
		{"abc", "http://localhost:7777/cb", "@local"},
		{"https://app.example.com/meta", "http://127.0.0.1:5000/cb", "@local"},
		{"abc", "http://[::1]:5000/cb", "@local"},
		{"abc", "https://localhost/cb", "@local"},
		{"abc", "com.example.notes:/cb", "@local"},
		{"https://App.Example.com:443/meta", "https://other.example/cb", "app.example.com"},
		{"https://app.example.com:8443/meta", "https://other.example/cb", "app.example.com:8443"},
		{"abc", "https://Other.Example:443/cb", "other.example"},
		{"abc", "https://other.example:9/cb", "other.example:9"},
		{"abc", "https://bad_host..example/cb", ""},
		{"abc", "::", ""},
	} {
		if got := AppOf(c.client, c.redirect); got != c.want {
			t.Errorf("%s %s: %q, want %q", c.client, c.redirect, got, c.want)
		}
	}
}
