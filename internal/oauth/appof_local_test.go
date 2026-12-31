package oauth

import (
	"testing"

	"petalbook.app/server/internal/settings"
)

func TestWhichAddressesAreThePersonsOwnDevice(t *testing.T) {
	t.Parallel()
	const local = "@local"
	for host, want := range map[string]string{
		"localhost": local, "LOCALHOST": local, "localhost.": local, "app.localhost": local, "a.b.localhost.": local,
		"a_b.localhost": local, "-a.localhost": local, "ab--c.localhost": local, "a-.localhost": local, "xn--a.localhost": local, "a!b.localhost": local,
		"127.0.0.1": local, "127.0.0.2": local, "127.255.255.254": local, "127.0.0.1.": local,
		"127.1": local, "127.0.1": local, "2130706433": local, "0x7f.1": local, "0x7F000001": local, "0177.0.0.1": local, "017700000001": local,
		"１２７.0.0.1": local, "ⓛocalhost": local,
		"0.0.0.0": local, "0": local,
		"[::1]": local, "[0:0:0:0:0:0:0:1]": local, "[::]": local, "[::ffff:127.0.0.1]": local, "[::ffff:7f00:2]": local, "[::ffff:0.0.0.0]": local,
		// Private and other addresses are hosts, in their normal form.
		"10.0.0.1": "10.0.0.1", "10.1": "10.0.0.1", "0xC0.0250.1": "192.168.0.1", "3232235521": "192.168.0.1", "172.16.0.1": "172.16.0.1",
		"[fd00::0001]": "[fd00::1]", "[::ffff:10.0.0.1]": "[::ffff:10.0.0.1]",
		"localhost.example": "localhost.example", "notlocalhost": "notlocalhost", "127.example": "127.example", "1.2.3.4.5": "1.2.3.4.5",
	} {
		for _, port := range []string{"", ":8443"} {
			got := AppOf("pbc_x", "https://"+host+port+"/cb")
			w := want
			if w != local {
				w += port
			}
			if got != w {
				t.Errorf("%s%s is %q, want %q", host, port, got, w)
			}
		}
	}
	for _, host := range []string{"127.0.0.2", "app.localhost", "127.1", "[::ffff:127.0.0.1]"} {
		if !settings.LocalHost(redirectHostname("http://" + host + "/cb")) {
			t.Errorf("%s is no loopback host", host)
		}
	}
	for _, host := range []string{"10.1", "192.168.0.1", "example.com"} {
		if isLoopbackHost(host) {
			t.Errorf("%s is a loopback host", host)
		}
	}
}

func TestAnHTTPRedirectHasOneOfThreeHosts(t *testing.T) {
	for _, h := range []string{"localhost", "127.0.0.1", "[::1]"} {
		if err := validateRedirect("http://" + h + ":8080/cb"); err != nil {
			t.Errorf("%s: %v", h, err)
		}
	}
	for _, h := range []string{"127.0.0.2", "0.0.0.0", "x.localhost", "localhost.", "127.1", "2130706433", "[::ffff:127.0.0.1]"} {
		if validateRedirect("http://"+h+":8080/cb") == nil {
			t.Errorf("http is allowed for %s", h)
		}
	}
}
