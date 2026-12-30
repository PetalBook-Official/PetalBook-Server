package push

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestOnlyThePushServicesAreAddressesOfABrowser(t *testing.T) {
	t.Parallel()
	for _, ok := range []string{"https://fcm.googleapis.com/fcm/send/abc", "https://updates.push.services.mozilla.com/wpush/v2/x",
		"https://web.push.apple.com/QOk", "https://wns2-par02p.notify.windows.com/w/?token=x"} {
		if err := CheckEndpoint(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "http://fcm.googleapis.com/x", "https://fcm.googleapis.com:443/x", "https://127.0.0.1/x", "https://[::1]/x",
		"https://example.test/x", "https://user@web.push.apple.com/x", "https://notify.windows.com/x", "https://.notify.windows.com/x",
		"https://evilnotify.windows.com/x", "https://fcm.googleapis.com.evil.test/x", "https://web.push.apple.com/x#f", "fcm.googleapis.com/x"} {
		if CheckEndpoint(bad) == nil {
			t.Errorf("%s was taken", bad)
		}
	}
}

// Whatever a name resolves to, what goes to a browser's service connects to no private
// address and follows no redirect.
func TestABrowsersAddressNeverReachesThePrivateNetwork(t *testing.T) {
	t.Parallel()
	reached := false
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer srv.Close()
	var s sender
	s.init(nil, time.Now, "mailto:a@example.test")
	res, err := s.web.Get(srv.URL)
	if err == nil {
		res.Body.Close()
	}
	if err == nil || reached || !strings.Contains(err.Error(), "not a public address") {
		t.Errorf("reached %v: %v", reached, err)
	}
	if s.web.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Error("redirects are followed")
	}
}
