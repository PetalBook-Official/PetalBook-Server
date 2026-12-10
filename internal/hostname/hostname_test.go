package hostname

import "testing"

func TestNormComparesHostsLikeABrowserSendsThem(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Acme.Example.COM": "acme.example.com", " acme.example.com ": "acme.example.com", "acme.example.com.": "acme.example.com",
		"acme.example.com:443": "acme.example.com", "acme.example.com:80": "acme.example.com", "acme.example.com.:443": "acme.example.com",
		"acme.example.com:8443": "acme.example.com:8443", "acme.example.com.:8443": "acme.example.com:8443", "": "", "localhost:8080": "localhost:8080",
	} {
		if got := Norm(in); got != want {
			t.Errorf("Norm(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNoPortLeavesTheNameAlone(t *testing.T) {
	t.Parallel()
	for in, want := range map[string]string{
		"Acme.Example.COM:8443": "acme.example.com", "acme.example.com.": "acme.example.com", "[::1]:8080": "[::1]", "[::1]": "[::1]", "localhost": "localhost",
	} {
		if got := NoPort(in); got != want {
			t.Errorf("NoPort(%q) = %q, want %q", in, got, want)
		}
	}
}
