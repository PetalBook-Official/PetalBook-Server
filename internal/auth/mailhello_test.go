package auth

import "testing"

func TestMailHello(t *testing.T) {
	t.Parallel()
	for host, want := range map[string]string{
		"notes.example.test": "notes.example.test", "bücher.example.test": "xn--bcher-kva.example.test",
		"192.0.2.7": "[192.0.2.7]", "2001:db8::7": "[IPv6:2001:db8::7]", "localhost": "", "": "", "a b": "",
	} {
		if got := mailHello(host); got != want {
			t.Errorf("%q: %q, want %q", host, got, want)
		}
	}
}
